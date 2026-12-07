package main

import (
	"crypto/hmac"
	"html/template"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/approval"
	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/bus"
	"github.com/ArulGandhi/devcontainer-mcp/internal/tasks"
	"github.com/ArulGandhi/devcontainer-mcp/internal/workspace"
)

// The dashboard is the owner's view of the whole instance, for a browser signed in through /approve.
// It refreshes itself every few seconds and needs no JavaScript.

type dashboard struct {
	session   func(*http.Request) (string, bool)
	approvals *approval.Approvals
	sched     *boxes.Scheduler
	bus       *bus.Bus
	ws        *workspace.W
	agents    []string
	publicURL string
}

type jobRow struct {
	Agent, ID string
	Counts    string
}

var dashTmpl = template.Must(template.New("d").Funcs(template.FuncMap{
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return time.Since(t).Round(time.Second).String() + " ago"
	},
	"clock": func(t time.Time) string { return t.Local().Format("15:04:05") },
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="5"><title>combo</title>
<style>body{font-family:system-ui,sans-serif;max-width:980px;margin:2rem auto;padding:0 1rem;line-height:1.4;color:#1d1d1f}
h1{margin:.2rem 0}h2{margin-top:2rem;font-size:1.1rem;border-bottom:1px solid #ddd;padding-bottom:.3rem}
table{border-collapse:collapse;width:100%}td,th{padding:.35rem .4rem;border-bottom:1px solid #eee;text-align:left;vertical-align:top;font-size:.95rem}
th{font-weight:600;color:#555}code{font-size:.9rem;background:#f4f4f6;padding:.05rem .3rem;border-radius:4px}
.on{color:#0a7d32}.off{color:#a33}.muted{color:#777}.warn{background:#fff6dd;padding:.6rem .8rem;border-radius:6px}
form{display:inline}button{padding:.25rem .8rem}input[type=text]{width:60%;padding:.35rem}select{padding:.3rem}
.msg{white-space:pre-wrap}</style></head><body>
<h1>combo</h1><div class="muted">{{.PublicURL}} · refreshes every 5s · <a href="/approve">approvals</a></div>

{{if .Pending}}<h2>Waiting for approval</h2><div class="warn"><table>
{{range .Pending}}<tr><td><code>{{.Code}}</code></td><td>{{.Kind}}: {{.What}}{{if .Agent}} <span class="muted">as {{.Agent}}</span>{{end}}</td>
<td><form method="post" action="/approve"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="code" value="{{.Code}}"><input type="hidden" name="next" value="/">
<button name="action" value="approve">Approve</button> <button name="action" value="deny">Deny</button></form></td></tr>{{end}}
</table><p class="muted">Approve only what you started yourself, after checking the code on the other screen.</p></div>{{end}}

<h2>Agents</h2><table><tr><th>agent</th><th>MCP URL</th><th>unread</th><th>boxes</th><th>add a box</th></tr>
{{range .Agents}}<tr><td><b>{{.Name}}</b></td><td><code>{{$.PublicURL}}/mcp/{{.Name}}</code></td><td>{{.Unread}}</td><td>{{.Online}}/{{.Boxes}} online</td>
<td><code>curl -fsSL {{$.PublicURL}}/join/{{.Name}} | sh</code></td></tr>{{end}}</table>

<h2>Boxes</h2>{{if .Boxes}}<table><tr><th>box</th><th>agent</th><th>state</th><th>host</th><th>slots</th><th>running</th><th>cpus / mem</th><th>seen</th></tr>
{{range .Boxes}}<tr><td>{{.Name}}</td><td>{{.Agent}}</td><td>{{if .Online}}<span class="on">online</span>{{else}}<span class="off">offline</span>{{end}}</td>
<td>{{.Host}}</td><td>{{.Slots}}</td><td>{{len .Running}}</td><td>{{if .CPUs}}{{.CPUs}} / {{.MemoryMB}} MB{{end}}</td><td class="muted">{{ago .LastSeen}}</td></tr>{{end}}</table>
{{else}}<p class="muted">No boxes yet. Run the "add a box" command above on any machine with podman.</p>{{end}}

<h2>Jobs</h2>{{if .Jobs}}<table><tr><th>agent</th><th>job</th><th>tasks</th></tr>
{{range .Jobs}}<tr><td>{{.Agent}}</td><td><code>{{.ID}}</code></td><td>{{.Counts}}</td></tr>{{end}}</table>{{else}}<p class="muted">No jobs in the last hour.</p>{{end}}

<h2>Activity</h2><table>{{range .Activity}}<tr><td class="muted">{{index . "at"}}</td><td>{{index . "who"}}</td><td>{{index . "project"}}</td><td>{{index . "action"}}</td><td class="msg">{{index . "note"}} {{range index . "paths"}}<code>{{.}}</code> {{end}}</td></tr>{{else}}<tr><td class="muted">Nothing stored yet.</td></tr>{{end}}</table>
<h2>Tasks</h2><table>{{range .Tasks}}<tr><td>{{.ID}}</td><td>{{.From}} → {{.To}}</td><td>{{.State}}</td><td class="msg">{{.Title}}{{if .Note}}: {{.Note}}{{end}}</td></tr>{{else}}<tr><td class="muted">No delegated tasks.</td></tr>{{end}}</table>
<h2>Messages</h2>
<form method="post" action="/dashboard/say"><input type="hidden" name="csrf" value="{{.CSRF}}">
<select name="to"><option value="all">all agents</option>{{range .Agents}}<option>{{.Name}}</option>{{end}}</select>
<input type="text" name="text" placeholder="message to agents (they read it with wait() or inbox())" required> <button>Send</button></form>
<table>{{range .Messages}}<tr><td class="muted">{{clock .At}}</td><td>{{.From}} → {{.To}}</td><td class="msg">{{.Text}}</td></tr>{{else}}<tr><td class="muted">No messages yet.</td></tr>{{end}}</table>
</body></html>`))

type agentRow struct {
	Name                  string
	Unread, Boxes, Online int
}

func (d *dashboard) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", d.page)
	mux.HandleFunc("POST /dashboard/say", d.say)
}

func (d *dashboard) page(w http.ResponseWriter, r *http.Request) {
	csrf, ok := d.session(r)
	if !ok {
		http.Redirect(w, r, "/approve", http.StatusSeeOther)
		return
	}
	unread := d.bus.Pending()
	all := d.sched.Boxes("")
	var agents []agentRow
	for _, a := range d.agents {
		row := agentRow{Name: a, Unread: unread[a]}
		for _, b := range all {
			if b.Agent == a {
				row.Boxes++
				if b.Online {
					row.Online++
				}
			}
		}
		agents = append(agents, row)
	}
	var jobs []jobRow
	for _, a := range d.agents {
		for id, counts := range d.sched.Jobs(a) {
			var parts []string
			for st, n := range counts {
				parts = append(parts, string(st)+" "+strconv.Itoa(n))
			}
			sort.Strings(parts)
			jobs = append(jobs, jobRow{Agent: a, ID: id, Counts: strings.Join(parts, ", ")})
		}
	}
	activity, _ := d.ws.Store.ReadLog("", 30, "")
	slices.Reverse(activity)
	seen := map[string]bool{}
	var tasklist []tasks.Task
	for _, a := range d.agents {
		for _, t := range d.ws.Tasks.List(a, false) {
			if !seen[t.ID] {
				seen[t.ID] = true
				tasklist = append(tasklist, t)
			}
		}
	}
	msgs := d.bus.History("", 100)
	slices.Reverse(msgs)
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	_ = dashTmpl.Execute(w, map[string]any{"PublicURL": d.publicURL, "CSRF": csrf, "Pending": d.approvals.Pending(),
		"Agents": agents, "Boxes": all, "Jobs": jobs, "Messages": msgs, "Activity": activity, "Tasks": tasklist})
}

func (d *dashboard) say(w http.ResponseWriter, r *http.Request) {
	csrf, ok := d.session(r)
	if !ok || r.ParseForm() != nil || !hmac.Equal([]byte(csrf), []byte(r.PostFormValue("csrf"))) {
		http.Error(w, "not signed in", http.StatusForbidden)
		return
	}
	if _, err := d.bus.Send("owner", r.PostFormValue("to"), strings.TrimSpace(r.PostFormValue("text")), nil, ""); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
