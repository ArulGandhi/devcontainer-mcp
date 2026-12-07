// Package agentapi serves one agent's side channel to the combo server: a small HTTP API on a unix
// socket that is mounted only into that agent's machine. Whoever can reach the socket is that agent,
// so no token travels inside the machine.
package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/bus"
	"github.com/ArulGandhi/devcontainer-mcp/internal/githost"
)

const (
	SocketName = "api.sock"
	MaxWait    = 10 * time.Minute
	maxBody    = bus.MaxText + 4<<10
)

// Info is what an agent learns about itself and its peers.
type Info struct {
	Me      string   `json:"me"`
	Agents  []string `json:"agents"`
	GitURL  string   `json:"git_url,omitempty"` // clone URL prefix: GitURL/OWNER/REPO.git
	JoinCmd string   `json:"join_cmd,omitempty"` // how the owner adds a box for this agent
}

type Config struct {
	Agent  string
	Bus    *bus.Bus
	Sched  *boxes.Scheduler // nil disables the box endpoints
	Git    *githost.Host    // nil disables the repo endpoints
	// Group, when set, owns the socket directory (mode 0750), so only that group's user gets in.
	Group string
	Info   Info
	Logger *slog.Logger
}

// Handler is the API. It is exported for tests; Listen serves it on the socket.
func Handler(cfg Config) http.Handler {
	me := cfg.Agent
	mux := http.NewServeMux()
	mux.HandleFunc("GET /whoami", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, cfg.Info)
	})
	mux.HandleFunc("POST /say", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ To, Text string }
		if !readJSON(w, r, &req) {
			return
		}
		if req.To == "" {
			req.To = "all"
		}
		to, err := cfg.Bus.Send(me, req.To, req.Text)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cfg.Logger.Info("say", "from", me, "to", to, "bytes", len(req.Text))
		writeJSON(w, http.StatusOK, map[string]any{"delivered_to": to})
	})
	mux.HandleFunc("GET /inbox", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, nonNil(cfg.Bus.Take(me)))
	})
	mux.HandleFunc("POST /wait", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Seconds float64 }
		if !readJSON(w, r, &req) {
			return
		}
		d := time.Duration(req.Seconds * float64(time.Second))
		if d <= 0 || d > MaxWait {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("seconds must be in (0, %d]", int(MaxWait.Seconds()))})
			return
		}
		msgs, err := cfg.Bus.Wait(r.Context(), me, d)
		if err != nil {
			return // client went away
		}
		writeJSON(w, http.StatusOK, nonNil(msgs))
	})
	mux.HandleFunc("GET /history", func(w http.ResponseWriter, r *http.Request) {
		n := 50
		fmt.Sscan(r.URL.Query().Get("n"), &n)
		writeJSON(w, http.StatusOK, nonNil(cfg.Bus.History(me, min(max(n, 1), 500))))
	})
	mux.HandleFunc("GET /pending", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, cfg.Bus.Pending())
	})
	if cfg.Sched != nil {
		registerBoxes(mux, me, cfg.Sched)
	}
	if cfg.Git != nil {
		registerGit(mux, me, cfg.Git)
	}
	return mux
}

// Listen serves the agent's API on dir/api.sock until ctx ends. The socket is world-writable inside a
// 0700 directory: the directory, mounted into one machine only, is the access control.
func Listen(ctx context.Context, dir string, cfg Config) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if cfg.Group != "" {
		g, err := user.LookupGroup(cfg.Group)
		if err != nil {
			return err
		}
		gid, _ := strconv.Atoi(g.Gid)
		if err := os.Chown(dir, -1, gid); err != nil {
			return fmt.Errorf("give %s to group %s: %w", dir, cfg.Group, err)
		}
		if err := os.Chmod(dir, 0o750); err != nil {
			return err
		}
	}
	path := filepath.Join(dir, SocketName)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("agent socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		ln.Close()
		return err
	}
	srv := &http.Server{Handler: Handler(cfg), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cfg.Logger.Error("agent socket", "agent", cfg.Agent, "error", err)
		}
	}()
	return nil
}

func nonNil(m []bus.Msg) []bus.Msg {
	if m == nil {
		return []bus.Msg{}
	}
	return m
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be JSON: " + err.Error()})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// registerBoxes exposes the agent's own boxes and jobs. Every call is scoped to this agent.
func registerBoxes(mux *http.ServeMux, me string, sched *boxes.Scheduler) {
	mux.HandleFunc("GET /boxes", func(w http.ResponseWriter, r *http.Request) {
		out := sched.Boxes(me)
		if out == nil {
			out = []boxes.Box{}
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /jobs", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tasks []boxes.Spec `json:"tasks"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be JSON: " + err.Error()})
			return
		}
		job, ids, err := sched.Submit(me, req.Tasks)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"job": job, "tasks": ids})
	})
	mux.HandleFunc("GET /jobs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, sched.Jobs(me))
	})
	mux.HandleFunc("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		var wait float64
		fmt.Sscan(r.URL.Query().Get("wait"), &wait)
		wait = min(max(wait, 0), MaxWait.Seconds())
		tasks, err := sched.Job(r.Context(), me, r.PathValue("id"), time.Duration(wait*float64(time.Second)))
		if err != nil {
			if r.Context().Err() == nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			}
			return
		}
		writeJSON(w, http.StatusOK, tasks)
	})
	mux.HandleFunc("POST /jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]int{"cancelled": sched.Cancel(me, r.PathValue("id"))})
	})
}

// registerGit gives the agent git credentials (for its credential helper) and manages its repos.
func registerGit(mux *http.ServeMux, me string, g *githost.Host) {
	mux.HandleFunc("GET /git-credential", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "username=%s\npassword=%s\n", me, g.Token(me))
	})
	mux.HandleFunc("GET /repos", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, g.List(me))
	})
	mux.HandleFunc("POST /repos", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name string }
		if !readJSON(w, r, &req) {
			return
		}
		repo, err := g.Create(me, req.Name)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, repo)
	})
	mux.HandleFunc("POST /repos/{name}/share", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Agent string }
		if !readJSON(w, r, &req) {
			return
		}
		if err := g.Share(me, r.PathValue("name"), req.Agent); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"shared_with": req.Agent})
	})
}
