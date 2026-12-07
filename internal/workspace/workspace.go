// Package workspace is everything an agent can do, in one place: messages, files, delegation, git, boxes.
// The agent socket (for code in the repl) and the MCP tools (for the chat itself) are both thin layers on it,
// so the two always agree.
package workspace

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/ArulGandhi/devcontainer-mcp/internal/runner"
	"io"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/bus"
	"github.com/ArulGandhi/devcontainer-mcp/internal/events"
	"github.com/ArulGandhi/devcontainer-mcp/internal/githost"
	"github.com/ArulGandhi/devcontainer-mcp/internal/links"
	"github.com/ArulGandhi/devcontainer-mcp/internal/store"
	"github.com/ArulGandhi/devcontainer-mcp/internal/tasks"
)

// Caller is who is asking: an agent and, optionally, which of its threads (conversations).
type Caller struct {
	Agent  string
	Thread string
}

// Addr is the caller's mailbox address.
func (c Caller) Addr() string {
	if c.Thread == "" || c.Agent == "owner" {
		return c.Agent
	}
	return c.Agent + "/" + c.Thread
}

// Computer runs work on outside services (Kaggle, Colab, Codespaces). It is optional.
type Computer interface {
	Run(ctx context.Context, c Caller, req map[string]any) (any, error)
	Status(c Caller, id string) (any, error)
	List(c Caller) any
	Cancel(c Caller, id string) error
	Providers() []string
}

type W struct {
	Agents    []string
	PublicURL string
	Bus       *bus.Bus
	Events    *events.Hub
	Store     *store.Store
	Links     *links.Signer
	Git       *githost.Host
	Sched     *boxes.Scheduler
	Tasks     *tasks.Book
	Compute   Computer
	JoinCmd   func(agent string) string
	Log       *slog.Logger
	// Server describes the instance machine for agents (name, CPUs, memory); Logins names the owner's
	// login variables each agent's repl has (GH_TOKEN, KAGGLE_USERNAME, ...), never their values.
	Server map[string]any
	Logins []string
	// Runners run commands as each agent's own user (view renders documents with them).
	Runners map[string]runner.Runner

	mu       sync.Mutex
	sessions map[string]string // MCP session id -> thread name
}

// Wire connects the parts' change hooks to the event stream and the mailbox. Call it once.
func (w *W) Wire() {
	w.sessions = map[string]string{}
	w.Store.OnChange = func(e store.LogEntry) {
		w.Events.Publish("file", strings.Join(e.Paths, ","), nil, e)
	}
	w.Tasks.OnChange = func(t tasks.Task) {
		from, _ := bus.Split(t.From)
		to, _ := bus.Split(t.To)
		w.Events.Publish("task", t.ID, []string{from, to}, t)
		switch t.State {
		case tasks.StateOpen:
			_, _ = w.Bus.Send(t.From, t.To, fmt.Sprintf("New task %s from %s: %s\n\n%s\n\nAccept it with accept(%q), finish with finish(%q, note, files).", t.ID, t.From, t.Title, t.Brief, t.ID, t.ID), t.Files, t.ID)
		case tasks.Done, tasks.Failed:
			by := t.Taker
			if by == "" {
				by = t.To
			}
			_, _ = w.Bus.Send(by, t.From, fmt.Sprintf("Task %s (%s) is %s. %s", t.ID, t.Title, t.State, t.Note), t.Results, t.ID)
		case tasks.Dropped:
			_, _ = w.Bus.Send(t.From, t.To, fmt.Sprintf("Task %s (%s) was dropped. %s", t.ID, t.Title, t.Note), nil, t.ID)
		}
		if t.Project != "" {
			_ = w.Store.Log(t.Project, store.LogEntry{Who: t.From, Action: "task " + string(t.State), Note: t.ID + " " + t.Title, Paths: append(slices.Clone(t.Files), t.Results...)})
		}
	}
	if w.Sched != nil {
		w.Sched.OnFinish = func(t boxes.Task, jobDone bool) {
			w.Events.Publish("job", t.Job, []string{t.Agent}, map[string]any{"job": t.Job, "task": t.ID, "state": t.State, "exit_code": t.ExitCode, "job_done": jobDone, "label": t.Label})
		}
	}
}

// BindSession names the thread an MCP session speaks for.
func (w *W) BindSession(session, thread string) {
	if session == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.sessions) > 10000 {
		clear(w.sessions)
	}
	w.sessions[session] = thread
}

// SessionThread is the thread bound to an MCP session, or "main".
func (w *W) SessionThread(session string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.sessions[session]; ok {
		return t
	}
	return "main"
}

// Whoami describes the caller's world.
func (w *W) Whoami(c Caller) map[string]any {
	out := map[string]any{"me": c.Agent, "address": c.Addr(), "agents": w.Agents, "public_url": w.PublicURL}
	if w.Git != nil {
		out["git_url"] = w.Git.BaseURL()
	}
	if w.JoinCmd != nil {
		out["join_cmd"] = w.JoinCmd(c.Agent)
	}
	if w.Compute != nil {
		out["compute"] = w.Compute.Providers()
	}
	out["where_things_run"] = w.Places(c.Agent)
	return out
}

// Places tells an agent, from live state, which machines it has and what runs where. Agents guessed
// wrong without it (looking for podman inside a box, or using the owner's podman on the server).
func (w *W) Places(agent string) map[string]any {
	server := map[string]any{
		"what_runs_here": "your shell (shell tool: bash) and repl, and the shared file store; your home base",
		"you_are":        "unix user combo-" + agent + " (home and ~/work persist; other agents can't read them)",
		"notes": "A small always-on server: fine for glue, files, git, API calls, light Python/TS. " +
			"Don't run heavy jobs or containers here. You can't use podman/docker here: any podman you see belongs to the owner, not you. " +
			"Send heavy or long work to boxes (boxes tool) or compute (compute tool).",
	}
	for k, v := range w.Server {
		server[k] = v
	}
	if len(w.Logins) > 0 {
		server["logins"] = "the owner's logins are in your shell's and repl's environment: " + strings.Join(w.Logins, ", ") +
			" (gh, kaggle and colab work as the owner)"
	}
	out := map[string]any{"server": server}
	if w.Sched != nil {
		var list []map[string]any
		for _, b := range w.Sched.Boxes(agent) {
			list = append(list, map[string]any{"name": b.Name, "host": b.Host, "online": b.Online, "arch": b.Arch,
				"host_cpus": b.CPUs, "host_memory_mb": b.MemoryMB, "slots": b.Slots, "running": len(b.Running)})
		}
		boxes := map[string]any{
			"what_runs_here": "heavy or long work. From your shell: box run -- 'cmd' (waits, prints output, exit code); box run -f local.file -o 'out/**' -- cmd copies files along and brings results back. Or the boxes tool.",
			"how": "Each task runs as user dev INSIDE a Debian container on the box: you are already in the container, " +
				"so there is no podman or docker in there and you don't need one. sudo apt-get update && sudo apt-get install -y PKG works. " +
				"Each task starts in a fresh folder ($COMBO_TASK_DIR): inputs arrive in ./in, put results in ./out and list them in outputs. " +
				"$COMBO_WORK (~/work) persists between tasks on the same box (clones, caches). " +
				"Installed: bash, git, curl, jq, python3 + pip/venv, bun, gh (GH_TOKEN set when the box has GitHub access), make, g++.",
			"yours": list,
		}
		if len(list) == 0 {
			boxes["yours"] = "none online; ask the owner to add one"
		}
		out["boxes"] = boxes
	}
	if w.Compute != nil {
		out["compute"] = map[string]any{"providers": w.Compute.Providers(),
			"what_runs_here": "single runs on Kaggle or Colab GPUs (or a Codespace as a temporary box), through the compute tool"}
	} else {
		out["compute"] = "no Kaggle/Colab/Codespaces set up yet"
	}
	return out
}

// ---- messages

// MsgView is a message plus fresh download links for its files.
type MsgView struct {
	bus.Msg
	Links map[string]string `json:"links,omitempty"`
}

func (w *W) view(msgs []bus.Msg) []MsgView {
	out := make([]MsgView, 0, len(msgs))
	for _, m := range msgs {
		v := MsgView{Msg: m}
		for _, f := range m.Files {
			if l, err := w.Links.Make(http.MethodGet, f, 60); err == nil {
				if v.Links == nil {
					v.Links = map[string]string{}
				}
				v.Links[f] = l.URL
			}
		}
		out = append(out, v)
	}
	return out
}

func (w *W) checkFiles(files []string) ([]string, error) {
	var out []string
	for _, f := range files {
		e, err := w.Store.Stat(f, false)
		if err != nil {
			return nil, fmt.Errorf("file %s: %w", f, err)
		}
		out = append(out, e.Path)
	}
	return out, nil
}

// Say sends a message, with store files attached by path.
func (w *W) Say(c Caller, to, text string, files []string) (map[string]any, error) {
	files, err := w.checkFiles(files)
	if err != nil {
		return nil, err
	}
	got, err := w.Bus.Send(c.Addr(), to, text, files, "")
	if err != nil {
		return nil, err
	}
	w.Log.Info("say", "from", c.Addr(), "to", got, "bytes", len(text), "files", len(files))
	return map[string]any{"delivered_to": got}, nil
}

// Inbox returns unread mail and marks it read (peek leaves it unread).
func (w *W) Inbox(c Caller, peek bool) []MsgView {
	if peek {
		return w.view(w.Bus.Unread(c.Addr()))
	}
	return w.view(w.Bus.Take(c.Addr()))
}

func (w *W) History(c Caller, n int) []MsgView {
	return w.view(w.Bus.History(c.Agent, min(max(n, 1), 500)))
}

// ---- wait: one long poll over everything an agent may be waiting for

// WaitResult is what wait returns. Cursor goes into the next call so nothing is missed or repeated.
type WaitResult struct {
	Messages []MsgView      `json:"messages,omitempty"`
	Events   []events.Event `json:"events,omitempty"`
	Cursor   int64          `json:"cursor"`
	TimedOut bool           `json:"timed_out,omitempty"`
	Waiting  []string       `json:"waiting_for"`
	Pending  map[string]int `json:"-"`
}

// Wait blocks until something in on happens, or timeout. on items:
//
//	inbox            new mail for this thread (returned as messages, marked read)
//	tasks            any change to a task you gave or took;  task:ID  one task
//	jobs             any of your box tasks ending;           job:ID   one job
//	compute          any of your compute runs changing;      compute:ID
//	file:GLOB        a file matching GLOB stored or changed (e.g. file:report/*.pdf)
//
// Empty on means inbox, tasks, jobs and compute.
func (w *W) Wait(ctx context.Context, c Caller, on []string, cursor int64, timeout time.Duration) (WaitResult, error) {
	if len(on) == 0 {
		on = []string{"inbox", "tasks", "jobs", "compute"}
	}
	for _, o := range on {
		kind, _, _ := strings.Cut(o, ":")
		if !slices.Contains([]string{"inbox", "tasks", "task", "jobs", "job", "compute", "file"}, kind) {
			return WaitResult{}, fmt.Errorf("unknown wait target %q", o)
		}
	}
	addr := c.Addr()
	wantInbox := slices.Contains(on, "inbox")
	if cursor <= 0 {
		cursor = w.Events.Cursor()
	}
	res := WaitResult{Waiting: on}
	if wantInbox {
		if m := w.Bus.Take(addr); len(m) > 0 {
			res.Messages, res.Cursor = w.view(m), w.Events.Cursor()
			return res, nil
		}
	}
	match := func(e events.Event) bool {
		if !e.For(c.Agent) {
			return false
		}
		for _, o := range on {
			kind, arg, _ := strings.Cut(o, ":")
			switch {
			case kind == "inbox" && e.Kind == "message":
				if m, ok := e.Data.(bus.Msg); ok && bus.For(m, addr) {
					return true
				}
			case (kind == "tasks" || kind == "task" && arg == e.Key) && e.Kind == "task",
				(kind == "jobs" || kind == "job" && arg == e.Key) && e.Kind == "job",
				(kind == "compute" && (arg == "" || arg == e.Key)) && e.Kind == "compute":
				return true
			case kind == "file" && e.Kind == "file":
				for _, p := range strings.Split(e.Key, ",") {
					if ok, _ := path.Match(arg, p); ok || strings.HasPrefix(p, strings.TrimSuffix(arg, "*")) && strings.HasSuffix(arg, "/*") {
						return true
					}
				}
			}
		}
		return false
	}
	evs, next := w.Events.Wait(ctx, cursor, match, timeout)
	res.Cursor = next
	for _, e := range evs {
		if e.Kind == "message" {
			continue // delivered below, through the mailbox so it is marked read
		}
		res.Events = append(res.Events, e)
	}
	if wantInbox {
		res.Messages = w.view(w.Bus.Take(addr))
	}
	res.TimedOut = len(res.Events) == 0 && len(res.Messages) == 0
	return res, nil
}

// ---- files

func (w *W) logFile(c Caller, action string, paths []string, note string, e store.Entry) {
	if len(paths) == 0 {
		return
	}
	_, project, err := store.Clean(paths[0])
	if err != nil {
		return
	}
	_ = w.Store.Log(project, store.LogEntry{Who: c.Addr(), Action: action, Paths: paths, Note: note, Bytes: e.Size, SHA256: e.SHA256})
}

func (w *W) List(prefix string, deep bool) ([]store.Entry, error) { return w.Store.List(prefix, deep) }

func (w *W) Find(q string, limit int) ([]store.Entry, error) {
	return w.Store.Find(q, min(max(limit, 1), 200))
}

func (w *W) ReadLog(project string, n int, q string) ([]map[string]any, error) {
	return w.Store.ReadLog(project, min(max(n, 1), 500), q)
}

// Note writes a line to a project's log: what was done, decided, or where things are.
func (w *W) Note(c Caller, project, note string, paths []string) error {
	if strings.TrimSpace(note) == "" || len(note) > 4000 {
		return errors.New("note must be 1 to 4000 characters")
	}
	return w.Store.Log(project, store.LogEntry{Who: c.Addr(), Action: "note", Note: note, Paths: paths})
}

func (w *W) Copy(c Caller, src, dst string) ([]store.Entry, error) {
	out, err := w.Store.Copy(src, dst)
	if len(out) > 0 {
		w.logFile(c, "copy", []string{dst}, "from "+src, store.Entry{})
	}
	return out, err
}

func (w *W) Move(c Caller, src, dst string) error {
	if err := w.Store.Move(src, dst); err != nil {
		return err
	}
	w.logFile(c, "move", []string{dst}, "from "+src, store.Entry{})
	return nil
}

func (w *W) Delete(c Caller, p string) error {
	if err := w.Store.Delete(p); err != nil {
		return err
	}
	w.logFile(c, "delete", []string{p}, "", store.Entry{})
	return nil
}

// Link makes a signed URL for one file: mode get (download) or put (upload a new file).
func (w *W) Link(c Caller, p, mode string, minutes int) (map[string]any, error) {
	method := http.MethodGet
	switch strings.ToLower(mode) {
	case "", "get":
	case "put":
		method = http.MethodPut
		if _, err := w.Store.Stat(p, false); err == nil {
			return nil, fmt.Errorf("%s exists; files are never overwritten, pick a new name", p)
		}
	default:
		return nil, errors.New(`mode is "get" or "put"`)
	}
	out := map[string]any{}
	if method == http.MethodGet {
		e, err := w.Store.Stat(p, true)
		if err != nil {
			return nil, err
		}
		if e.Dir {
			return nil, errors.New("links are for files; list the folder and link each file")
		}
		out["bytes"], out["sha256"] = e.Size, e.SHA256
	}
	l, err := w.Links.Make(method, p, minutes)
	if err != nil {
		return nil, err
	}
	out["url"], out["method"], out["expires"], out["curl"] = l.URL, l.Method, l.Expires, l.Curl
	w.Log.Info("file link", "who", c.Addr(), "method", method, "path", p)
	return out, nil
}

// PutBytes stores data sent inline (text or base64), for clients that can't upload over HTTP.
func (w *W) PutBytes(c Caller, p string, data []byte) (store.Entry, error) {
	e, err := w.Store.Put(p, strings.NewReader(string(data)), int64(len(data)), "")
	if err != nil {
		return e, err
	}
	w.logFile(c, "put", []string{e.Path}, "", e)
	return e, nil
}

// Decode turns inline content into bytes: base64 when encoding is "base64", else the text itself.
func Decode(content, encoding string) ([]byte, error) {
	if encoding == "base64" {
		return base64.StdEncoding.DecodeString(strings.TrimSpace(content))
	}
	return []byte(content), nil
}

var fetchClient = &http.Client{Timeout: 10 * time.Minute}

// Import downloads a URL (for example a ChatGPT file's download_url) into the store.
func (w *W) Import(ctx context.Context, c Caller, url, dest string) (store.Entry, error) {
	if !strings.HasPrefix(url, "https://") {
		return store.Entry{}, errors.New("only https URLs can be imported")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return store.Entry{}, err
	}
	resp, err := fetchClient.Do(req)
	if err != nil {
		return store.Entry{}, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return store.Entry{}, fmt.Errorf("download: %s: %s", resp.Status, b)
	}
	e, err := w.Store.Put(dest, resp.Body, resp.ContentLength, "")
	if err != nil {
		return e, err
	}
	w.logFile(c, "import", []string{e.Path}, "", e)
	return e, nil
}

// ---- delegation

func (w *W) Delegate(c Caller, to, title, brief, project string, files []string) (tasks.Task, error) {
	if err := w.Bus.Check(to); err != nil {
		return tasks.Task{}, err
	}
	if project != "" {
		if _, _, err := store.Clean(project); err != nil {
			return tasks.Task{}, err
		}
	}
	files, err := w.checkFiles(files)
	if err != nil {
		return tasks.Task{}, err
	}
	return w.Tasks.Create(c.Addr(), to, title, brief, project, files)
}

func (w *W) TaskList(c Caller, all bool) []tasks.Task { return w.Tasks.List(c.Agent, all) }

func (w *W) Task(c Caller, id string) (tasks.Task, error) { return w.Tasks.Get(c.Agent, id) }

func (w *W) UpdateTask(c Caller, id string, to tasks.State, note string, results []string) (tasks.Task, error) {
	results, err := w.checkFiles(results)
	if err != nil {
		return tasks.Task{}, err
	}
	return w.Tasks.Update(c.Addr(), id, to, note, results)
}

// Open builds a workspace with its own state under dir: bus.jsonl, tasks.json and files/. Git, boxes and
// compute are added by the caller. Wire is already called.
func Open(dir, publicURL string, agents []string, key []byte, log *slog.Logger) (*W, error) {
	ev := events.New()
	b, err := bus.Open(dir, append(slices.Clone(agents), "owner"), ev)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(dir+"/files", store.Options{})
	if err != nil {
		return nil, err
	}
	tb, err := tasks.Open(dir + "/tasks.json")
	if err != nil {
		return nil, err
	}
	w := &W{Agents: agents, PublicURL: publicURL, Bus: b, Events: ev, Store: st, Tasks: tb,
		Links: links.NewSigner(key, publicURL), Log: log}
	w.Wire()
	return w, nil
}

// WrapTask turns a box task with inputs or outputs into a bash script that fetches the inputs into in/ of
// the task's folder (the current directory, fresh for each task), runs the task there, and uploads files
// matching the output globs (relative to that folder) to the store, all through signed links, so the box
// needs no other credentials. The task's exit code is kept.
func (w *W) WrapTask(t boxes.Task) (string, error) {
	minutes := int(t.Timeout.Minutes()) + 60
	minutes = min(max(minutes, 60), links.MaxMinutes)
	var b strings.Builder
	b.WriteString("set +e\n__combo_dir=$(pwd)\nmkdir -p in out || exit 97\n")
	for _, in := range t.Inputs {
		e, err := w.Store.Stat(in, false)
		if err != nil {
			return "", fmt.Errorf("input %s: %w", in, err)
		}
		if e.Dir {
			return "", fmt.Errorf("input %s is a folder; list its files", in)
		}
		l, err := w.Links.Make(http.MethodGet, e.Path, minutes)
		if err != nil {
			return "", err
		}
		name := path.Base(e.Path)
		fmt.Fprintf(&b, "curl -fsS --retry 3 -o %s %s || { echo 'combo: could not fetch input %s' >&2; exit 98; }\n",
			shq("in/"+name), shq(l.URL), strings.ReplaceAll(e.Path, "'", ""))
	}
	b.WriteString("(\n" + t.Script + "\n)\n__combo_status=$?\n")
	if len(t.Outputs) > 0 {
		dir := t.OutDir
		if dir == "" {
			project := "runs"
			if len(t.Inputs) > 0 {
				_, project, _ = store.Clean(t.Inputs[0])
			}
			dir = project + "/runs/" + t.ID
		}
		if _, _, err := store.Clean(dir); err != nil {
			return "", fmt.Errorf("output_dir: %w", err)
		}
		base, err := w.Links.MakePrefix(dir, minutes)
		if err != nil {
			return "", err
		}
		b.WriteString("cd \"$__combo_dir\" || exit 97\nshopt -s nullglob globstar\nfor __f in")
		for _, g := range t.Outputs {
			if strings.Contains(g, "..") || strings.HasPrefix(g, "/") {
				return "", fmt.Errorf("output glob %q must be relative to the task folder", g)
			}
			b.WriteString(" " + globq(g))
		}
		fmt.Fprintf(&b, `; do
  [ -f "$__f" ] || continue
  __u=$(jq -rn --arg p "${__f#./}" '$p|@uri' | sed 's/%%2F/\//g')
  curl -fsS --retry 3 -T "$__f" %s/"$__u" >/dev/null && echo "combo: saved $__f to %s/" >&2 || echo "combo: could not upload $__f" >&2
done
`, shq(base), dir)
	}
	b.WriteString("exit $__combo_status\n")
	return b.String(), nil
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// globq quotes a glob so only its wildcards stay active.
func globq(g string) string {
	var b strings.Builder
	for _, r := range g {
		if r == '*' || r == '?' {
			b.WriteRune(r)
			continue
		}
		b.WriteString(shq(string(r)))
	}
	return b.String()
}
