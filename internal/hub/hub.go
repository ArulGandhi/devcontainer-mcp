// Package hub runs the shared git hub: one Forgejo container with SQLite on the combo podman network.
// Agent machines reach it directly as http://combo-hub:3000; remote boxes reach it through the
// instance's /git/ proxy, which swaps a box token for the owning agent's hub token.
package hub

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	Name        = "combo-hub"
	Network     = "combo"
	InternalURL = "http://combo-hub:3000"
	Image       = "codeberg.org/forgejo/forgejo:11"
	Volume      = "combo-hub-data"
)

type Config struct {
	Podman   string
	HostPort int    // published on 127.0.0.1 for the instance's own use
	StateDir string // where hub-tokens.json lives
	Agents   []string
	Out      func(string)
}

type Hub struct {
	cfg    Config
	tokens map[string]string
	local  string // http://127.0.0.1:port
}

func run(ctx context.Context, bin string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %v: %s", bin, args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// EnsureNetwork creates the podman network the hub and the agent machines share.
func EnsureNetwork(ctx context.Context, bin string) error {
	if exec.CommandContext(ctx, bin, "network", "exists", Network).Run() == nil {
		return nil
	}
	_, err := run(ctx, bin, "network", "create", Network)
	return err
}

// Ensure starts the hub (pulling and creating it the first time), waits until it answers, and makes
// one Forgejo user and API token per agent.
func Ensure(ctx context.Context, cfg Config) (*Hub, error) {
	if cfg.Podman == "" {
		cfg.Podman = "podman"
	}
	if cfg.HostPort == 0 {
		cfg.HostPort = 7780
	}
	if cfg.Out == nil {
		cfg.Out = func(string) {}
	}
	h := &Hub{cfg: cfg, local: fmt.Sprintf("http://127.0.0.1:%d", cfg.HostPort)}
	if err := EnsureNetwork(ctx, cfg.Podman); err != nil {
		return nil, err
	}
	state, err := run(ctx, cfg.Podman, "container", "inspect", "--format", "{{.State.Status}}", Name)
	switch state = strings.TrimSpace(state); {
	case err != nil:
		cfg.Out("starting the git hub (Forgejo; first start pulls the image)")
		_, err := run(ctx, cfg.Podman, "run", "--detach", "--name", Name, "--network", Network, "--restart=unless-stopped",
			"--label", "combo=hub", "--publish", fmt.Sprintf("127.0.0.1:%d:3000", cfg.HostPort), "--volume", Volume+":/data",
			"--env", "USER_UID=1000", "--env", "USER_GID=1000",
			"--env", "FORGEJO__security__INSTALL_LOCK=true",
			"--env", "FORGEJO__database__DB_TYPE=sqlite3",
			"--env", "FORGEJO__server__ROOT_URL="+InternalURL+"/",
			"--env", "FORGEJO__server__OFFLINE_MODE=true",
			"--env", "FORGEJO__service__DISABLE_REGISTRATION=true",
			"--env", "FORGEJO__service__REQUIRE_SIGNIN_VIEW=true",
			"--env", "FORGEJO__actions__ENABLED=false",
			"--env", "FORGEJO__repository__DEFAULT_BRANCH=main",
			Image)
		if err != nil {
			return nil, fmt.Errorf("start hub: %w", err)
		}
	case state != "running":
		if _, err := run(ctx, cfg.Podman, "start", Name); err != nil {
			return nil, err
		}
	}
	if err := h.waitReady(ctx); err != nil {
		return nil, err
	}
	if err := h.ensureUsers(ctx); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Hub) waitReady(ctx context.Context) error {
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		resp, err := http.Get(h.local + "/api/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("git hub did not become ready within 2 minutes; see `podman logs combo-hub`")
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (h *Hub) ensureUsers(ctx context.Context) error {
	path := filepath.Join(h.cfg.StateDir, "hub-tokens.json")
	h.tokens = map[string]string{}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &h.tokens)
	}
	changed := false
	for _, a := range h.cfg.Agents {
		if tok := h.tokens[a]; tok != "" && h.tokenWorks(tok) {
			continue
		}
		forgejo := func(args ...string) (string, error) {
			return run(ctx, h.cfg.Podman, append([]string{"exec", "--user", "1000", Name, "forgejo", "admin", "user"}, args...)...)
		}
		out, err := forgejo("create", "--username", a, "--email", a+"@combo.local", "--password", randomHex(16), "--admin", "--must-change-password=false")
		if err != nil && !strings.Contains(strings.ToLower(out), "already exists") {
			return fmt.Errorf("hub user %s: %w", a, err)
		}
		tok, err := forgejo("generate-access-token", "--username", a, "--token-name", "combo-"+randomHex(4), "--scopes", "all", "--raw")
		if err != nil {
			return fmt.Errorf("hub token %s: %w", a, err)
		}
		h.tokens[a] = strings.TrimSpace(tok)
		changed = true
	}
	if changed {
		raw, _ := json.Marshal(h.tokens)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) tokenWorks(tok string) bool {
	req, _ := http.NewRequest(http.MethodGet, h.local+"/api/v1/user", nil)
	req.Header.Set("Authorization", "token "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// Token is the agent's hub API token.
func (h *Hub) Token(agent string) string { return h.tokens[agent] }

// LocalURL is where the instance itself reaches the hub.
func (h *Hub) LocalURL() string { return h.local }

// GitProxy serves /git/ for remote boxes. authenticate maps the request's box token to its agent;
// the proxy then talks to the hub as that agent. Only git smart-HTTP and the REST API are passed.
func (h *Hub) GitProxy(authenticate func(*http.Request) (agent string, ok bool), log *slog.Logger) http.Handler {
	target, _ := url.Parse(h.local)
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, "/git")
			pr.Out.URL.RawPath = ""
			pr.Out.Host = "combo-hub:3000"
		},
		FlushInterval: -1,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent, ok := authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="combo"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r.Header.Del("Cookie")
		r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(agent+":"+h.tokens[agent])))
		rp.ServeHTTP(w, r)
	})
}
