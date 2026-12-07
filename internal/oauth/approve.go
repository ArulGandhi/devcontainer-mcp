package oauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/approval"
)

// Approval mode replaces the password and authenticator code: a client's login shows a short code,
// and the owner approves it from the terminal or from a browser that is already signed in.
// A browser gets signed in the same way, by having its own code approved once.

const (
	sessionCookie = "owner_session"
	pendingCookie = "owner_pending"
	sessionTTL    = 30 * 24 * time.Hour
	sessionKind   = "session"
)

var page = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="2;url={{.Refresh}}">{{end}}
<title>{{.Title}}</title>
<style>body{font-family:system-ui,sans-serif;max-width:560px;margin:4rem auto;padding:0 1rem;line-height:1.45}
.code{font:600 2.4rem ui-monospace,monospace;letter-spacing:.12em;margin:1rem 0}
select,button{padding:.5rem 1rem;font-size:1rem}.err{color:#b00020}.muted{color:#666;font-size:.9rem}
table{border-collapse:collapse;width:100%}td{padding:.5rem .3rem;border-top:1px solid #ddd;vertical-align:top}
td form{display:inline}code{font-size:1rem}</style>
</head><body>
<h1>{{.Title}}</h1>
{{if .Error}}<p class="err">{{.Error}}</p>{{end}}
{{if .Choices}}
<form method="post" action="/authorize">
<input type="hidden" name="ticket" value="{{.Ticket}}">
<p>Which agent should this client connect as?</p>
<p><select name="resource" required>{{range .Choices}}<option value="{{.Value}}">{{.Label}}</option>{{end}}</select>
<button type="submit">Continue</button></p>
</form>
{{else if .Code}}
<p>{{.Lead}}</p>
<div class="code">{{.Code}}</div>
<p>Approve it in the terminal running combo (type the code, or <b>y</b> if it is the only one),
or with <code>combo approve {{.Code}}</code>,
or on <a href="/approve">the approvals page</a> in a browser you have signed in before.</p>
<p class="muted">Check that the code matches before approving. This page continues by itself.</p>
{{else if .Pending}}
<p>Signed in. Approve only requests you started yourself and whose code you can see on the other screen. <a href="/">Dashboard</a></p>
<table>{{range .Pending}}<tr><td><code>{{.Code}}</code></td><td>{{.Kind}}: {{.What}}{{if .Agent}}<br><span class="muted">as {{.Agent}}</span>{{end}}</td>
<td><form method="post" action="/approve"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="code" value="{{.Code}}">
<button name="action" value="approve">Approve</button> <button name="action" value="deny">Deny</button></form></td></tr>{{end}}</table>
<p class="muted"><a href="/approve">Refresh</a></p>
{{else if .CSRF}}
<p>Signed in. Nothing is waiting for approval. <a href="/approve">Refresh</a></p>
{{else}}<p>{{.Lead}}</p>{{end}}
</body></html>`))

type pageData struct {
	Title, Error, Ticket, Code, Lead, Refresh, CSRF string
	Choices                                         []choice
	Pending                                         []approval.Request
}

func (s *Server) title() string {
	if s.cfg.Title != "" {
		return s.cfg.Title
	}
	return "devcontainer-mcp"
}

func (s *Server) renderPage(w http.ResponseWriter, status int, d pageData) {
	d.Title = s.title()
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	if err := page.Execute(w, d); err != nil {
		s.cfg.Logger.Error("render page", "error", err)
	}
}

func (s *Server) choices() []choice {
	cs := make([]choice, 0, len(s.resources))
	for _, res := range s.resources {
		cs = append(cs, choice{Value: res, Label: s.label(res)})
	}
	return cs
}

// clientDescription names the client for the approver: its registered name and where its redirect goes,
// so a lookalike name with a foreign redirect host stands out.
func (s *Server) clientDescription(p authParams) string {
	name := "pre-registered client"
	if c, ok := s.cfg.Store.Client(p.clientID); ok && c.Name != "" {
		name = c.Name
	}
	host := p.redirectURI
	if u, err := url.Parse(p.redirectURI); err == nil {
		host = u.Host
	}
	return name + " (returns to " + host + ")"
}

func (s *Server) approveAuthorizeForm(w http.ResponseWriter, r *http.Request) {
	params, err := s.validateAuth(r.URL.Query())
	if err != nil {
		http.Error(w, "invalid authorization request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if params.resource == "" {
		ticket := s.sealTicket(r.URL.RawQuery, s.cfg.Now().Add(ticketTTL))
		s.renderPage(w, http.StatusOK, pageData{Ticket: ticket, Choices: s.choices()})
		return
	}
	s.startClientApproval(w, params)
}

// approvePick receives the agent choice for a client that did not send a resource.
func (s *Server) approvePick(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	q, err := s.openTicket(r.PostFormValue("ticket"))
	if err != nil {
		http.Error(w, "this page expired; start connecting again from your client", http.StatusBadRequest)
		return
	}
	params, err := s.validateAuth(q)
	if err != nil {
		http.Error(w, "invalid authorization request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if params.resource == "" {
		params.resource = r.PostFormValue("resource")
		if !slices.Contains(s.resources, params.resource) {
			s.renderPage(w, http.StatusBadRequest, pageData{Ticket: r.PostFormValue("ticket"), Choices: s.choices(), Error: "Choose an agent."})
			return
		}
	}
	s.startClientApproval(w, params)
}

func (s *Server) startClientApproval(w http.ResponseWriter, params authParams) {
	req, err := s.cfg.Approvals.Open(approval.Client, s.label(params.resource), s.clientDescription(params))
	if err != nil {
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}
	s.mu.Lock()
	s.waiting[req.ID] = params
	s.mu.Unlock()
	s.cfg.Logger.Info("client waiting for approval", "code", req.Code, "resource", params.resource, "client", req.What)
	wait := "/authorize/wait?t=" + url.QueryEscape(s.sealTicket("id="+req.ID, req.Expires))
	s.renderPage(w, http.StatusOK, pageData{Code: req.Code, Refresh: wait,
		Lead: "A client wants to connect as " + req.Agent + ". Approval code:"})
}

func (s *Server) approveWait(w http.ResponseWriter, r *http.Request) {
	q, err := s.openTicket(r.URL.Query().Get("t"))
	if err != nil {
		http.Error(w, "this request expired; start connecting again from your client", http.StatusBadRequest)
		return
	}
	id := q.Get("id")
	req := s.cfg.Approvals.Get(id)
	switch req.State {
	case approval.Pending:
		s.renderPage(w, http.StatusOK, pageData{Code: req.Code, Refresh: r.URL.RequestURI(),
			Lead: "Waiting for approval to connect as " + req.Agent + ". Approval code:"})
		return
	case approval.Approved:
	default:
		s.dropWaiting(id)
		s.renderPage(w, http.StatusForbidden, pageData{Lead: "The request was " + string(req.State) + ". Start connecting again from your client."})
		return
	}
	if _, ok := s.cfg.Approvals.Consume(id); !ok {
		http.Error(w, "this approval was already used", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	params, ok := s.waiting[id]
	delete(s.waiting, id)
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown request", http.StatusBadRequest)
		return
	}
	s.cfg.Logger.Info("client approved", "resource", params.resource)
	s.redirectWithCode(w, r, params)
}

func (s *Server) dropWaiting(id string) {
	s.mu.Lock()
	delete(s.waiting, id)
	s.mu.Unlock()
}

// redirectWithCode finishes an authorization by sending the browser back to the client with a code.
func (s *Server) redirectWithCode(w http.ResponseWriter, r *http.Request, params authParams) {
	code, err := s.issueCode(params, s.cfg.Now())
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "")
		return
	}
	u, err := url.Parse(params.redirectURI)
	if err != nil {
		http.Error(w, "bad redirect URI", http.StatusBadRequest)
		return
	}
	qv := u.Query()
	qv.Set("code", code)
	if params.state != "" {
		qv.Set("state", params.state)
	}
	u.RawQuery = qv.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// --- owner browser sessions and the approvals page

func (s *Server) secureCookies() bool { return strings.HasPrefix(s.cfg.PublicURL, "https://") }

func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		Secure: s.secureCookies(), SameSite: http.SameSiteStrictMode})
}

// OwnerSession reports whether the request comes from a signed-in owner browser, and its CSRF token.
func (s *Server) OwnerSession(r *http.Request) (string, bool) { return s.ownerSession(r) }

func (s *Server) ownerSession(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", false
	}
	if _, ok := s.cfg.Store.LookupCredential(sessionKind, c.Value, s.cfg.Now()); !ok {
		return "", false
	}
	mac := hmac.New(sha256.New, s.cfg.Auth.SigningKey)
	mac.Write([]byte("csrf|" + c.Value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), true
}

func (s *Server) approvePage(w http.ResponseWriter, r *http.Request) {
	if csrf, ok := s.ownerSession(r); ok {
		s.renderPage(w, http.StatusOK, pageData{CSRF: csrf, Pending: s.cfg.Approvals.Pending()})
		return
	}
	// Not signed in: this browser asks to be, through its own approval.
	if c, err := r.Cookie(pendingCookie); err == nil {
		if q, err := s.openTicket(c.Value); err == nil {
			id := q.Get("id")
			switch req := s.cfg.Approvals.Get(id); req.State {
			case approval.Pending:
				s.renderPage(w, http.StatusOK, pageData{Code: req.Code, Refresh: "/approve",
					Lead: "To sign this browser in, approve this code from the terminal running combo:"})
				return
			case approval.Approved:
				if _, ok := s.cfg.Approvals.Consume(id); ok {
					now := s.cfg.Now()
					secret, err := s.cfg.Store.IssueCredential(Credential{Kind: sessionKind, Subject: "browser", CreatedAt: now, ExpiresAt: now.Add(sessionTTL)})
					if err != nil {
						oauthError(w, http.StatusInternalServerError, "server_error", "")
						return
					}
					s.cfg.Logger.Info("browser signed in")
					s.setCookie(w, pendingCookie, "", -1)
					s.setCookie(w, sessionCookie, secret, int(sessionTTL.Seconds()))
					http.Redirect(w, r, "/approve", http.StatusSeeOther)
					return
				}
			}
		}
	}
	req, err := s.cfg.Approvals.Open(approval.Browser, "", "sign in a browser ("+r.UserAgent()+")")
	if err != nil {
		http.Error(w, err.Error(), http.StatusTooManyRequests)
		return
	}
	s.setCookie(w, pendingCookie, s.sealTicket("id="+req.ID, req.Expires), int(approval.DefaultTTL.Seconds()))
	s.renderPage(w, http.StatusOK, pageData{Code: req.Code, Refresh: "/approve",
		Lead: "To sign this browser in, approve this code from the terminal running combo:"})
}

func (s *Server) approveSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	csrf, ok := s.ownerSession(r)
	if !ok || !hmac.Equal([]byte(csrf), []byte(r.PostFormValue("csrf"))) {
		http.Error(w, "not signed in", http.StatusForbidden)
		return
	}
	approve := r.PostFormValue("action") == "approve"
	req, err := s.cfg.Approvals.Decide(r.PostFormValue("code"), approve, "")
	if err != nil {
		s.renderPage(w, http.StatusBadRequest, pageData{CSRF: csrf, Pending: s.cfg.Approvals.Pending(), Error: err.Error()})
		return
	}
	s.cfg.Logger.Info("request decided in browser", "code", req.Code, "kind", req.Kind, "approved", approve)
	next := r.PostFormValue("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		next = "/approve"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}
