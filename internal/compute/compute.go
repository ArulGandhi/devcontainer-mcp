// Package compute runs heavy work on outside services the instance has accounts for: Kaggle and Colab
// through their official CLIs, and GitHub Codespaces as temporary boxes. The CLIs run on the instance as
// the combo service user, so their credentials never reach an agent.
//
// Kaggle and Colab runs are single scripts. Each is wrapped so that, on the remote VM, it downloads its
// inputs from the store and uploads its outputs back through signed links: no Kaggle datasets and no
// download step, and a failed run still returns what it wrote.
package compute

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/links"
	"github.com/ArulGandhi/devcontainer-mcp/internal/store"
	"github.com/ArulGandhi/devcontainer-mcp/internal/workspace"
)

type State string

const (
	Queued    State = "queued"
	Running   State = "running"
	Done      State = "done"
	Failed    State = "failed"
	Cancelled State = "cancelled"
)

// Run is one piece of outside work.
type Run struct {
	ID          string    `json:"id"`
	Provider    string    `json:"provider"`
	Agent       string    `json:"agent"`
	By          string    `json:"by"` // address that asked
	Title       string    `json:"title,omitempty"`
	Lang        string    `json:"lang,omitempty"`
	Accelerator string    `json:"accelerator,omitempty"`
	Inputs      []string  `json:"inputs,omitempty"`
	Outputs     []string  `json:"outputs,omitempty"`
	OutputDir   string    `json:"output_dir,omitempty"`
	Project     string    `json:"project,omitempty"`
	State       State     `json:"state"`
	ExitCode    int       `json:"exit_code"`
	Error       string    `json:"error,omitempty"`
	Log         string    `json:"log,omitempty"` // tail of the CLI's output
	Remote      string    `json:"remote,omitempty"`
	URL         string    `json:"url,omitempty"`
	Created     time.Time `json:"created"`
	Started     time.Time `json:"started,omitzero"`
	Finished    time.Time `json:"finished,omitzero"`
	Timeout     int       `json:"timeout_minutes"`

	cancel context.CancelFunc
	script string
}

func (r *Run) final() bool { return r.State == Done || r.State == Failed || r.State == Cancelled }

// Config is compute.json in the state directory.
type Config struct {
	Kaggle struct {
		Username string `json:"username"` // kernels are pushed as USERNAME/combo-ID
	} `json:"kaggle"`
	Colab struct {
		Auth string `json:"auth"` // "adc" (default, unattended) or "oauth2"
	} `json:"colab"`
	Codespaces struct {
		Repo    string `json:"repo"`    // repo to create codespaces from, e.g. OWNER/combo-box
		Machine string `json:"machine"` // e.g. standardLinux32gb
	} `json:"codespaces"`
}

type Manager struct {
	W        *workspace.W
	Dir      string // state dir: compute.json, compute-runs.json, secrets/
	Log      *slog.Logger
	Ticket   func(agent string) (string, error)
	cfg      Config
	env      []string
	mu       sync.Mutex
	runs     map[string]*Run
	slot     chan struct{} // one CLI at a time: the VPS is small
	launchMu sync.Mutex
}

// Open reads the config and secrets (secrets/*.env, KEY=VALUE lines) and the run history.
func Open(dir string, w *workspace.W, log *slog.Logger) (*Manager, error) {
	m := &Manager{W: w, Dir: dir, Log: log, runs: map[string]*Run{}, slot: make(chan struct{}, 1)}
	if raw, err := os.ReadFile(filepath.Join(dir, "compute.json")); err == nil {
		if err := json.Unmarshal(raw, &m.cfg); err != nil {
			return nil, fmt.Errorf("compute.json: %w", err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "secrets", "*.env"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") && strings.Contains(line, "=") {
				m.env = append(m.env, line)
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "compute-runs.json")); err == nil {
		var list []*Run
		if json.Unmarshal(raw, &list) == nil {
			for _, r := range list {
				if !r.final() {
					r.State, r.Error, r.Finished = Failed, "the instance restarted while this ran; check the provider", time.Now().UTC()
				}
				m.runs[r.ID] = r
			}
		}
	}
	return m, nil
}

func (m *Manager) has(env string) bool {
	for _, kv := range m.env {
		if strings.HasPrefix(kv, env+"=") {
			return true
		}
	}
	return os.Getenv(env) != ""
}

// Providers lists what is usable now: the CLI is installed and has credentials.
func (m *Manager) Providers() []string {
	var out []string
	if _, err := exec.LookPath("kaggle"); err == nil && m.cfg.Kaggle.Username != "" && (m.has("KAGGLE_API_TOKEN") || m.has("KAGGLE_KEY")) {
		out = append(out, "kaggle")
	}
	if _, err := exec.LookPath("colab"); err == nil && (m.cfg.Colab.Auth == "oauth2" || m.has("GOOGLE_APPLICATION_CREDENTIALS")) {
		out = append(out, "colab")
	}
	if _, err := exec.LookPath("gh"); err == nil && m.cfg.Codespaces.Repo != "" && m.Ticket != nil {
		out = append(out, "codespace")
	}
	return out
}

func (m *Manager) saveLocked() {
	list := make([]*Run, 0, len(m.runs))
	for _, r := range m.runs {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Created.After(list[j].Created) })
	if len(list) > 300 {
		for _, r := range list[300:] {
			delete(m.runs, r.ID)
		}
		list = list[:300]
	}
	raw, _ := json.MarshalIndent(list, "", " ")
	tmp := filepath.Join(m.Dir, "compute-runs.json.tmp")
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(m.Dir, "compute-runs.json"))
	}
}

func newID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("c%x", b)
}

func str(req map[string]any, k string) string { s, _ := req[k].(string); return strings.TrimSpace(s) }

func strs(req map[string]any, k string) []string {
	var out []string
	if a, ok := req[k].([]any); ok {
		for _, v := range a {
			if s, ok := v.(string); ok && s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

var kaggleAccel = map[string]string{"T4": "NvidiaTeslaT4", "P100": "NvidiaTeslaP100", "A100": "NvidiaTeslaA100", "L4": "NvidiaL4", "H100": "NvidiaH100",
	"TPU": "TpuV6E8", "V5E8": "TpuV5E8", "V6E8": "TpuV6E8"}
var colabGPU = []string{"T4", "L4", "G4", "H100", "A100"}
var colabTPU = map[string]string{"TPU": "V6E1", "V5E1": "V5E1", "V6E1": "V6E1"}

// Run starts a run in the background and returns it at once. Watch it with wait(on=[compute:ID]).
func (m *Manager) Run(ctx context.Context, c workspace.Caller, req map[string]any) (any, error) {
	r := &Run{ID: newID(), Agent: c.Agent, By: c.Addr(), Provider: str(req, "provider"), Title: str(req, "title"), Lang: str(req, "lang"),
		Accelerator: strings.ToUpper(str(req, "accelerator")), Inputs: strs(req, "inputs"), Outputs: strs(req, "outputs"),
		Project: str(req, "project"), State: Queued, Created: time.Now().UTC()}
	if !slices.Contains(m.Providers(), r.Provider) {
		return nil, fmt.Errorf("provider %q is not set up here; available: %v", r.Provider, m.Providers())
	}
	if t, ok := req["timeout_minutes"].(float64); ok {
		r.Timeout = int(t)
	}
	if r.Timeout <= 0 {
		r.Timeout = 120
	}
	r.Timeout = min(r.Timeout, 12*60)
	if r.Provider == "codespace" {
		return m.startCodespace(c, r, req)
	}
	r.script = str(req, "script")
	if r.script == "" || len(r.script) > 512<<10 {
		return nil, errors.New("script is required (up to 512 KB)")
	}
	if r.Lang == "" {
		r.Lang = "py"
	}
	if r.Lang != "py" && r.Lang != "sh" {
		return nil, errors.New(`lang is "py" or "sh"`)
	}
	switch r.Provider {
	case "kaggle":
		if r.Accelerator != "" && kaggleAccel[r.Accelerator] == "" {
			return nil, fmt.Errorf("kaggle accelerator: one of T4, P100, A100, L4, H100, TPU (got %q)", r.Accelerator)
		}
	case "colab":
		if r.Accelerator != "" && !slices.Contains(colabGPU, r.Accelerator) && colabTPU[r.Accelerator] == "" {
			return nil, fmt.Errorf("colab accelerator: one of %v or TPU (got %q)", colabGPU, r.Accelerator)
		}
	}
	if r.Project == "" {
		r.Project = "runs"
		if len(r.Inputs) > 0 {
			_, r.Project, _ = store.Clean(r.Inputs[0])
		}
	}
	if _, _, err := store.Clean(r.Project); err != nil {
		return nil, err
	}
	r.OutputDir = r.Project + "/runs/" + r.ID
	if len(r.Outputs) == 0 {
		r.Outputs = []string{"out/**"}
	}
	wrapped, err := m.wrap(r)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.runs[r.ID] = r
	runCtx, cancel := context.WithTimeout(context.Background(), time.Duration(r.Timeout+30)*time.Minute)
	r.cancel = cancel
	m.saveLocked()
	m.mu.Unlock()
	go m.execute(runCtx, r, wrapped)
	_ = m.W.Store.Log(r.Project, store.LogEntry{Who: r.By, Action: "compute start", Note: fmt.Sprintf("%s %s on %s %s", r.ID, r.Title, r.Provider, r.Accelerator), Paths: r.Inputs})
	return m.view(r), nil
}

func (m *Manager) view(r *Run) Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := *r
	out.cancel, out.script = nil, ""
	return out
}

func (m *Manager) update(r *Run, f func()) {
	m.mu.Lock()
	f()
	m.saveLocked()
	out := *r
	m.mu.Unlock()
	out.cancel, out.script = nil, ""
	m.W.Events.Publish("compute", r.ID, []string{r.Agent}, out)
}

func (m *Manager) execute(ctx context.Context, r *Run, wrapped string) {
	defer r.cancel()
	select {
	case m.slot <- struct{}{}:
	case <-ctx.Done():
		m.finish(r, Cancelled, -1, "cancelled while queued", "")
		return
	}
	defer func() { <-m.slot }()
	m.update(r, func() { r.State, r.Started = Running, time.Now().UTC() })
	work, err := os.MkdirTemp(filepath.Join(m.Dir, "compute"), r.ID+"-")
	if err != nil {
		if err = os.MkdirAll(filepath.Join(m.Dir, "compute"), 0o700); err == nil {
			work, err = os.MkdirTemp(filepath.Join(m.Dir, "compute"), r.ID+"-")
		}
	}
	if err != nil {
		m.finish(r, Failed, -1, err.Error(), "")
		return
	}
	defer os.RemoveAll(work)
	var code int
	var log string
	switch r.Provider {
	case "kaggle":
		code, log, err = m.kaggle(ctx, r, work, wrapped)
	case "colab":
		code, log, err = m.colab(ctx, r, work, wrapped)
	}
	switch {
	case ctx.Err() == context.Canceled:
		m.finish(r, Cancelled, -1, "cancelled", log)
	case ctx.Err() == context.DeadlineExceeded:
		m.finish(r, Failed, -1, fmt.Sprintf("timed out after %d minutes", r.Timeout), log)
	case err != nil:
		m.finish(r, Failed, code, err.Error(), log)
	case code != 0:
		m.finish(r, Failed, code, fmt.Sprintf("exit code %d", code), log)
	default:
		m.finish(r, Done, 0, "", log)
	}
}

func (m *Manager) finish(r *Run, s State, code int, msg, log string) {
	// Log and message first, then publish the final state: whoever wakes on the event finds the mail there.
	outs, _ := m.W.Store.List(r.OutputDir, true)
	var paths []string
	for _, e := range outs {
		if !e.Dir {
			paths = append(paths, e.Path)
		}
	}
	if r.Project != "" {
		_ = m.W.Store.Log(r.Project, store.LogEntry{Who: r.By, Action: "compute " + string(s), Note: strings.TrimSpace(r.ID + " " + r.Title + " " + msg), Paths: paths})
	}
	text := fmt.Sprintf("Compute run %s (%s on %s) is %s.", r.ID, r.Title, r.Provider, s)
	if msg != "" {
		text += " " + msg
	}
	if len(paths) > 0 {
		text += fmt.Sprintf(" %d output file(s) in %s/.", len(paths), r.OutputDir)
	}
	if len(paths) > 20 {
		paths = paths[:20]
	}
	_, _ = m.W.Bus.Send("owner", r.By, text, paths, "")
	m.update(r, func() {
		r.State, r.ExitCode, r.Error, r.Finished = s, code, msg, time.Now().UTC()
		if len(log) > 8000 {
			log = "…" + log[len(log)-8000:]
		}
		r.Log = log
	})
	m.Log.Info("compute finished", "run", r.ID, "provider", r.Provider, "state", s, "exit", code)
}

func (m *Manager) Status(c workspace.Caller, id string) (any, error) {
	m.mu.Lock()
	r, ok := m.runs[id]
	m.mu.Unlock()
	if !ok || r.Agent != c.Agent {
		return nil, fmt.Errorf("no compute run %q", id)
	}
	return m.view(r), nil
}

func (m *Manager) List(c workspace.Caller) any {
	m.mu.Lock()
	var ids []string
	for id, r := range m.runs {
		if r.Agent == c.Agent {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	out := []Run{}
	for _, id := range ids {
		m.mu.Lock()
		r := m.runs[id]
		m.mu.Unlock()
		v := m.view(r)
		v.Log = ""
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

func (m *Manager) Cancel(c workspace.Caller, id string) error {
	m.mu.Lock()
	r, ok := m.runs[id]
	m.mu.Unlock()
	if !ok || r.Agent != c.Agent {
		return fmt.Errorf("no compute run %q", id)
	}
	if r.final() {
		return fmt.Errorf("run %s is already %s", id, r.State)
	}
	if r.Provider == "codespace" {
		return m.stopCodespace(r)
	}
	if r.cancel != nil {
		r.cancel()
	}
	return nil
}

// cli runs a provider CLI with the secrets in its environment and returns combined output.
func (m *Manager) cli(ctx context.Context, dir string, name string, args ...string) (string, int, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), m.env...)
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), nil
	}
	return string(out), 0, err
}

// wrap builds the Python program that runs remotely: fetch inputs to ./in, run the script, upload outputs.
func (m *Manager) wrap(r *Run) (string, error) {
	minutes := min(r.Timeout+120, links.MaxMinutes)
	type in struct{ URL, Name string }
	var ins []in
	for _, p := range r.Inputs {
		e, err := m.W.Store.Stat(p, false)
		if err != nil {
			return "", fmt.Errorf("input %s: %w", p, err)
		}
		if e.Dir {
			return "", fmt.Errorf("input %s is a folder; list its files", p)
		}
		l, err := m.W.Links.Make(http.MethodGet, e.Path, minutes)
		if err != nil {
			return "", err
		}
		ins = append(ins, in{l.URL, path.Base(e.Path)})
	}
	up, err := m.W.Links.MakePrefix(r.OutputDir, minutes)
	if err != nil {
		return "", err
	}
	for _, g := range r.Outputs {
		if strings.Contains(g, "..") || strings.HasPrefix(g, "/") {
			return "", fmt.Errorf("output glob %q must be relative", g)
		}
	}
	cfg, _ := json.Marshal(map[string]any{"inputs": ins, "upload": up, "outputs": r.Outputs, "lang": r.Lang, "script": r.script})
	return fmt.Sprintf(pyWrapper, base64.StdEncoding.EncodeToString(cfg)), nil
}

// pyWrapper is the remote program; %s is its configuration as base64 JSON.
const pyWrapper = `# combo compute run
import base64, glob, json, os, subprocess, sys, traceback, urllib.parse, urllib.request
CFG = json.loads(base64.b64decode("%s"))
os.makedirs("in", exist_ok=True)
os.makedirs("out", exist_ok=True)
for i in CFG["inputs"]:
    print("combo: fetching input", i["Name"], flush=True)
    urllib.request.urlretrieve(i["URL"], os.path.join("in", i["Name"]))
code = 0
try:
    if CFG["lang"] == "sh":
        code = subprocess.run(["bash", "-c", CFG["script"]]).returncode
    else:
        exec(compile(CFG["script"], "task.py", "exec"), {"__name__": "__main__"})
except SystemExit as e:
    code = e.code if isinstance(e.code, int) else (0 if e.code is None else 1)
except BaseException:
    traceback.print_exc()
    code = 1
finally:
    sent = 0
    for pattern in CFG["outputs"]:
        for f in glob.glob(pattern, recursive=True):
            if not os.path.isfile(f):
                continue
            rel = os.path.relpath(f).replace(os.sep, "/")
            url = CFG["upload"] + "/" + urllib.parse.quote(rel)
            try:
                with open(f, "rb") as fh:
                    req = urllib.request.Request(url, data=fh.read(), method="PUT")
                urllib.request.urlopen(req, timeout=600).read()
                sent += 1
            except Exception as e:
                print("combo: could not upload", rel, e, file=sys.stderr, flush=True)
    print("combo: uploaded", sent, "output file(s)", flush=True)
sys.exit(code)
`

func (m *Manager) kaggle(ctx context.Context, r *Run, work, wrapped string) (int, string, error) {
	slug := "combo-" + r.ID
	remote := m.cfg.Kaggle.Username + "/" + slug
	url := "https://www.kaggle.com/code/" + remote
	meta := map[string]any{"id": remote, "title": slug, "code_file": "run.py", "language": "python", "kernel_type": "script",
		"is_private": true, "enable_internet": true, "enable_gpu": false}
	args := []string{"kernels", "push", "-p", work, "-t", fmt.Sprint(r.Timeout * 60)}
	if a := kaggleAccel[r.Accelerator]; a != "" {
		meta["machine_shape"] = a
		meta["enable_gpu"] = !strings.HasPrefix(a, "Tpu")
		args = append(args, "--accelerator", a)
	}
	raw, _ := json.MarshalIndent(meta, "", " ")
	if err := os.WriteFile(filepath.Join(work, "kernel-metadata.json"), raw, 0o600); err != nil {
		return -1, "", err
	}
	if err := os.WriteFile(filepath.Join(work, "run.py"), []byte(wrapped), 0o600); err != nil {
		return -1, "", err
	}
	m.update(r, func() { r.Remote, r.URL = remote, url })
	out, code, err := m.cli(ctx, work, "kaggle", args...)
	if err != nil || code != 0 {
		return code, out, fmt.Errorf("kaggle kernels push failed: %s", lastLine(out))
	}
	log := out
	for {
		select {
		case <-ctx.Done():
			return -1, log, ctx.Err()
		case <-time.After(30 * time.Second):
		}
		st, _, err := m.cli(ctx, work, "kaggle", "kernels", "status", remote)
		if err != nil {
			continue
		}
		s := strings.ToLower(st)
		switch {
		case strings.Contains(s, "complete"):
			return 0, log + m.kaggleLog(ctx, r, work), nil
		case strings.Contains(s, "error"), strings.Contains(s, "cancel"):
			return 1, log + m.kaggleLog(ctx, r, work), fmt.Errorf("kaggle: %s", strings.TrimSpace(st))
		}
	}
}

// kaggleLog fetches the run's log file (the script's stdout and stderr).
func (m *Manager) kaggleLog(ctx context.Context, r *Run, work string) string {
	dir := filepath.Join(work, "output")
	_, _, _ = m.cli(ctx, work, "kaggle", "kernels", "output", r.Remote, "-p", dir, "-o", "-q", "--file-pattern", `\.log$`)
	files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	var b strings.Builder
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		var entries []struct{ Data string }
		if json.Unmarshal(raw, &entries) == nil {
			for _, e := range entries {
				b.WriteString(e.Data)
			}
		} else {
			b.Write(raw)
		}
	}
	return b.String()
}

func (m *Manager) colab(ctx context.Context, r *Run, work, wrapped string) (int, string, error) {
	if err := os.WriteFile(filepath.Join(work, "run.py"), []byte(wrapped), 0o600); err != nil {
		return -1, "", err
	}
	session := "combo-" + r.ID
	m.update(r, func() { r.Remote = session })
	args := []string{}
	if m.cfg.Colab.Auth != "oauth2" {
		args = append(args, "--auth", "adc")
	}
	args = append(args, "run", "-s", session, "--timeout", "0")
	if slices.Contains(colabGPU, r.Accelerator) {
		args = append(args, "--gpu", r.Accelerator)
	} else if t := colabTPU[r.Accelerator]; t != "" {
		args = append(args, "--tpu", t)
	}
	args = append(args, "run.py")
	out, code, err := m.cli(ctx, work, "colab", args...)
	if ctx.Err() != nil {
		stop, _, _ := m.cli(context.Background(), work, "colab", "stop", "-s", session)
		out += stop
	}
	return code, out, err
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// ---- Codespaces: temporary boxes

func (m *Manager) startCodespace(c workspace.Caller, r *Run, req map[string]any) (any, error) {
	repo := str(req, "repo")
	if repo == "" {
		repo = m.cfg.Codespaces.Repo
	}
	machine := str(req, "machine")
	if machine == "" {
		machine = m.cfg.Codespaces.Machine
	}
	idle := 30
	if v, ok := req["idle_minutes"].(float64); ok && v >= 5 && v <= 240 {
		idle = int(v)
	}
	ticket, err := m.Ticket(c.Agent)
	if err != nil {
		return nil, err
	}
	r.Title = "codespace box"
	m.mu.Lock()
	m.runs[r.ID] = r
	m.saveLocked()
	m.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		m.update(r, func() { r.State, r.Started = Running, time.Now().UTC() })
		args := []string{"codespace", "create", "-R", repo, "--idle-timeout", fmt.Sprintf("%dm", idle), "--retention-period", "1h", "--default-permissions"}
		if machine == "" {
			// gh asks interactively when a repo offers several machine types; pick the smallest.
			out, _, _ := m.cli(ctx, m.Dir, "gh", "api", "repos/"+repo+"/codespaces/machines", "--jq", "[.machines[]] | sort_by(.cpus) | .[0].name")
			machine = strings.TrimSpace(lastLine(out))
		}
		if machine != "" {
			args = append(args, "-m", machine)
		}
		out, code, err := m.cli(ctx, m.Dir, "gh", args...)
		name := strings.TrimSpace(lastLine(out))
		if err != nil || code != 0 || name == "" {
			m.finish(r, Failed, code, "gh codespace create: "+lastLine(out), out)
			return
		}
		m.update(r, func() { r.Remote = name; r.URL = "https://github.com/codespaces/" + name })
		boxName := "cs-" + r.ID
		// No systemd in a codespace: the join script ends by running the box in the foreground, so start it
		// detached and wait for the "approved" line.
		join := fmt.Sprintf(`set -e
command -v podman >/dev/null || { sudo apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq podman >/dev/null; }
curl -fsSL %s/join/%s -o /tmp/combo-join.sh
COMBO_JOIN_TICKET=%s setsid nohup sh /tmp/combo-join.sh -name %s > "$HOME/combo-box.log" 2>&1 < /dev/null &
for i in $(seq 1 90); do grep -q 'approved:' "$HOME/combo-box.log" && exit 0; sleep 2; done
cat "$HOME/combo-box.log" >&2; exit 1`, m.W.PublicURL, c.Agent, ticket, boxName)
		out2, code, err := m.cli(ctx, m.Dir, "gh", "codespace", "ssh", "-c", name, "--", "bash", "-lc", join)
		if err != nil || code != 0 {
			m.finish(r, Failed, code, "joining the codespace as a box failed: "+lastLine(out2), out+out2)
			_, _, _ = m.cli(context.Background(), m.Dir, "gh", "codespace", "delete", "-c", name, "--force")
			return
		}
		m.update(r, func() { r.Log = "box " + boxName + " joined" })
		_, _ = m.W.Bus.Send("owner", r.By, fmt.Sprintf("Codespace %s is up as your box %s. It stops after %d idle minutes; cancel %s deletes it.", name, boxName, idle, r.ID), nil, "")
	}()
	return m.view(r), nil
}

func (m *Manager) stopCodespace(r *Run) error {
	if r.Remote == "" {
		return errors.New("the codespace is still being created; try again shortly")
	}
	out, code, err := m.cli(context.Background(), m.Dir, "gh", "codespace", "delete", "-c", r.Remote, "--force")
	if err != nil || code != 0 {
		return fmt.Errorf("gh codespace delete: %s", lastLine(out))
	}
	m.finish(r, Cancelled, 0, "codespace deleted", out)
	return nil
}

// AgentLogins returns the owner's logins in the form agents get them: KEY=VALUE lines for their environment
// and files for ~/.config/combo/. home is the agent's home directory (for the Colab credentials path).
func AgentLogins(stateDir, home string) ([]byte, map[string][]byte) {
	var env bytes.Buffer
	files := map[string][]byte{}
	paths, _ := filepath.Glob(filepath.Join(stateDir, "secrets", "*.env"))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "GOOGLE_APPLICATION_CREDENTIALS=") {
				continue
			}
			env.WriteString(line + "\n")
		}
	}
	if raw, err := os.ReadFile(filepath.Join(stateDir, "secrets", "colab-adc.json")); err == nil {
		files["colab-adc.json"] = raw
		env.WriteString("GOOGLE_APPLICATION_CREDENTIALS=" + filepath.Join(home, ".config", "combo", "colab-adc.json") + "\n")
	}
	return env.Bytes(), files
}
