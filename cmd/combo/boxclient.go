package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

// The box client is what agents type in their shell on the server to use their boxes (the owner's machines,
// e.g. a Raspberry Pi, where each task runs inside a container). It talks to combo over the agent's own socket.
// Installed as /usr/local/bin/box (a link to combo).

const boxUsage = `box: run commands on your boxes (the owner's machines; each command runs inside a container there)

  box ls                                  your boxes: online, arch, CPUs, memory, slots
  box run [flags] -- COMMAND...           run COMMAND on a box and wait; prints its output, exits with its code
      -b NAME      on this box (default: any free one)      -a ARCH   amd64 or arm64
      -f FILE      copy a local file along (repeatable); it appears in the command's working folder
      -o GLOB      bring files matching GLOB back here when done (repeatable), e.g. -o 'out/**' -o '*.png'
      -t SECONDS   time limit (default 600)                 -d        detach: print the job id and return
      -e K=V       environment variable (repeatable)
  box jobs                                your recent jobs
  box job ID                              a job's state and output
  box cancel ID                           stop a job

Each run starts in a fresh folder on the box. ~/work there ($COMBO_WORK) persists between runs (clones, caches).
Inside: bash, git, gh, curl, jq, python3 + pip/venv, bun, make, g++; sudo apt-get update && sudo apt-get install -y PKG works.
There is no podman/docker inside a box: you are already in the container.
Examples:
  box run -- 'uname -m; nproc'
  box run -f train.py -f data.csv -o 'out/**' -- python3 train.py
  box run -b raspberrypi -t 3600 -d -- 'git clone https://github.com/me/repo && cd repo && make test'
`

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type boxAPI struct {
	c      *http.Client
	thread string
}

func newBoxAPI() (*boxAPI, error) {
	sock := os.Getenv("COMBO_SOCK")
	if sock == "" {
		return nil, errors.New("COMBO_SOCK is not set: run box from your combo shell on the server")
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}
	return &boxAPI{c: &http.Client{Transport: tr}, thread: os.Getenv("COMBO_THREAD")}, nil
}

func (a *boxAPI) do(ctx context.Context, method, p string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://combo"+p, body)
	if err != nil {
		return err
	}
	if a.thread != "" {
		req.Header.Set("X-Combo-Thread", a.thread)
	}
	if body != nil && method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s %s: %s", method, p, strings.TrimSpace(string(msg)))
	}
	if w, ok := out.(io.Writer); ok {
		_, err = io.Copy(w, resp.Body)
		return err
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (a *boxAPI) post(ctx context.Context, p string, in, out any) error {
	raw, _ := json.Marshal(in)
	return a.do(ctx, http.MethodPost, p, bytes.NewReader(raw), out)
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

type boxTask struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	State    string `json:"state"`
	Box      string `json:"box"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error"`
}

func taskDone(t boxTask) bool {
	return t.State == "done" || t.State == "failed" || t.State == "cancelled"
}

func boxClient(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(boxUsage)
		return nil
	}
	api, err := newBoxAPI()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "ls", "list":
		var list []struct {
			Name     string   `json:"name"`
			Host     string   `json:"host"`
			Online   bool     `json:"online"`
			Arch     string   `json:"arch"`
			CPUs     int      `json:"cpus"`
			MemoryMB int      `json:"memory_mb"`
			Slots    int      `json:"slots"`
			Running  []string `json:"running"`
		}
		if err := api.do(ctx, http.MethodGet, "/boxes", nil, &list); err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Println("no boxes yet: ask the owner to add one")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "BOX\tONLINE\tARCH\tHOST CPUS\tHOST MEM\tSLOTS\tBUSY")
		for _, b := range list {
			fmt.Fprintf(tw, "%s\t%v\t%s\t%d\t%d MB\t%d\t%d\n", b.Name, b.Online, b.Arch, b.CPUs, b.MemoryMB, b.Slots, len(b.Running))
		}
		return tw.Flush()
	case "run":
		return boxClientRun(ctx, api, args[1:])
	case "jobs":
		return api.do(ctx, http.MethodGet, "/jobs", nil, prettyJSON{os.Stdout})
	case "job":
		if len(args) < 2 {
			return errors.New("usage: box job ID")
		}
		return api.do(ctx, http.MethodGet, "/jobs/"+url.PathEscape(args[1]), nil, prettyJSON{os.Stdout})
	case "cancel":
		if len(args) < 2 {
			return errors.New("usage: box cancel ID")
		}
		return api.post(ctx, "/jobs/"+url.PathEscape(args[1])+"/cancel", map[string]any{}, prettyJSON{os.Stdout})
	default:
		return fmt.Errorf("unknown box command %q (box help)", args[0])
	}
}

type prettyJSON struct{ w io.Writer }

func (p prettyJSON) Write(b []byte) (int, error) {
	var buf bytes.Buffer
	if json.Indent(&buf, b, "", "  ") == nil {
		buf.WriteByte('\n')
		_, err := p.w.Write(buf.Bytes())
		return len(b), err
	}
	return p.w.Write(b)
}

func boxClientRun(ctx context.Context, api *boxAPI, args []string) error {
	fs := flag.NewFlagSet("box run", flag.ContinueOnError)
	box := fs.String("b", "", "box name")
	arch := fs.String("a", "", "amd64 or arm64")
	timeout := fs.Int("t", 600, "time limit in seconds")
	detach := fs.Bool("d", false, "detach")
	var files, outs, envs multiFlag
	fs.Var(&files, "f", "local file to copy along")
	fs.Var(&outs, "o", "glob to bring back")
	fs.Var(&envs, "e", "K=V")
	fs.Usage = func() { fmt.Fprint(os.Stderr, boxUsage) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmd := fs.Args()
	if len(cmd) == 0 {
		return errors.New("nothing to run: box run [flags] -- COMMAND")
	}
	script := cmd[0]
	if len(cmd) > 1 {
		q := make([]string, len(cmd))
		for i, c := range cmd {
			q[i] = shellQuoteArg(c)
		}
		script = strings.Join(q, " ")
	}
	env := map[string]string{}
	for _, e := range envs {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			return fmt.Errorf("-e %q: want K=V", e)
		}
		env[k] = v
	}
	idb := make([]byte, 4)
	_, _ = rand.Read(idb)
	run := time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(idb)
	base := "scratch/box/" + run

	// Local files go to the store, then into the task's in/ folder; link them into the working folder.
	var inputs []string
	seen := map[string]bool{}
	for _, f := range files {
		name := filepath.Base(f)
		if seen[name] {
			return fmt.Errorf("two -f files are named %s", name)
		}
		seen[name] = true
		fh, err := os.Open(f)
		if err != nil {
			return err
		}
		st, _ := fh.Stat()
		if st.IsDir() {
			fh.Close()
			return fmt.Errorf("-f %s is a folder: tar it first (tar czf x.tgz %s)", f, f)
		}
		p := base + "/in/" + name
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, "http://combo/raw/"+escapePath(p), fh)
		req.ContentLength = st.Size()
		req.Header.Set("X-Combo-Note", "box run input")
		if api.thread != "" {
			req.Header.Set("X-Combo-Thread", api.thread)
		}
		resp, err := api.c.Do(req)
		fh.Close()
		if err != nil {
			return err
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("copy %s: %s", f, strings.TrimSpace(string(msg)))
		}
		inputs = append(inputs, p)
	}
	if len(inputs) > 0 {
		script = "for __f in in/*; do ln -sf \"$__f\" .; done\n" + script
	}
	task := map[string]any{"script": script, "label": "box run", "timeout_seconds": *timeout}
	if *box != "" {
		task["box"] = *box
	}
	if *arch != "" {
		task["arch"] = *arch
	}
	if len(env) > 0 {
		task["env"] = env
	}
	if len(inputs) > 0 {
		task["inputs"] = inputs
	}
	if len(outs) > 0 {
		task["outputs"] = []string(outs)
		task["output_dir"] = base + "/results" // outputs keep their paths: -o 'out/**' lands at results/out/...
	}
	var sub struct {
		Job   string   `json:"job"`
		Tasks []string `json:"tasks"`
	}
	if err := api.post(ctx, "/jobs", map[string]any{"tasks": []any{task}}, &sub); err != nil {
		return err
	}
	if *detach {
		fmt.Printf("%s\n(box job %s shows it; box cancel %s stops it; outputs land in the store at %s/results)\n", sub.Job, sub.Job, sub.Job, base)
		return nil
	}
	fmt.Fprintf(os.Stderr, "box: job %s queued\n", sub.Job)
	var t boxTask
	for {
		var tasks []boxTask
		err := api.do(ctx, http.MethodGet, "/jobs/"+sub.Job+"?wait=50", nil, &tasks)
		if ctx.Err() != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = api.post(cctx, "/jobs/"+sub.Job+"/cancel", map[string]any{}, nil)
			cancel()
			return fmt.Errorf("interrupted; job %s cancelled", sub.Job)
		}
		if err != nil {
			return err
		}
		if len(tasks) > 0 && taskDone(tasks[0]) {
			t = tasks[0]
			break
		}
	}
	os.Stdout.WriteString(t.Stdout)
	os.Stderr.WriteString(t.Stderr)
	if len(outs) > 0 {
		if err := boxFetch(ctx, api, base+"/results"); err != nil {
			fmt.Fprintf(os.Stderr, "box: could not bring outputs back: %v\n", err)
		}
	}
	switch t.State {
	case "done":
		if t.ExitCode != 0 {
			os.Exit(min(max(t.ExitCode, 1), 255))
		}
		return nil
	default:
		return fmt.Errorf("job %s %s on %s: %s", sub.Job, t.State, t.Box, t.Error)
	}
}

// boxFetch copies every file under dir in the store to the same relative path here.
func boxFetch(ctx context.Context, api *boxAPI, dir string) error {
	var entries []struct {
		Path string `json:"path"`
		Dir  bool   `json:"dir"`
	}
	if err := api.do(ctx, http.MethodGet, "/files?prefix="+url.QueryEscape(dir)+"&deep=1", nil, &entries); err != nil {
		if strings.Contains(err.Error(), "not found") {
			fmt.Fprintln(os.Stderr, "box: no output files matched")
			return nil
		}
		return err
	}
	n := 0
	for _, e := range entries {
		if e.Dir {
			continue
		}
		rel := strings.TrimPrefix(e.Path, dir+"/")
		if rel == e.Path || strings.Contains(rel, "..") || path.IsAbs(rel) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return err
		}
		f, err := os.Create(rel)
		if err != nil {
			return err
		}
		err = api.do(ctx, http.MethodGet, "/raw/"+escapePath(e.Path), nil, f)
		f.Close()
		if err != nil {
			return err
		}
		n++
	}
	fmt.Fprintf(os.Stderr, "box: brought back %d file(s) (also kept in the store at %s)\n", n, dir)
	return nil
}

func shellQuoteArg(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,+@%", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
