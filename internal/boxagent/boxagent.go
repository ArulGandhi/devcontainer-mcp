// Package boxagent is the box side: it joins an instance with a device code, keeps one podman container
// per box, and runs the shell tasks the instance hands out. It only ever dials out.
package boxagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/image"
	"github.com/ArulGandhi/devcontainer-mcp/internal/podman"
)

// Config is what join saves and run reads.
type Config struct {
	Instance string            `json:"instance"`
	Agent    string            `json:"agent"`
	Boxes    []boxes.BoxSecret `json:"boxes"`
	Slots    int               `json:"slots"`
	Memory   string            `json:"memory"` // podman --memory per box, e.g. "4g"
	CPUs     string            `json:"cpus"`   // podman --cpus per box, e.g. "2"
	// RequireMount: the service won't start unless this path is a mount point (e.g. an SSD that holds podman's storage).
	RequireMount string `json:"require_mount,omitempty"`
	// GitHubToken, if set, lets tasks use GitHub with git (https) and the GH_TOKEN variable.
	GitHubToken string `json:"github_token,omitempty"`
}

// DefaultPath is $COMBO_BOX_CONFIG, else ~/.config/combo/box.json. One machine can work for several
// agents with one config (and one service) each.
func DefaultPath() string {
	if p := os.Getenv("COMBO_BOX_CONFIG"); p != "" {
		return p
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "combo", "box.json")
}

func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("%w (run `combo box join` first)", err)
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func Save(path string, c Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(c, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

func post(ctx context.Context, target, token string, in, out any) (int, error) {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil && resp.StatusCode == 200 {
			return resp.StatusCode, fmt.Errorf("bad reply from %s: %v", target, err)
		}
	}
	return resp.StatusCode, nil
}

type oauthErr struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// Join runs the device flow. show is called once with the code the owner must approve.
func Join(ctx context.Context, instance string, req boxes.JoinRequest, show func(code, approveURL string)) (boxes.Joined, error) {
	instance = strings.TrimSuffix(instance, "/")
	var start struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		URI        string `json:"verification_uri"`
		Interval   int    `json:"interval"`
		oauthErr
	}
	status, err := post(ctx, instance+"/device/code", "", req, &start)
	if err != nil {
		return boxes.Joined{}, fmt.Errorf("reach %s: %w", instance, err)
	}
	if status != 200 {
		return boxes.Joined{}, fmt.Errorf("instance refused: %s %s", start.Error, start.Description)
	}
	show(start.UserCode, start.URI)
	interval := time.Duration(max(start.Interval, 1)) * time.Second
	for {
		select {
		case <-ctx.Done():
			return boxes.Joined{}, ctx.Err()
		case <-time.After(interval):
		}
		var res struct {
			boxes.Joined
			oauthErr
		}
		status, err := post(ctx, instance+"/device/token", "", map[string]string{"device_code": start.DeviceCode}, &res)
		switch {
		case err != nil:
			continue // transient; keep waiting
		case status == 200:
			return res.Joined, nil
		case res.Error == "authorization_pending" || res.Error == "slow_down":
			continue
		default:
			return boxes.Joined{}, fmt.Errorf("%s: %s", res.Error, res.Description)
		}
	}
}

// Runner keeps the boxes of one machine working.
type Runner struct {
	Cfg    Config
	Podman string
	Log    *slog.Logger
	Out    io.Writer
}

// containerName includes the agent: two agents may both name a box "pi-1" on the same machine.
// containerSpec changes whenever the podman run options change, so existing boxes are recreated.
const containerSpec = "2"

func containerName(agent, box string) string { return "combo-box-" + agent + "-" + box }

// Run prepares every box's container and serves tasks until ctx ends.
func (r *Runner) Run(ctx context.Context) error {
	if r.Podman == "" {
		r.Podman = "podman"
	}
	if _, err := image.CheckPodman(ctx, r.Podman); err != nil {
		return err
	}
	tag, err := image.Ensure(ctx, r.Podman, r.Out)
	if err != nil {
		return err
	}
	host, _ := os.Hostname()
	var wg sync.WaitGroup
	errs := make(chan error, len(r.Cfg.Boxes))
	for _, b := range r.Cfg.Boxes {
		if err := r.ensureContainer(ctx, tag, b); err != nil {
			return fmt.Errorf("box %s: %w", b.Name, err)
		}
		run, err := podman.New(podman.Config{Binary: r.Podman, Container: containerName(r.Cfg.Agent, b.Name), MaxOutput: boxes.MaxOutput})
		if err != nil {
			return err
		}
		fmt.Fprintf(r.Out, "box %s ready, working for %s at %s\n", b.Name, r.Cfg.Agent, r.Cfg.Instance)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- (&worker{r: r, box: b, exec: run, host: host}).loop(ctx)
		}()
	}
	go r.removeOldImages(ctx, tag)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return nil
}

func (r *Runner) podmanCmd(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, r.Podman, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("podman %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func (r *Runner) ensureContainer(ctx context.Context, tag string, b boxes.BoxSecret) error {
	name := containerName(r.Cfg.Agent, b.Name)
	state, err := r.podmanCmd(ctx, "container", "inspect", "--format", `{{.State.Status}}|{{index .Config.Labels "combo.spec"}}|{{.Config.Image}}`, name)
	state = strings.TrimSpace(state)
	if err == nil && !strings.HasSuffix(state, "|"+containerSpec+"|"+tag) {
		// Old image or old run options: replace the container. The work dir lives in a volume and survives.
		// With --restart=always podman sometimes fails the first removal (conmon exited prematurely): retry.
		var rmErr error
		for i := 0; i < 4; i++ {
			if _, rmErr = r.podmanCmd(ctx, "rm", "-f", "-t", "0", name); rmErr == nil {
				break
			}
			time.Sleep(2 * time.Second)
		}
		if rmErr != nil {
			return rmErr
		}
		err = errors.New("replaced")
	}
	if err != nil {
		// restart=always: podman-restart.service brings boxes back after a reboot or after a host script
		// stopped every container (the Pi's SSD recovery does that).
		args := []string{"run", "--detach", "--name", name, "--hostname", b.Name, "--init", "--restart=always",
			// No no-new-privileges: tasks may sudo apt-get install inside the box. The container is rootless
			// podman, so its root is the box owner's unprivileged user, never root on the machine.
			"--label", "combo=box", "--label", "combo.spec=" + containerSpec, "--pids-limit", "4096",
			"--volume", name + "-work:/home/dev/work"}
		if r.Cfg.Memory != "" {
			args = append(args, "--memory", r.Cfg.Memory)
		}
		if r.Cfg.CPUs != "" {
			args = append(args, "--cpus", r.Cfg.CPUs)
		}
		if loopbackInstance(r.Cfg.Instance) {
			// A local-only instance is reachable only on this host's loopback; share it so git works.
			args = append(args, "--network", "host")
		}
		args = append(args, tag)
		if _, err := r.podmanCmd(ctx, args...); err != nil {
			return err
		}
	} else if !strings.HasPrefix(state, "running|") {
		if _, err := r.podmanCmd(ctx, "start", name); err != nil {
			return err
		}
	}
	// Git through the instance: clone URLs are <instance>/git/OWNER/REPO.git everywhere, and the box
	// authenticates with its own token.
	// Tasks left from a previous run of this process are orphans: the instance has re-queued them already.
	const killOrphans = `for p in /proc/[0-9]*; do
  tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -q '^MCP_RUN_ID=' && kill -9 "${p#/proc/}" 2>/dev/null
done; true`
	if out, err := exec.CommandContext(ctx, r.Podman, "exec", name, "sh", "-c", killOrphans).CombinedOutput(); err != nil {
		return fmt.Errorf("clear old tasks: %v: %s", err, out)
	}
	setup := fmt.Sprintf(`set -e
git config --global user.name %[1]q
git config --global user.email %[1]q@combo.local
git config --global init.defaultBranch main
git config --global --replace-all http.%[2]q.extraHeader "Authorization: Bearer $COMBO_BOX_TOKEN"
`, r.Cfg.Agent+"-"+b.Name, strings.TrimSuffix(r.Cfg.Instance, "/")+"/git/")
	if r.Cfg.GitHubToken != "" {
		setup += `git config --global --replace-all credential.https://github.com.helper '!f() { [ "$1" = get ] && echo username=x-access-token && echo "password=$(cat ~/.config/combo/github-token)"; }; f'
mkdir -p ~/.config/combo && umask 077 && printf '%s' "$COMBO_GH" > ~/.config/combo/github-token
`
	} else {
		setup += "rm -f ~/.config/combo/github-token; git config --global --unset-all credential.https://github.com.helper || true\n"
	}
	cmd := exec.CommandContext(ctx, r.Podman, "exec", "-i", "--env", "COMBO_BOX_TOKEN", "--env", "COMBO_GH", name, "bash", "-s")
	cmd.Env = append(os.Environ(), "COMBO_BOX_TOKEN="+b.Token, "COMBO_GH="+r.Cfg.GitHubToken)
	cmd.Stdin = strings.NewReader(setup)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git setup: %v: %s", err, out)
	}
	return nil
}

type worker struct {
	r    *Runner
	box  boxes.BoxSecret
	exec *podman.Runner
	host string

	mu      sync.Mutex
	running map[string]context.CancelFunc
}

func (w *worker) loop(ctx context.Context) error {
	w.running = map[string]context.CancelFunc{}
	base := strings.TrimSuffix(w.r.Cfg.Instance, "/")
	backoff := time.Second
	for ctx.Err() == nil {
		w.mu.Lock()
		ids := make([]string, 0, len(w.running))
		for id := range w.running {
			ids = append(ids, id)
		}
		w.mu.Unlock()
		var resp struct {
			boxes.PollResponse
			oauthErr
		}
		status, err := post(ctx, base+"/box/poll", w.box.Token, boxes.PollRequest{Running: ids, Host: w.host, Slots: w.r.Cfg.Slots, CPUs: runtime.NumCPU(), MemoryMB: memoryMB(), Arch: runtime.GOARCH, OS: runtime.GOOS}, &resp)
		if status == http.StatusUnauthorized {
			return fmt.Errorf("box %s was removed from %s; run `combo box join` again", w.box.Name, base)
		}
		if err != nil || status != 200 {
			if ctx.Err() == nil {
				w.r.Log.Warn("poll failed; retrying", "box", w.box.Name, "status", status, "error", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		for _, id := range resp.Kill {
			w.mu.Lock()
			if cancel, ok := w.running[id]; ok {
				cancel()
			}
			w.mu.Unlock()
		}
		for _, t := range resp.Tasks {
			w.start(ctx, base, t)
		}
	}
	return ctx.Err()
}

func (w *worker) start(ctx context.Context, base string, t boxes.Assignment) {
	tctx, cancel := context.WithTimeout(ctx, time.Duration(t.Timeout*float64(time.Second)))
	w.mu.Lock()
	w.running[t.ID] = cancel
	w.mu.Unlock()
	w.r.Log.Info("task started", "box", w.box.Name, "task", t.ID)
	go func() {
		defer cancel()
		res := w.run(tctx, t)
		// Report even when the run was cancelled, with a fresh context, until it lands or we stop.
		for attempt := 0; attempt < 10 && ctx.Err() == nil; attempt++ {
			rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
			status, err := post(rctx, base+"/box/result", w.box.Token, res, nil)
			rcancel()
			if err == nil && status < 500 {
				break
			}
			time.Sleep(time.Duration(attempt+1) * time.Second)
		}
		w.mu.Lock()
		delete(w.running, t.ID)
		w.mu.Unlock()
		w.r.Log.Info("task finished", "box", w.box.Name, "task", t.ID, "exit_code", res.ExitCode, "error", res.Error)
	}()
}

func (w *worker) run(ctx context.Context, t boxes.Assignment) boxes.Result {
	var script strings.Builder
	if w.r.Cfg.GitHubToken != "" {
		script.WriteString("export GH_TOKEN=\"$(cat ~/.config/combo/github-token)\"\n")
	}
	for k, v := range t.Env {
		if !validEnvName(k) {
			return boxes.Result{ID: t.ID, ExitCode: -1, Error: fmt.Sprintf("bad env name %q", k)}
		}
		fmt.Fprintf(&script, "export %s=%s\n", k, shellQuote(v))
	}
	// Each task starts in a fresh folder, so files from earlier tasks never mix with its inputs or outputs.
	// ~/work persists between tasks (clones, caches); task folders older than 3 days are removed.
	if !validTaskID(t.ID) {
		return boxes.Result{ID: t.ID, ExitCode: -1, Error: fmt.Sprintf("bad task id %q", t.ID)}
	}
	fmt.Fprintf(&script, `export COMBO_WORK="$HOME/work" COMBO_TASK_ID=%[1]s COMBO_BOX=%[2]s
export COMBO_TASK_DIR="$HOME/work/tasks/%[1]s"
find "$HOME/work/tasks" -mindepth 1 -maxdepth 1 -type d -mtime +3 -exec rm -rf {} + 2>/dev/null
rm -rf "$COMBO_TASK_DIR" && mkdir -p "$COMBO_TASK_DIR" && cd "$COMBO_TASK_DIR" || exit 96
`, t.ID, shellQuote(w.box.Name))
	script.WriteString(t.Script)
	res, err := w.exec.Exec(ctx, nil, "bash", "-c", script.String())
	if err != nil && strings.Contains(err.Error(), "not running") && ctx.Err() == nil {
		// Something on the host stopped the box's container: start it again and retry once.
		w.r.Log.Warn("box container was stopped; starting it", "box", w.box.Name)
		if _, serr := w.r.podmanCmd(ctx, "start", containerName(w.r.Cfg.Agent, w.box.Name)); serr == nil {
			res, err = w.exec.Exec(ctx, nil, "bash", "-c", script.String())
		}
	}
	out := boxes.Result{ID: t.ID, ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr}
	if err != nil {
		out.ExitCode = -1
		out.Error = err.Error()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			out.Error = fmt.Sprintf("timed out after %ds", int(t.Timeout))
		}
	}
	return out
}

// memoryMB reads the host's total memory from /proc/meminfo; 0 when unknown.
func memoryMB() int {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var kb int
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fmt.Sscan(strings.TrimPrefix(line, "MemTotal:"), &kb)
		}
	}
	return kb / 1024
}

func loopbackInstance(instance string) bool {
	u, err := url.Parse(instance)
	if err != nil {
		return false
	}
	h := u.Hostname()
	ip := net.ParseIP(h)
	return h == "localhost" || ip != nil && ip.IsLoopback()
}

func validEnvName(k string) bool {
	if k == "" || k[0] >= '0' && k[0] <= '9' {
		return false
	}
	for _, c := range k {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func validTaskID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// removeOldImages deletes combo box images other than tag. One still used by a container (another agent's
// box not yet upgraded) fails to delete and is left alone. It never prunes anything else.
func (r *Runner) removeOldImages(ctx context.Context, tag string) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	time.Sleep(5 * time.Second) // let the containers of this machine settle first
	out, err := r.podmanCmd(ctx, "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=localhost/combo")
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(out) {
		if ref == tag || !strings.HasPrefix(ref, "localhost/combo:") {
			continue
		}
		if _, err := r.podmanCmd(ctx, "image", "rm", ref); err == nil {
			fmt.Fprintf(r.Out, "removed old box image %s\n", ref)
		}
	}
}
