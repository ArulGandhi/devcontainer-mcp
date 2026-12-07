package boxes

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/approval"
	"github.com/ArulGandhi/devcontainer-mcp/internal/oauth"
)

const (
	CredentialKind  = "box"
	maxBoxesPerJoin = 16
	pollWait        = 25 * time.Second
	maxResultBody   = 2*MaxOutput + 64<<10
)

var boxName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// JoinRequest is what `combo box join` sends: who it wants to work for, and the boxes this machine offers.
type JoinRequest struct {
	Agent    string   `json:"agent"`
	Boxes    []string `json:"boxes"`
	Host     string   `json:"host"`
	Slots    int      `json:"slots"`
	CPUs     int      `json:"cpus"`
	MemoryMB int      `json:"memory_mb"`
	Arch     string   `json:"arch,omitempty"`
	OS       string   `json:"os,omitempty"`
	// Ticket, from IssueTicket, pre-approves the join: for boxes the instance starts itself.
	Ticket string `json:"ticket,omitempty"`
}

// TicketKind is the credential kind of single-use join tickets.
const TicketKind = "box-ticket"

// IssueTicket makes a single-use ticket that lets one join for agent skip the approval, valid for ttl.
func (a *API) IssueTicket(agent string, ttl time.Duration) (string, error) {
	now := time.Now()
	return a.Store.IssueCredential(oauth.Credential{Kind: TicketKind, Subject: newID("k"), Agent: agent, CreatedAt: now, ExpiresAt: now.Add(ttl)})
}

// Joined is the device flow's final answer: one secret per box.
type Joined struct {
	Agent string      `json:"agent"`
	Boxes []BoxSecret `json:"boxes"`
}

type BoxSecret struct {
	Name  string `json:"name"`
	Token string `json:"token"`
}

// PollRequest is a box checking in. It repeats its description so a restarted instance knows it again.
type PollRequest struct {
	Running  []string `json:"running"`
	Host     string   `json:"host"`
	Slots    int      `json:"slots"`
	CPUs     int      `json:"cpus"`
	MemoryMB int      `json:"memory_mb"`
	Arch     string   `json:"arch,omitempty"`
	OS       string   `json:"os,omitempty"`
}

type PollResponse struct {
	Tasks []Assignment `json:"tasks"`
	Kill  []string     `json:"kill"`
}

type API struct {
	PublicURL string
	Agents    []string
	Approvals *approval.Approvals
	Store     *oauth.Store
	Sched     *Scheduler
	Logger    *slog.Logger

	mu      sync.Mutex
	joining map[string]JoinRequest // approval ID (the device code) -> request
}

func (a *API) Register(mux *http.ServeMux) {
	a.joining = map[string]JoinRequest{}
	mux.HandleFunc("POST /device/code", a.deviceCode)
	mux.HandleFunc("POST /device/token", a.deviceToken)
	mux.HandleFunc("POST /box/poll", a.poll)
	mux.HandleFunc("POST /box/result", a.result)
}

func (a *API) deviceCode(w http.ResponseWriter, r *http.Request) {
	var req JoinRequest
	if !readJSON(w, r, 16<<10, &req) {
		return
	}
	switch {
	case !slices.Contains(a.Agents, req.Agent):
		fail(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("agent must be one of %v", a.Agents))
		return
	case len(req.Boxes) == 0 || len(req.Boxes) > maxBoxesPerJoin:
		fail(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("give 1 to %d box names", maxBoxesPerJoin))
		return
	case req.Slots < 1 || req.Slots > 64:
		fail(w, http.StatusBadRequest, "invalid_request", "slots must be 1 to 64")
		return
	}
	for _, n := range req.Boxes {
		if !boxName.MatchString(n) {
			fail(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("box name %q: use a-z, 0-9 and -, up to 32", n))
			return
		}
	}
	host := req.Host
	if len(host) > 64 {
		host = host[:64]
	}
	what := fmt.Sprintf("%d box(es) on %s: %s, %d slot(s) each", len(req.Boxes), host, strings.Join(req.Boxes, ", "), req.Slots)
	ap, err := a.Approvals.Open(approval.Box, req.Agent, what)
	if err != nil {
		fail(w, http.StatusTooManyRequests, "slow_down", err.Error())
		return
	}
	a.mu.Lock()
	a.joining[ap.ID] = req
	a.mu.Unlock()
	if req.Ticket != "" {
		c, ok := a.Store.LookupCredential(TicketKind, req.Ticket, time.Now())
		if !ok || c.Agent != req.Agent {
			fail(w, http.StatusBadRequest, "invalid_grant", "the join ticket is invalid, used or expired")
			return
		}
		_, _ = a.Store.RevokeCredentials(TicketKind, c.Subject)
		if _, err := a.Approvals.Decide(ap.Code, true, ""); err != nil {
			fail(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		a.Logger.Info("box join pre-approved by ticket", "agent", req.Agent, "boxes", req.Boxes)
	}
	a.Logger.Info("box join waiting for approval", "code", ap.Code, "agent", req.Agent, "boxes", req.Boxes, "host", host)
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":      ap.ID,
		"user_code":        ap.Code,
		"verification_uri": a.PublicURL + "/approve",
		"interval":         2,
		"expires_in":       int(time.Until(ap.Expires).Seconds()),
	})
}

func (a *API) deviceToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceCode string `json:"device_code"`
	}
	if !readJSON(w, r, 4<<10, &req) {
		return
	}
	ap := a.Approvals.Get(req.DeviceCode)
	switch ap.State {
	case approval.Pending:
		fail(w, http.StatusBadRequest, "authorization_pending", "waiting for the owner to approve "+ap.Code)
		return
	case approval.Denied:
		a.drop(req.DeviceCode)
		fail(w, http.StatusBadRequest, "access_denied", "the owner denied this box")
		return
	case approval.Expired:
		a.drop(req.DeviceCode)
		fail(w, http.StatusBadRequest, "expired_token", "the code expired; run join again")
		return
	}
	if ap.Kind != approval.Box {
		fail(w, http.StatusBadRequest, "invalid_grant", "not a box request")
		return
	}
	if _, ok := a.Approvals.Consume(req.DeviceCode); !ok {
		fail(w, http.StatusBadRequest, "invalid_grant", "already used")
		return
	}
	a.mu.Lock()
	join, ok := a.joining[req.DeviceCode]
	delete(a.joining, req.DeviceCode)
	a.mu.Unlock()
	if !ok {
		fail(w, http.StatusBadRequest, "invalid_grant", "unknown request")
		return
	}
	agent := ap.Agent // the approver may have reassigned it
	out := Joined{Agent: agent}
	for _, name := range join.Boxes {
		subject := agent + "/" + name
		if _, err := a.Store.RevokeCredentials(CredentialKind, subject); err != nil {
			fail(w, http.StatusInternalServerError, "server_error", "")
			return
		}
		a.Sched.Forget(agent, name)
		secret, err := a.Store.IssueCredential(oauth.Credential{Kind: CredentialKind, Subject: subject, Agent: agent, CreatedAt: time.Now()})
		if err != nil {
			fail(w, http.StatusInternalServerError, "server_error", "")
			return
		}
		a.Sched.Register(Box{Name: name, Agent: agent, Host: join.Host, Slots: join.Slots, CPUs: join.CPUs, MemoryMB: join.MemoryMB, Arch: join.Arch, OS: join.OS})
		out.Boxes = append(out.Boxes, BoxSecret{Name: name, Token: secret})
	}
	a.Logger.Info("boxes joined", "agent", agent, "boxes", join.Boxes, "host", join.Host)
	writeJSON(w, http.StatusOK, out)
}

func (a *API) drop(id string) {
	a.mu.Lock()
	delete(a.joining, id)
	a.mu.Unlock()
}

// Authenticate returns the agent and box name of the box token in the request.
func (a *API) Authenticate(r *http.Request) (agent, name string, ok bool) {
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", "", false
	}
	c, ok := a.Store.LookupCredential(CredentialKind, token, time.Now())
	if !ok {
		return "", "", false
	}
	agent, name, _ = strings.Cut(c.Subject, "/")
	return agent, name, agent == c.Agent
}

func (a *API) poll(w http.ResponseWriter, r *http.Request) {
	agent, name, ok := a.Authenticate(r)
	if !ok {
		fail(w, http.StatusUnauthorized, "invalid_token", "box is not joined (or was removed); run join again")
		return
	}
	var req PollRequest
	if !readJSON(w, r, 64<<10, &req) {
		return
	}
	a.Sched.Register(Box{Name: name, Agent: agent, Host: req.Host, Slots: req.Slots, CPUs: req.CPUs, MemoryMB: req.MemoryMB, Arch: req.Arch, OS: req.OS})
	tasks, kill, err := a.Sched.Poll(r.Context(), agent, name, req.Running, pollWait)
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, http.StatusConflict, "unknown_box", err.Error())
		}
		return
	}
	if tasks == nil {
		tasks = []Assignment{}
	}
	if kill == nil {
		kill = []string{}
	}
	writeJSON(w, http.StatusOK, PollResponse{Tasks: tasks, Kill: kill})
}

func (a *API) result(w http.ResponseWriter, r *http.Request) {
	agent, name, ok := a.Authenticate(r)
	if !ok {
		fail(w, http.StatusUnauthorized, "invalid_token", "box is not joined")
		return
	}
	var res Result
	if !readJSON(w, r, maxResultBody, &res) {
		return
	}
	if err := a.Sched.Complete(agent, name, res); err != nil {
		fail(w, http.StatusNotFound, "unknown_task", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request", "body must be JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}
