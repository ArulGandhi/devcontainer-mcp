package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/approval"
	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/bus"
	"github.com/ArulGandhi/devcontainer-mcp/internal/oauth"
)

// The admin socket lets other terminals on the instance (combo approve, combo status, ...) talk to a running
// combo up. It is a unix socket in the 0700 state directory: only the owner's user can reach it.

type adminDeps struct {
	approvals *approval.Approvals
	sched     *boxes.Scheduler
	store     *oauth.Store
	bus       *bus.Bus
	agents    []string
	publicURL string
}

type statusReply struct {
	PublicURL string                                        `json:"public_url"`
	Agents    []string                                      `json:"agents"`
	Pending   []approval.Request                            `json:"pending"`
	Boxes     []boxes.Box                                   `json:"boxes"`
	Jobs      map[string]map[string]map[boxes.TaskState]int `json:"jobs"`
	Unread    map[string]int                                `json:"unread"`
}

func serveAdmin(ctx context.Context, d adminDeps) error {
	path := adminSocket()
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("admin socket: %w", err)
	}
	// The run directory is open so agents reach their own sockets; this one is for the owner's group only.
	if err := os.Chmod(path, 0o660); err != nil {
		ln.Close()
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		jobs := map[string]map[string]map[boxes.TaskState]int{}
		for _, a := range d.agents {
			if j := d.sched.Jobs(a); len(j) > 0 {
				jobs[a] = j
			}
		}
		writeJSONResp(w, 200, statusReply{PublicURL: d.publicURL, Agents: d.agents, Pending: d.approvals.Pending(),
			Boxes: d.sched.Boxes(""), Jobs: jobs, Unread: d.bus.Pending()})
	})
	mux.HandleFunc("POST /decide", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code    string
			Approve bool
			Agent   string
		}
		json.NewDecoder(r.Body).Decode(&req)
		res, err := d.approvals.Decide(req.Code, req.Approve, req.Agent)
		if err != nil {
			writeJSONResp(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResp(w, 200, res)
	})
	mux.HandleFunc("POST /boxes/remove", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Agent, Name string }
		json.NewDecoder(r.Body).Decode(&req)
		n, err := d.store.RevokeCredentials(boxes.CredentialKind, req.Agent+"/"+req.Name)
		if err != nil {
			writeJSONResp(w, 500, map[string]string{"error": err.Error()})
			return
		}
		d.sched.Forget(req.Agent, req.Name)
		writeJSONResp(w, 200, map[string]int{"removed": n})
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ What string }
		json.NewDecoder(r.Body).Decode(&req)
		total := 0
		revoke := func(n int, err error) error { total += n; return err }
		var err error
		switch {
		case req.What == "browsers":
			err = revoke(d.store.RevokeCredentials("session", "browser"))
		case req.What == "all":
			err = revoke(d.store.RevokeCredentials("session", "browser"))
			for _, a := range d.agents {
				if err == nil {
					err = revoke(d.store.RevokeResource(d.publicURL + "/mcp/" + a))
				}
			}
		case slices.Contains(d.agents, req.What):
			err = revoke(d.store.RevokeResource(d.publicURL + "/mcp/" + req.What))
		default:
			writeJSONResp(w, 400, map[string]string{"error": "revoke an agent name, browsers, or all"})
			return
		}
		if err != nil {
			writeJSONResp(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResp(w, 200, map[string]int{"revoked": total})
	})
	mux.HandleFunc("POST /say", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ To, Text string }
		json.NewDecoder(r.Body).Decode(&req)
		to, err := d.bus.Send("owner", req.To, req.Text, nil, "")
		if err != nil {
			writeJSONResp(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResp(w, 200, map[string]any{"delivered_to": to})
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); srv.Close(); os.Remove(path) }()
	go srv.Serve(ln)
	// Messages to the owner are printed here as they arrive.
	go func() {
		for ctx.Err() == nil {
			msgs, err := d.bus.Wait(ctx, "owner", time.Minute)
			if err != nil {
				return
			}
			for _, m := range msgs {
				say("\n  [%s -> owner] %s", m.From, m.Text)
			}
		}
	}()
	return nil
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func adminCall(method, path string, in, out any) error {
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", adminSocket())
		}}}
	var body io.Reader
	if in != nil {
		raw, _ := json.Marshal(in)
		body = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, "http://admin"+path, body)
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("combo is not running here (start it with `combo up`)")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		var e struct{ Error string }
		json.Unmarshal(raw, &e)
		return errors.New(e.Error)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func approveCmd(args []string, approve bool) error {
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	agent := fs.String("agent", "", "for a box: give it to this agent instead of the one it asked for")
	if err := fs.Parse(args); err != nil {
		return err
	}
	code := strings.Join(fs.Args(), "")
	if code == "" {
		var st statusReply
		if err := adminCall("GET", "/status", nil, &st); err != nil {
			return err
		}
		switch len(st.Pending) {
		case 0:
			fmt.Println("nothing is waiting for approval")
			return nil
		case 1:
			if !approve {
				return errors.New("give the code to deny")
			}
			code = st.Pending[0].Code
		default:
			fmt.Println("waiting (run combo approve CODE):")
			for _, r := range st.Pending {
				fmt.Println("  " + r.String())
			}
			return nil
		}
	}
	var r approval.Request
	if err := adminCall("POST", "/decide", map[string]any{"code": code, "approve": approve, "agent": *agent}, &r); err != nil {
		return err
	}
	if approve {
		fmt.Println("approved", r.String())
	} else {
		fmt.Println("denied", r.String())
	}
	return nil
}

func statusCmd(args []string) error {
	var st statusReply
	if err := adminCall("GET", "/status", nil, &st); err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "-json" {
		raw, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(raw))
		return nil
	}
	fmt.Printf("combo at %s\n\nagents:\n", st.PublicURL)
	for _, a := range st.Agents {
		fmt.Printf("  %-10s %s/mcp/%s   unread %d\n", a, st.PublicURL, a, st.Unread[a])
	}
	fmt.Println("\nboxes:")
	if len(st.Boxes) == 0 {
		fmt.Printf("  none. Add one: curl -fsSL %s/join/%s | sh\n", st.PublicURL, st.Agents[0])
	}
	for _, b := range st.Boxes {
		state := "offline"
		if b.Online {
			state = "online"
		}
		fmt.Printf("  %-24s %-7s host=%s slots=%d running=%d\n", b.Agent+"/"+b.Name, state, b.Host, b.Slots, len(b.Running))
	}
	if len(st.Jobs) > 0 {
		fmt.Println("\njobs:")
		for a, jobs := range st.Jobs {
			for id, counts := range jobs {
				fmt.Printf("  %-10s %s %v\n", a, id, counts)
			}
		}
	}
	if len(st.Pending) > 0 {
		fmt.Println("\nwaiting for approval (combo approve CODE):")
		for _, r := range st.Pending {
			fmt.Println("  " + r.String())
		}
	}
	return nil
}

func boxesCmd(args []string) error {
	if len(args) == 2 && args[0] == "rm" {
		agent, name, ok := strings.Cut(args[1], "/")
		if !ok {
			return errors.New("usage: combo boxes rm AGENT/BOX")
		}
		var out map[string]int
		if err := adminCall("POST", "/boxes/remove", map[string]string{"agent": agent, "name": name}, &out); err != nil {
			return err
		}
		fmt.Printf("removed %d credential(s) for %s\n", out["removed"], args[1])
		return nil
	}
	if len(args) == 0 || args[0] == "ls" {
		return statusCmd(nil)
	}
	return errors.New("usage: combo boxes [ls | rm AGENT/BOX]")
}

func sayCmd(args []string) error {
	if len(args) < 2 {
		return errors.New(`usage: combo say AGENT|all "message"`)
	}
	var out map[string]any
	if err := adminCall("POST", "/say", map[string]string{"to": args[0], "text": strings.Join(args[1:], " ")}, &out); err != nil {
		return err
	}
	fmt.Println("delivered to", out["delivered_to"])
	return nil
}

func revokeCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: combo revoke AGENT|browsers|all")
	}
	var out map[string]int
	if err := adminCall("POST", "/revoke", map[string]string{"what": args[0]}, &out); err != nil {
		return err
	}
	fmt.Printf("revoked %d token(s)/session(s); affected clients must log in and be approved again\n", out["revoked"])
	return nil
}
