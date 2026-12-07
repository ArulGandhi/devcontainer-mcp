package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/agentapi"
	"github.com/ArulGandhi/devcontainer-mcp/internal/approval"
	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/bus"
	"github.com/ArulGandhi/devcontainer-mcp/internal/devcontainer"
	"github.com/ArulGandhi/devcontainer-mcp/internal/httpguard"
	"github.com/ArulGandhi/devcontainer-mcp/internal/hub"
	"github.com/ArulGandhi/devcontainer-mcp/internal/image"
	"github.com/ArulGandhi/devcontainer-mcp/internal/machine"
	"github.com/ArulGandhi/devcontainer-mcp/internal/mcp"
	"github.com/ArulGandhi/devcontainer-mcp/internal/oauth"
	"github.com/ArulGandhi/devcontainer-mcp/internal/podman"
	"github.com/ArulGandhi/devcontainer-mcp/internal/tunnel"
)

type upConfig struct {
	listen, publicURL, tunnel, tunnelDomain, podman string
	agents                                          []string
	hubPort                                         int
	memory, cpus                                    string
	execTimeout                                     time.Duration
	interactive                                     bool
}

var agentName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)

func parseUp(args []string) (upConfig, error) {
	var c upConfig
	var agents string
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.StringVar(&c.listen, "listen", "127.0.0.1:7777", "local address to serve on")
	fs.StringVar(&c.tunnel, "tunnel", "auto", `public HTTPS address: "auto" (Tailscale Funnel when Tailscale is up, else none), "tailscale", "ngrok" or "none"`)
	fs.StringVar(&c.tunnelDomain, "tunnel-domain", "", "static ngrok domain (with -tunnel ngrok)")
	fs.StringVar(&c.publicURL, "public-url", "", "your own public origin in front of -listen, instead of a tunnel")
	fs.StringVar(&agents, "agents", "claude,codex", "comma-separated agent names; each gets a machine and an MCP endpoint /mcp/NAME")
	fs.IntVar(&c.hubPort, "hub-port", 7780, "loopback port for the git hub's web UI")
	fs.StringVar(&c.memory, "memory", "4g", "memory limit per agent machine")
	fs.StringVar(&c.cpus, "cpus", "", "CPU limit per agent machine (empty: no limit)")
	fs.StringVar(&c.podman, "podman", "podman", "podman binary")
	fs.DurationVar(&c.execTimeout, "exec-timeout", 30*time.Minute, "longest a repl call may run")
	fs.BoolVar(&c.interactive, "interactive", true, "read approvals typed in this terminal")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	for _, a := range strings.Split(agents, ",") {
		if a = strings.TrimSpace(a); a != "" {
			if !agentName.MatchString(a) || a == "all" {
				return c, fmt.Errorf("agent name %q: lower-case letters, digits and -, starting with a letter", a)
			}
			c.agents = append(c.agents, a)
		}
	}
	if len(c.agents) < 1 {
		return c, errors.New("-agents needs at least one name")
	}
	if c.publicURL != "" {
		c.tunnel = "none"
	}
	return c, nil
}

// pickTunnel resolves "auto": Tailscale Funnel when Tailscale is installed and logged in, else none.
func pickTunnel(ctx context.Context, choice string) string {
	if choice != "auto" {
		return choice
	}
	if _, err := exec.LookPath("tailscale"); err != nil {
		return "none"
	}
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	var st struct{ BackendState string }
	if err != nil || json.Unmarshal(out, &st) != nil || st.BackendState != "Running" {
		return "none"
	}
	return tunnel.Tailscale
}

func say(format string, a ...any) { fmt.Fprintf(os.Stderr, format+"\n", a...) }

func up(ctx context.Context, args []string) error {
	cfg, err := parseUp(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Claim the port first, so a second `combo up` fails before it touches the first one's sockets.
	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return fmt.Errorf("%w (is combo already running? try `combo status`)", err)
	}
	defer ln.Close()

	dir := stateDir()
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "combo.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	logger := slog.New(slog.NewJSONHandler(logFile, nil))

	pv, err := image.CheckPodman(ctx, cfg.podman)
	if err != nil {
		return err
	}
	say("podman %s ok", pv)
	tag, err := image.Ensure(ctx, cfg.podman, os.Stderr)
	if err != nil {
		return err
	}

	// Signing key for login pages and tickets; nothing else to set up: logins are approved, not typed.
	auth, err := loadOrCreateAuth(filepath.Join(dir, "auth.json"))
	if err != nil {
		return err
	}
	store, err := oauth.OpenStore(filepath.Join(dir, "state.json"))
	if err != nil {
		return err
	}

	h, err := hub.Ensure(ctx, hub.Config{Podman: cfg.podman, HostPort: cfg.hubPort, StateDir: dir, Agents: cfg.agents,
		Out: func(s string) { say("%s", s) }})
	if err != nil {
		return err
	}
	say("git hub ready (web UI on %s)", h.LocalURL())

	b, err := bus.New(append(cfg.agents, "owner"))
	if err != nil {
		return err
	}
	sched := boxes.NewScheduler(logger)
	go sched.Sweep(ctx)
	for _, c := range store.Credentials(boxes.CredentialKind) {
		_, name, _ := strings.Cut(c.Subject, "/")
		sched.Register(boxes.Box{Name: name, Agent: c.Agent, Slots: 1})
	}

	// The public address comes first: it goes into every token and link.
	listen := cfg.listen
	publicURL := cfg.publicURL
	tunnelKind := pickTunnel(ctx, cfg.tunnel)
	var tun *tunnel.Tunnel
	if tunnelKind != "none" {
		say("bringing up %s tunnel", tunnelKind)
		tun, err = tunnel.Start(ctx, tunnel.Config{Provider: tunnelKind, Addr: listen, Domain: cfg.tunnelDomain, Notify: func(m string) { say("%s", m) }})
		if err != nil {
			return fmt.Errorf("tunnel: %w (use -tunnel none to stay local)", err)
		}
		defer tun.Stop()
		publicURL = tun.URL
	}
	if publicURL == "" {
		publicURL = "http://" + listen
	}
	publicURL = strings.TrimSuffix(publicURL, "/")

	approvals := approval.New(approval.DefaultTTL)
	var resources []string
	labels := map[string]string{}
	for _, a := range cfg.agents {
		resources = append(resources, "/mcp/"+a)
		labels["/mcp/"+a] = a
	}
	authServer, err := oauth.New(oauth.Config{PublicURL: publicURL, Resources: resources, Labels: labels, Title: "combo",
		Approvals: approvals, Auth: auth, Store: store, Logger: logger})
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	authServer.Register(mux)
	boxAPI := &boxes.API{PublicURL: publicURL, Agents: cfg.agents, Approvals: approvals, Store: store, Sched: sched, Logger: logger}
	boxAPI.Register(mux)
	registerJoin(mux, publicURL, cfg.agents)
	(&dashboard{session: authServer.OwnerSession, approvals: approvals, sched: sched, bus: b, agents: cfg.agents, publicURL: publicURL}).register(mux)

	for _, a := range cfg.agents {
		sock := filepath.Join(runDir, a)
		info := agentapi.Info{Me: a, Agents: cfg.agents, HubURL: hub.InternalURL, HubUser: a,
			JoinCmd: fmt.Sprintf("curl -fsSL %s/join/%s | sh", publicURL, a)}
		if err := agentapi.Listen(ctx, sock, agentapi.Config{Agent: a, Bus: b, Sched: sched, Info: info, Logger: logger}); err != nil {
			return err
		}
		if err := machine.Ensure(ctx, machine.Spec{Podman: cfg.podman, Agent: a, Image: tag, SocketDir: sock, HubToken: h.Token(a),
			Memory: cfg.memory, CPUs: cfg.cpus}); err != nil {
			return err
		}
		runner, err := podman.New(podman.Config{Binary: cfg.podman, Container: machine.Name(a), MaxOutput: 1 << 20})
		if err != nil {
			return err
		}
		tools, err := devcontainer.New(runner, devcontainer.Options{Timeout: cfg.execTimeout, Logger: logger, Description: replDescription(a, cfg.agents)})
		if err != nil {
			return err
		}
		srv, err := mcp.NewServer(tools, logger, 8)
		if err != nil {
			return err
		}
		srv.SetInfo("combo", buildVersion(), instructions(a, cfg.agents))
		path := "/mcp/" + a
		mux.Handle(path, authServer.RequireTokenFor(path, srv.HTTPHandlerAt(path)))
		say("machine %s ready", machine.Name(a))
	}

	// Boxes push and pull git through here, so its body limit is large; everything else stays small.
	gitProxy := h.GitProxy(func(r *http.Request) (string, bool) {
		agent, _, ok := boxAPI.Authenticate(r)
		return agent, ok
	}, logger)
	origin := publicURL
	small, err := httpguard.Wrap(mux, httpguard.Options{AllowedOrigins: []string{origin}, RatePerSecond: 50, Burst: 200, MaxBodyBytes: 8 << 20})
	if err != nil {
		return err
	}
	big, err := httpguard.Wrap(gitProxy, httpguard.Options{AllowedOrigins: []string{origin}, RatePerSecond: 50, Burst: 200, MaxBodyBytes: 2 << 30})
	if err != nil {
		return err
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		if strings.HasPrefix(r.URL.Path, "/git/") {
			big.ServeHTTP(rec, r)
		} else {
			small.ServeHTTP(rec, r)
		}
		logger.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", time.Since(start).Milliseconds())
	})

	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(sctx)
	}()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(ln) }()

	if err := serveAdmin(ctx, adminDeps{approvals: approvals, sched: sched, store: store, bus: b, agents: cfg.agents, publicURL: publicURL}); err != nil {
		return err
	}
	printConnect(publicURL, cfg.agents, tunnelKind != "none" || cfg.publicURL != "")
	go announceApprovals(ctx, approvals)
	if cfg.interactive && isTerminal(os.Stdin) {
		go readApprovals(ctx, approvals, os.Stdin)
	}
	if tun != nil && tun.Done() != nil {
		go func() {
			select {
			case err := <-tun.Done():
				say("tunnel died: %v", err)
				stop()
			case <-ctx.Done():
			}
		}()
	}
	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	say("stopped. Machines and the hub keep running in podman; `combo up` picks them up again.")
	return nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func loadOrCreateAuth(path string) (oauth.AuthFile, error) {
	a, err := oauth.LoadSigningFile(path)
	if err == nil && len(a.SigningKey) >= 32 {
		return a, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return a, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return a, err
	}
	a = oauth.AuthFile{SigningKey: key}
	return a, oauth.SaveAuthFile(path, a)
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func printConnect(publicURL string, agents []string, public bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "\n  combo is up at %s\n\n", publicURL)
	for _, a := range agents {
		fmt.Fprintf(&b, "  %-8s MCP URL  %s/mcp/%s\n", a, publicURL, a)
	}
	b.WriteString("\n  Connect (each login shows a code; approve it here by typing it, or y):\n")
	first := agents[0]
	fmt.Fprintf(&b, "    Claude Code   claude mcp add --transport http combo %s/mcp/%s\n", publicURL, first)
	if len(agents) > 1 {
		fmt.Fprintf(&b, "    Codex CLI     codex mcp add combo --url %s/mcp/%s && codex mcp login combo\n", publicURL, agents[1])
	}
	if public {
		b.WriteString("    claude.ai / ChatGPT   add a custom connector with the MCP URL; no client ID or secret needed\n")
		fmt.Fprintf(&b, "\n  Add a box (any machine with podman):\n    curl -fsSL %s/join/%s | sh\n", publicURL, first)
	} else {
		b.WriteString("    (local only: claude.ai, ChatGPT and remote boxes need a public URL; install Tailscale or pass -public-url)\n")
		fmt.Fprintf(&b, "\n  Add a box on this machine:\n    curl -fsSL %s/join/%s | sh\n", publicURL, first)
	}
	fmt.Fprintf(&b, "\n  Dashboard: %s/  (sign the browser in once by approving its code)   Status: combo status   Stop: Ctrl+C\n\n", publicURL)
	fmt.Fprint(os.Stderr, b.String())
}

func announceApprovals(ctx context.Context, a *approval.Approvals) {
	ch, unsub := a.Subscribe()
	defer unsub()
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-ch:
			say("\n  >> approval needed  %s\n     type the code (or y if it is the only one) and Enter to approve; \"n CODE\" to deny", r)
		}
	}
}

// readApprovals turns lines typed in the terminal into decisions.
func readApprovals(ctx context.Context, a *approval.Approvals, in io.Reader) {
	sc := bufio.NewScanner(in)
	for sc.Scan() && ctx.Err() == nil {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		approve := true
		fields := strings.Fields(line)
		if strings.EqualFold(fields[0], "n") || strings.EqualFold(fields[0], "no") || strings.EqualFold(fields[0], "deny") {
			approve = false
			fields = fields[1:]
		}
		code := strings.Join(fields, "")
		if code == "" || strings.EqualFold(code, "y") || strings.EqualFold(code, "yes") {
			p := a.Pending()
			if len(p) != 1 {
				say("  %d requests are waiting; type the code of the one you mean", len(p))
				for _, r := range p {
					say("    %s", r)
				}
				continue
			}
			code = p[0].Code
		}
		r, err := a.Decide(code, approve, "")
		if err != nil {
			say("  %v", err)
			continue
		}
		verb := "approved"
		if !approve {
			verb = "denied"
		}
		say("  %s %s", verb, r)
	}
}
