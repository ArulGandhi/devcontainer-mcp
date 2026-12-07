// Package agenttools is the agent's MCP surface besides repl: plain tools for chat clients (claude.ai,
// ChatGPT) that can't, or shouldn't have to, write code to message, move files, delegate or compute.
// Every tool is a thin call into the workspace, like the repl prelude.
package agenttools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/bus"
	"github.com/ArulGandhi/devcontainer-mcp/internal/mcp"
	"github.com/ArulGandhi/devcontainer-mcp/internal/tasks"
	"github.com/ArulGandhi/devcontainer-mcp/internal/workspace"
)

const (
	maxWaitSeconds = 50 // under client tool-call timeouts; the model calls wait again to keep watching
	inlineText     = 64 << 10
	inlineBlob     = 1 << 20
	maxPutBytes    = 8 << 20
)

type T struct {
	agent string
	w     *workspace.W

	viewMu   sync.Mutex
	viewJobs map[string]string // preview folder -> box job converting into it
}

// New returns the tools for one agent.
func New(agent string, w *workspace.W) []mcp.Tool {
	t := &T{agent: agent, w: w}
	threadProp := map[string]any{"type": "string", "description": "Your thread (conversation) name, if you didn't set one with hello. Default: the name given to hello, else main."}
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	arr := func(d string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": d}
	}
	integer := func(d string) map[string]any { return map[string]any{"type": "integer", "description": d} }
	obj := func(props map[string]any, req ...string) map[string]any {
		props["thread"] = threadProp
		if req == nil {
			req = []string{} // "required": null is invalid JSON Schema, and ChatGPT drops every tool over it
		}
		return map[string]any{"type": "object", "properties": props, "required": req, "additionalProperties": false}
	}
	ro := map[string]any{"readOnlyHint": true}
	tools := []mcp.Tool{
		{Name: "hello", Description: "Name this conversation so other agents and threads can reach it (address " + agent + "/NAME), " +
			"and see who is around, your unread mail and open tasks. Call it first in a new chat, with a short name for the work (e.g. report, gpu-train).",
			InputSchema: obj(map[string]any{"name": str("Thread name: lower-case letters, digits, . _ -")}, "name"), Call: t.hello},
		{Name: "say", Description: "Send a message to another agent (" + strings.Join(w.Agents, ", ") + "), one of its threads (agent/thread), \"owner\" (the human), or \"all\". " +
			"Attach stored files by path; the receiver gets download links.",
			InputSchema: obj(map[string]any{"to": str("agent, agent/thread, owner, or all"), "text": str("The message"), "files": arr("Store paths to attach, e.g. report/out.pdf")}, "to", "text"), Call: t.say},
		{Name: "wait", Description: fmt.Sprintf("Watch for things to happen, like a monitor: new mail, task updates, box jobs ending, compute runs, files arriving. "+
			"Blocks up to %d seconds and returns what happened plus a cursor; call again with that cursor to keep watching without missing anything. "+
			"on: inbox, tasks, task:ID, jobs, job:ID, compute, compute:ID, file:PROJECT/GLOB. Default: inbox, tasks, jobs, compute.", maxWaitSeconds),
			InputSchema: obj(map[string]any{"on": arr("What to watch"), "cursor": integer("From the previous wait"), "seconds": integer(fmt.Sprintf("1 to %d (default %d)", maxWaitSeconds, maxWaitSeconds))}),
			Call:        t.wait},
		{Name: "inbox", Description: "Your unread mail (marked read unless peek), or recent history with history=true.",
			InputSchema: obj(map[string]any{"peek": map[string]any{"type": "boolean"}, "history": map[string]any{"type": "boolean"}}), Call: t.inbox, Annotations: ro},
		{Name: "files", Description: "The shared file store on the instance (persistent; every agent sees it). Paths are PROJECT/dir/file.ext. op:\n" +
			"  ls [path] [deep]   find query            log [project] [query] (who did what; start here to catch up)\n" +
			"  note project text  (write to the project log: decisions, where things are)\n" +
			"  get path           (download link; small files inline)    link path mode=get|put [minutes]  (signed URL for curl from a sandbox)\n" +
			"  copy path dst      move path dst         delete path (to the project's trash)\n" +
			"Files are never overwritten: save new versions under new names. From a sandbox with network, move bytes with link + curl; else put_file.",
			InputSchema: obj(map[string]any{"op": str("ls, find, log, note, get, link, copy, move, delete"), "path": str("Store path (or project for log/note)"),
				"dst": str("Destination for copy/move"), "query": str("Words for find/log"), "text": str("For note"), "mode": str("get or put (link)"),
				"minutes": integer("Link lifetime, 1-1440 (default 15)"), "deep": map[string]any{"type": "boolean"}, "n": integer("How many log lines (default 30)")}, "op"),
			Call: t.files},
		{Name: "put_file", Description: "Save a file into the store from content in this call: text, or base64 for binary (up to 8 MB). " +
			"Use it when you can't upload with a link (no network in your sandbox).",
			InputSchema: obj(map[string]any{"path": str("New store path, e.g. report/v2/summary.md"), "content": str("The file's content"),
				"encoding": str("text (default) or base64"), "note": str("Optional line for the project log")}, "path", "content"),
			Call: t.putFile},
		{Name: "import_file", Description: "Save a file you were given in this chat (an attachment, or a file you made) into the store at path.",
			InputSchema: obj(map[string]any{
				"file": map[string]any{"type": "object", "description": "The file", "properties": map[string]any{
					"download_url": str("URL to fetch"), "file_id": str("File id"), "mime_type": str("MIME type"), "file_name": str("Name")},
					"required": []string{"download_url", "file_id"}, "additionalProperties": false},
				"path": str("Store path or folder (ending in /) to save it to, e.g. report/input.pdf"), "dest": str("Same as path (older name)"),
				"note": str("Optional line for the project log")}, "file"),
			Meta: map[string]any{"openai/fileParams": []string{"file"}}, Call: t.importFile},
		{Name: "delegate", Description: "Hand work to another agent and track it, or handle work handed to you. op:\n" +
			"  give to title brief [project] [files]   list [all]   show id\n" +
			"  accept id   finish id note [files]   fail id note   drop id (withdraw one you gave)\n" +
			"The other side is told by message; use wait on task:ID to block until it's done.",
			InputSchema: obj(map[string]any{"op": str("give, list, show, accept, finish, fail, drop"), "to": str("Agent or agent/thread"), "title": str("Short title"),
				"brief": str("What to do, inputs, what done looks like"), "project": str("Store project the work belongs to"), "files": arr("Store paths (inputs, or results for finish)"),
				"id": str("Task id"), "note": str("Result summary or reason"), "all": map[string]any{"type": "boolean"}}, "op"),
			Call: t.delegate},
	}
	if w.Runners[agent] != nil {
		tools = append(tools, t.viewTool(str, integer, obj))
	}
	if w.Sched != nil {
		tools = append(tools, mcp.Tool{Name: "boxes", Description: "Heavy or long shell work on your boxes: the owner's machines (e.g. raspberrypi, arm64) that run your tasks. " +
			"Each task is a bash script run as user dev INSIDE a Debian container on the box. You are already in the container: " +
			"there is no podman/docker inside and you don't need one. sudo apt-get update && sudo apt-get install -y PKG works; python3+pip, bun, git, gh, curl, jq are there. " +
			"Each task starts in a fresh folder: inputs (store paths) arrive in ./in, write results to ./out and list them in outputs " +
			"(globs relative to the task folder, e.g. out/**); they are uploaded to output_dir in the store (default PROJECT/runs/TASK). " +
			"~/work ($COMBO_WORK) persists between tasks on a box. op:\n" +
			"  list                 your boxes: online, arch, CPUs, memory, slots\n" +
			"  run tasks [wait]     start tasks; returns a job id (results inline if they finish within wait seconds)\n" +
			"  job id [wait]   jobs   cancel id\n" +
			"Results: stdout, stderr, exit code. For long jobs use wait(on=[job:ID]).",
			InputSchema: obj(map[string]any{"op": str("list, run, job, jobs, cancel"), "tasks": map[string]any{"type": "array", "description": "For run",
				"items": map[string]any{"type": "object", "required": []string{"script"}, "properties": map[string]any{
					"script":          str("bash script"),
					"box":             str("Run on this box (default: any free one)"),
					"arch":            str("amd64 or arm64"),
					"env":             map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Environment variables"},
					"timeout_seconds": integer("Default 600"),
					"retries":         integer("Retries if the box disappears (default 0)"),
					"label":           str("Short name for the task"),
					"inputs":          arr("Store files fetched to ./in before the script runs"),
					"outputs":         arr("Globs in the task folder to upload after, e.g. out/**"),
					"output_dir":      str("Store folder for outputs (default PROJECT/runs/TASK)")}}},
				"id": str("Job or task id"), "wait": integer("Seconds to wait for results (0-50, default 20)")}, "op"),
			Call: t.boxes})
	}
	if w.Compute != nil {
		tools = append(tools, mcp.Tool{Name: "compute", Description: "Run heavy work on outside compute the instance has accounts for (" + strings.Join(w.Compute.Providers(), ", ") + "). One run at a time per call. op:\n" +
			"  run provider script [lang] [inputs] [outputs] [accelerator] [timeout_minutes] [project]\n" +
			"  status id   list   cancel id\n" +
			"Inputs are store paths staged next to the script; outputs come back to PROJECT/runs/ID/. Use wait(on=[compute:ID]).",
			InputSchema: obj(map[string]any{"op": str("run, status, list, cancel"), "provider": str("kaggle, colab, ..."), "script": str("The code"),
				"lang": str("py, ipynb or sh"), "inputs": arr("Store paths"), "outputs": arr("Globs to bring back (default: everything written)"),
				"accelerator": str("e.g. T4, P100, TPU (provider-specific)"), "timeout_minutes": integer("Limit"), "project": str("Store project"), "id": str("Run id"),
				"title": str("Short name")}, "op"),
			Call: t.compute})
	}
	return tools
}

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("%w: %v", mcp.ErrInvalidParams, err)
	}
	return v, nil
}

func (t *T) caller(ctx context.Context, thread string) workspace.Caller {
	if thread == "" || !bus.ValidThread(thread) {
		thread = t.w.SessionThread(mcp.Session(ctx))
	}
	return workspace.Caller{Agent: t.agent, Thread: thread}
}

func asJSON(v any) mcp.Result {
	b, _ := json.MarshalIndent(v, "", " ")
	return mcp.Result{Text: string(b)}
}

func (t *T) hello(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct{ Name, Thread string }](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	name := strings.ToLower(strings.TrimSpace(a.Name))
	if !bus.ValidThread(name) {
		return mcp.Result{}, fmt.Errorf("%w: name: lower-case letters, digits, . _ -, up to 32", mcp.ErrInvalidParams)
	}
	t.w.BindSession(mcp.Session(ctx), name)
	c := workspace.Caller{Agent: t.agent, Thread: name}
	out := t.w.Whoami(c)
	out["unread"] = t.w.Inbox(c, true)
	var open []tasks.Task
	for _, tk := range t.w.TaskList(c, false) {
		if !tk.Terminal() {
			open = append(open, tk)
		}
	}
	out["open_tasks"] = open
	if mcp.Session(ctx) == "" {
		out["note"] = "this client sends no session id, so pass thread=" + name + " to the other tools"
	}
	return asJSON(out), nil
}

func (t *T) say(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct {
		To, Text, Thread string
		Files            []string
	}](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	out, err := t.w.Say(t.caller(ctx, a.Thread), a.To, a.Text, a.Files)
	return asJSON(out), err
}

func (t *T) wait(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct {
		On      []string
		Cursor  int64
		Seconds int
		Thread  string
	}](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	if a.Seconds <= 0 || a.Seconds > maxWaitSeconds {
		a.Seconds = maxWaitSeconds
	}
	res, err := t.w.Wait(ctx, t.caller(ctx, a.Thread), a.On, a.Cursor, time.Duration(a.Seconds)*time.Second)
	if err != nil {
		return mcp.Result{}, err
	}
	out := map[string]any{"cursor": res.Cursor, "messages": res.Messages, "events": res.Events, "timed_out": res.TimedOut, "watching": res.Waiting}
	if res.TimedOut {
		out["hint"] = fmt.Sprintf("nothing yet; call wait again with cursor=%d to keep watching without missing anything", res.Cursor)
	} else {
		out["hint"] = fmt.Sprintf("pass cursor=%d to the next wait", res.Cursor)
	}
	return asJSON(out), nil
}

func (t *T) inbox(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct {
		Peek, History bool
		Thread        string
	}](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	c := t.caller(ctx, a.Thread)
	if a.History {
		return asJSON(t.w.History(c, 50)), nil
	}
	return asJSON(t.w.Inbox(c, a.Peek)), nil
}

type filesArgs struct {
	Op, Path, Dst, Query, Text, Mode, Thread string
	Minutes, N                               int
	Deep                                     bool
}

func (t *T) files(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[filesArgs](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	c := t.caller(ctx, a.Thread)
	switch a.Op {
	case "ls":
		out, err := t.w.List(a.Path, a.Deep)
		return asJSON(out), err
	case "find":
		out, err := t.w.Find(a.Query, 50)
		return asJSON(out), err
	case "log":
		if a.N == 0 {
			a.N = 30
		}
		out, err := t.w.ReadLog(strings.Trim(a.Path, "/"), a.N, a.Query)
		return asJSON(out), err
	case "note":
		return mcp.Result{Text: "noted"}, t.w.Note(c, strings.Trim(a.Path, "/"), a.Text, nil)
	case "link":
		out, err := t.w.Link(c, a.Path, a.Mode, a.Minutes)
		return asJSON(out), err
	case "get":
		return t.get(c, a.Path)
	case "copy":
		out, err := t.w.Copy(c, a.Path, a.Dst)
		return asJSON(out), err
	case "move":
		return mcp.Result{Text: "moved to " + a.Dst}, t.w.Move(c, a.Path, a.Dst)
	case "delete":
		return mcp.Result{Text: "moved to the project's trash: " + a.Path}, t.w.Delete(c, a.Path)
	}
	return mcp.Result{}, fmt.Errorf("%w: op must be ls, find, log, note, get, link, copy, move or delete", mcp.ErrInvalidParams)
}

// get returns a file: text inline when small, a resource link always, and the bytes embedded when small binary.
func (t *T) get(c workspace.Caller, p string) (mcp.Result, error) {
	link, err := t.w.Link(c, p, "get", 60)
	if err != nil {
		return mcp.Result{}, err
	}
	e, _ := t.w.Store.Stat(p, false)
	url, _ := link["url"].(string)
	res := mcp.Result{Text: fmt.Sprintf("%s (%d bytes, %s)\ndownload (valid 60 min): %s", e.Path, e.Size, e.Type, url),
		Content: []map[string]any{mcp.ResourceLink(url, e.Path[strings.LastIndex(e.Path, "/")+1:], e.Type, "", e.Size)}}
	if e.Size > inlineBlob {
		return res, nil
	}
	f, _, err := t.w.Store.Open(e.Path)
	if err != nil {
		return res, nil
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return res, nil
	}
	if len(data) <= inlineText && utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
		res.Text += "\n--- content\n" + string(data)
		return res, nil
	}
	res.Content = append(res.Content, mcp.EmbeddedBlob("combo://files/"+e.Path, e.Type, base64.StdEncoding.EncodeToString(data)))
	return res, nil
}

func (t *T) putFile(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct{ Path, Content, Encoding, Note, Thread string }](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	data, err := workspace.Decode(a.Content, a.Encoding)
	if err != nil {
		return mcp.Result{}, fmt.Errorf("%w: content is not valid base64: %v", mcp.ErrInvalidParams, err)
	}
	if len(data) > maxPutBytes {
		return mcp.Result{}, fmt.Errorf("content is over %d MB; use files link mode=put and curl instead", maxPutBytes>>20)
	}
	c := t.caller(ctx, a.Thread)
	e, err := t.w.PutBytes(c, a.Path, data)
	if err != nil {
		return mcp.Result{}, err
	}
	if a.Note != "" {
		_ = t.w.Note(c, strings.SplitN(e.Path, "/", 2)[0], a.Note, []string{e.Path})
	}
	return asJSON(e), nil
}

func (t *T) importFile(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct {
		File struct {
			DownloadURL string `json:"download_url"`
			FileID      string `json:"file_id"`
			MimeType    string `json:"mime_type"`
			FileName    string `json:"file_name"`
		}
		Dest, Path, Note, Thread string
	}](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	dest := a.Path
	if dest == "" {
		dest = a.Dest
	}
	if dest == "" {
		return mcp.Result{}, fmt.Errorf("%w: path is required", mcp.ErrInvalidParams)
	}
	dest = strings.TrimSpace(dest)
	if strings.HasSuffix(dest, "/") || !strings.Contains(dest, "/") {
		name := a.File.FileName
		if name == "" {
			name = a.File.FileID
		}
		name = strings.Map(func(r rune) rune {
			if r == '/' || r == '\\' || r < 32 {
				return '_'
			}
			return r
		}, strings.TrimLeft(name, "."))
		dest = strings.TrimSuffix(dest, "/") + "/" + name
	}
	c := t.caller(ctx, a.Thread)
	e, err := t.w.Import(ctx, c, a.File.DownloadURL, dest)
	if err != nil {
		return mcp.Result{}, err
	}
	if a.Note != "" {
		_ = t.w.Note(c, strings.SplitN(e.Path, "/", 2)[0], a.Note, []string{e.Path})
	}
	return asJSON(e), nil
}

func (t *T) delegate(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct {
		Op, To, Title, Brief, Project, ID, Note, Thread string
		Files                                           []string
		All                                             bool
	}](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	c := t.caller(ctx, a.Thread)
	var out any
	switch a.Op {
	case "give":
		out, err = t.w.Delegate(c, a.To, a.Title, a.Brief, a.Project, a.Files)
	case "list":
		out = t.w.TaskList(c, a.All)
	case "show":
		out, err = t.w.Task(c, a.ID)
	case "accept", "finish", "fail", "drop":
		to := map[string]tasks.State{"accept": tasks.Accepted, "finish": tasks.Done, "fail": tasks.Failed, "drop": tasks.Dropped}[a.Op]
		out, err = t.w.UpdateTask(c, a.ID, to, a.Note, a.Files)
	default:
		return mcp.Result{}, fmt.Errorf("%w: op must be give, list, show, accept, finish, fail or drop", mcp.ErrInvalidParams)
	}
	if err != nil {
		return mcp.Result{}, err
	}
	return asJSON(out), nil
}

func (t *T) boxes(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct {
		Op, ID, Thread string
		Tasks          []boxes.Spec
		Wait           *int
	}](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	wait := 20
	if a.Wait != nil {
		wait = min(max(*a.Wait, 0), maxWaitSeconds)
	}
	s := t.w.Sched
	switch a.Op {
	case "list":
		bs := s.Boxes(t.agent)
		if len(bs) == 0 && t.w.JoinCmd != nil {
			return mcp.Result{Text: "You have no boxes. The owner adds one by running this on any machine with podman:\n  " + t.w.JoinCmd(t.agent)}, nil
		}
		return asJSON(bs), nil
	case "run":
		job, _, err := s.Submit(t.agent, a.Tasks)
		if err != nil {
			return mcp.Result{}, err
		}
		a.ID = job
		fallthrough
	case "job":
		ts, err := s.Job(ctx, t.agent, a.ID, time.Duration(wait)*time.Second)
		if err != nil && ctx.Err() == nil {
			return mcp.Result{}, err
		}
		done := 0
		for _, x := range ts {
			if x.State == boxes.Done || x.State == boxes.Failed || x.State == boxes.Cancelled {
				done++
			}
		}
		r := asJSON(map[string]any{"job": a.ID, "finished": done == len(ts), "tasks": ts})
		if done < len(ts) {
			r.Text = fmt.Sprintf("job %s: %d of %d tasks finished. Call boxes op=job id=%s again, or wait on=[job:%s].\n", a.ID, done, len(ts), a.ID, a.ID) + r.Text
		}
		return r, nil
	case "jobs":
		return asJSON(s.Jobs(t.agent)), nil
	case "cancel":
		return asJSON(map[string]int{"cancelled": s.Cancel(t.agent, a.ID)}), nil
	}
	return mcp.Result{}, fmt.Errorf("%w: op must be list, run, job, jobs or cancel", mcp.ErrInvalidParams)
}

func (t *T) compute(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	var a map[string]any
	if err := json.Unmarshal(raw, &a); err != nil {
		return mcp.Result{}, fmt.Errorf("%w: %v", mcp.ErrInvalidParams, err)
	}
	thread, _ := a["thread"].(string)
	delete(a, "thread")
	op, _ := a["op"].(string)
	delete(a, "op")
	id, _ := a["id"].(string)
	c := t.caller(ctx, thread)
	cp := t.w.Compute
	var out any
	var err error
	switch op {
	case "run":
		out, err = cp.Run(ctx, c, a)
	case "status":
		out, err = cp.Status(c, id)
	case "list":
		out = cp.List(c)
	case "cancel":
		err = cp.Cancel(c, id)
		out = map[string]string{"cancelled": id}
	default:
		return mcp.Result{}, fmt.Errorf("%w: op must be run, status, list or cancel", mcp.ErrInvalidParams)
	}
	if err != nil {
		return mcp.Result{}, err
	}
	return asJSON(out), nil
}
