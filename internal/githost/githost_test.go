package githost

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func newHost(t *testing.T) (*Host, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h, err := Open(t.TempDir(), make([]byte, 32), srv.URL)
	if err != nil {
		t.Skip(err)
	}
	box := func(r *http.Request) (string, bool) {
		return "codex", r.Header.Get("Authorization") == "Bearer box-secret"
	}
	mux.Handle("/git/", h.Handler(box, slog.New(slog.NewTextHandler(io.Discard, nil))))
	return h, srv
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestPushCloneAndACL(t *testing.T) {
	h, srv := newHost(t)
	repo, err := h.Create("claude", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if repo.URL != srv.URL+"/git/claude/demo.git" {
		t.Fatalf("url %s", repo.URL)
	}
	work := t.TempDir()
	authURL := strings.Replace(repo.URL, "://", "://claude:"+h.Token("claude")+"@", 1)
	git(t, work, "init", "-q", "-b", "main")
	git(t, work, "-c", "user.name=a", "-c", "user.email=a@b", "commit", "-q", "--allow-empty", "-m", "first")
	git(t, work, "push", "-q", authURL, "main")

	// codex can't see it until shared, then can clone with its box token.
	other := t.TempDir()
	clone := func() error {
		cmd := exec.Command("git", "-c", "http.extraHeader=Authorization: Bearer box-secret", "clone", "-q", repo.URL, filepath.Join(other, "c"))
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		return cmd.Run()
	}
	if clone() == nil {
		t.Fatal("unshared repo was cloned")
	}
	if err := h.Share("claude", "demo", "codex"); err != nil {
		t.Fatal(err)
	}
	if err := clone(); err != nil {
		t.Fatal("shared clone failed:", err)
	}
	if got := git(t, filepath.Join(other, "c"), "log", "--format=%s"); strings.TrimSpace(got) != "first" {
		t.Fatalf("log %q", got)
	}
	if len(h.List("codex")) != 1 || len(h.List("nobody")) != 0 {
		t.Fatal("list")
	}
	// The ACL survives a reopen.
	h2, err := Open(h.root, make([]byte, 32), srv.URL)
	if err != nil || len(h2.List("codex")) != 1 {
		t.Fatal("reopen", err)
	}
}

func TestTokens(t *testing.T) {
	h, _ := newHost(t)
	tok := h.Token("claude")
	if a, ok := h.CheckToken(tok); !ok || a != "claude" {
		t.Fatal("valid token refused")
	}
	if _, ok := h.CheckToken(strings.Replace(tok, "claude", "codex", 1)); ok {
		t.Fatal("token for another agent accepted")
	}
	if _, ok := h.CheckToken("x"); ok {
		t.Fatal("junk accepted")
	}
	if _, err := h.Create("claude", "../x"); err == nil {
		t.Fatal("bad name accepted")
	}
}
