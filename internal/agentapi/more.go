package agentapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ArulGandhi/devcontainer-mcp/internal/store"
	"github.com/ArulGandhi/devcontainer-mcp/internal/tasks"
)

func registerFiles(mux *http.ServeMux, cfg Config) {
	ws := cfg.W
	mux.HandleFunc("GET /files", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		out, err := ws.List(q.Get("prefix"), q.Get("deep") != "")
		reply(w, nonNilEntries(out), err)
	})
	mux.HandleFunc("GET /find", func(w http.ResponseWriter, r *http.Request) {
		n := 50
		fmt.Sscan(r.URL.Query().Get("limit"), &n)
		out, err := ws.Find(r.URL.Query().Get("q"), n)
		reply(w, nonNilEntries(out), err)
	})
	mux.HandleFunc("GET /log", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		n := 50
		fmt.Sscan(q.Get("n"), &n)
		out, err := ws.ReadLog(q.Get("project"), n, q.Get("q"))
		reply(w, out, err)
	})
	mux.HandleFunc("POST /note", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Project, Note string
			Paths         []string
		}
		if readJSON(w, r, &req) {
			reply(w, map[string]bool{"ok": true}, ws.Note(caller(cfg, r), req.Project, req.Note, req.Paths))
		}
	})
	mux.HandleFunc("POST /files/{op}", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Src, Dst, Path string }
		if !readJSON(w, r, &req) {
			return
		}
		c := caller(cfg, r)
		switch r.PathValue("op") {
		case "copy":
			out, err := ws.Copy(c, req.Src, req.Dst)
			reply(w, nonNilEntries(out), err)
		case "move":
			reply(w, map[string]string{"moved_to": req.Dst}, ws.Move(c, req.Src, req.Dst))
		case "delete":
			reply(w, map[string]string{"deleted": req.Path}, ws.Delete(c, req.Path))
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("POST /link", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path, Mode string
			Minutes    int
		}
		if readJSON(w, r, &req) {
			out, err := ws.Link(caller(cfg, r), req.Path, req.Mode, req.Minutes)
			reply(w, out, err)
		}
	})
	// Raw bytes, for the repl's files.pull/push: the agent's own user writes them into its home.
	mux.HandleFunc("GET /raw/{path...}", func(w http.ResponseWriter, r *http.Request) {
		f, e, err := ws.Store.Open(r.PathValue("path"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", e.Type)
		w.Header().Set("Content-Length", fmt.Sprint(e.Size))
		_, _ = io.Copy(w, f)
	})
	mux.HandleFunc("PUT /raw/{path...}", func(w http.ResponseWriter, r *http.Request) {
		c := caller(cfg, r)
		e, err := ws.Store.Put(r.PathValue("path"), r.Body, r.ContentLength, r.Header.Get("X-Content-SHA256"))
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, store.ErrExists) {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		_, project, _ := store.Clean(e.Path)
		_ = ws.Store.Log(project, store.LogEntry{Who: c.Addr(), Action: "put", Paths: []string{e.Path}, Bytes: e.Size, SHA256: e.SHA256,
			Note: strings.TrimSpace(r.Header.Get("X-Combo-Note"))})
		writeJSON(w, http.StatusOK, e)
	})
}

func nonNilEntries(e []store.Entry) []store.Entry {
	if e == nil {
		return []store.Entry{}
	}
	return e
}

func registerTasks(mux *http.ServeMux, cfg Config) {
	ws := cfg.W
	mux.HandleFunc("POST /tasks", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			To, Title, Brief, Project string
			Files                     []string
		}
		if readJSON(w, r, &req) {
			t, err := ws.Delegate(caller(cfg, r), req.To, req.Title, req.Brief, req.Project, req.Files)
			reply(w, t, err)
		}
	})
	mux.HandleFunc("GET /tasks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ws.TaskList(caller(cfg, r), r.URL.Query().Get("all") != ""))
	})
	mux.HandleFunc("GET /tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		t, err := ws.Task(caller(cfg, r), r.PathValue("id"))
		reply(w, t, err)
	})
	mux.HandleFunc("POST /tasks/{id}/{op}", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Note  string
			Files []string
		}
		if !readJSON(w, r, &req) {
			return
		}
		to := map[string]tasks.State{"accept": tasks.Accepted, "finish": tasks.Done, "fail": tasks.Failed, "drop": tasks.Dropped}[r.PathValue("op")]
		if to == "" {
			http.NotFound(w, r)
			return
		}
		t, err := ws.UpdateTask(caller(cfg, r), r.PathValue("id"), to, req.Note, req.Files)
		reply(w, t, err)
	})
}

func registerCompute(mux *http.ServeMux, cfg Config) {
	ws := cfg.W
	mux.HandleFunc("POST /compute", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if readJSON(w, r, &req) {
			out, err := ws.Compute.Run(r.Context(), caller(cfg, r), req)
			reply(w, out, err)
		}
	})
	mux.HandleFunc("GET /compute", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, ws.Compute.List(caller(cfg, r)))
	})
	mux.HandleFunc("GET /compute/{id}", func(w http.ResponseWriter, r *http.Request) {
		out, err := ws.Compute.Status(caller(cfg, r), r.PathValue("id"))
		reply(w, out, err)
	})
	mux.HandleFunc("POST /compute/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]bool{"cancelled": true}, ws.Compute.Cancel(caller(cfg, r), r.PathValue("id")))
	})
}
