package oauth

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func multiFixture(t *testing.T) *fixture {
	return newFixtureWith(t, func(c *Config) {
		c.Resources = []string{"/mcp/claude", "/mcp/codex"}
		c.Labels = map[string]string{"/mcp/claude": "Claude", "/mcp/codex": "Codex"}
		c.Title = "combo"
	})
}

func TestMultiTokenIsBoundToOneResource(t *testing.T) {
	f := multiFixture(t)
	p := newPKCE(t)
	code := codeFrom(t, f.login(f.loginTicket(p, testPublic+"/mcp/codex"), testPassword, f.currentTOTP()))
	access, refresh := tokensFrom(t, f.exchange(code, p, ""))
	if rec := f.do(http.MethodPost, "/mcp/codex", nil, bearer(access)); rec.Code != http.StatusOK {
		t.Fatalf("own resource: %d", rec.Code)
	}
	rec := f.do(http.MethodPost, "/mcp/claude", nil, bearer(access))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("other resource accepted: %d", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "/.well-known/oauth-protected-resource/mcp/claude") {
		t.Fatalf("challenge points at %q", got)
	}
	// A refresh without resource keeps the original binding.
	rec = f.do(http.MethodPost, "/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}, basicAuth(f.auth.ClientID, f.secret))
	access2, _ := tokensFrom(t, rec)
	if rec := f.do(http.MethodPost, "/mcp/codex", nil, bearer(access2)); rec.Code != http.StatusOK {
		t.Fatalf("refreshed token: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/mcp/claude", nil, bearer(access2)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refreshed token crossed resources: %d", rec.Code)
	}
}

func TestMultiRefreshCannotSwitchResource(t *testing.T) {
	f := multiFixture(t)
	p := newPKCE(t)
	code := codeFrom(t, f.login(f.loginTicket(p, testPublic+"/mcp/codex"), testPassword, f.currentTOTP()))
	_, refresh := tokensFrom(t, f.exchange(code, p, ""))
	rec := f.do(http.MethodPost, "/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"resource": {testPublic + "/mcp/claude"}}, basicAuth(f.auth.ClientID, f.secret))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("switching resource on refresh: %d", rec.Code)
	}
}

func TestMultiLoginAsksWhenResourceMissing(t *testing.T) {
	f := multiFixture(t)
	p := newPKCE(t)
	q := f.authParams(p, "")
	q.Del("resource")
	form := f.do(http.MethodGet, "/authorize?"+q.Encode(), nil, nil)
	body := form.Body.String()
	if form.Code != http.StatusOK || !strings.Contains(body, `<select name="resource"`) || !strings.Contains(body, ">Codex<") {
		t.Fatalf("picker missing: %d %s", form.Code, body)
	}
	ticket := ticketRe.FindStringSubmatch(body)[1]
	// No choice: refused without spending a login attempt.
	if rec := f.login(ticket, testPassword, f.currentTOTP()); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing choice: %d", rec.Code)
	}
	// A made-up resource is refused too.
	bad := url.Values{"ticket": {ticket}, "password": {testPassword}, "totp": {f.currentTOTP()}, "resource": {"https://evil.test/mcp"}}
	if rec := f.do(http.MethodPost, "/authorize", bad, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("foreign resource: %d", rec.Code)
	}
	good := url.Values{"ticket": {ticket}, "password": {testPassword}, "totp": {f.currentTOTP()}, "resource": {testPublic + "/mcp/claude"}}
	code := codeFrom(t, f.do(http.MethodPost, "/authorize", good, nil))
	access, _ := tokensFrom(t, f.exchange(code, p, ""))
	if rec := f.do(http.MethodPost, "/mcp/claude", nil, bearer(access)); rec.Code != http.StatusOK {
		t.Fatalf("chosen resource: %d", rec.Code)
	}
}

func TestMultiRejectsUnknownResource(t *testing.T) {
	f := multiFixture(t)
	p := newPKCE(t)
	if rec := f.do(http.MethodGet, "/authorize?"+f.authParams(p, testPublic+"/mcp").Encode(), nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown resource: %d", rec.Code)
	}
}

func TestMultiPathMetadata(t *testing.T) {
	f := multiFixture(t)
	var pr map[string]any
	rec := f.do(http.MethodGet, "/.well-known/oauth-protected-resource/mcp/codex", nil, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &pr)
	if pr["resource"] != testPublic+"/mcp/codex" {
		t.Fatalf("metadata = %v", pr)
	}
	if rec := f.do(http.MethodGet, "/.well-known/oauth-protected-resource/nope", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown metadata path: %d", rec.Code)
	}
}

func TestRevokeResource(t *testing.T) {
	f := multiFixture(t)
	p := newPKCE(t)
	code := codeFrom(t, f.login(f.loginTicket(p, testPublic+"/mcp/codex"), testPassword, f.currentTOTP()))
	access, _ := tokensFrom(t, f.exchange(code, p, ""))
	n, err := f.srv.cfg.Store.RevokeResource(testPublic + "/mcp/codex")
	if err != nil || n != 2 {
		t.Fatalf("revoked %d: %v", n, err)
	}
	if rec := f.do(http.MethodPost, "/mcp/codex", nil, bearer(access)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token still works: %d", rec.Code)
	}
}
