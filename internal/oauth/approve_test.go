package oauth

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/approval"
)

var (
	codeRe = regexp.MustCompile(`class="code">([A-Z0-9-]+)<`)
	waitRe = regexp.MustCompile(`url=(/authorize/wait\?t=[^"]+)"`)
	csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
)

func approvalFixture(t *testing.T) (*fixture, *approval.Approvals) {
	a := approval.New(time.Minute)
	f := newFixtureWith(t, func(c *Config) {
		c.Resources = []string{"/mcp/claude", "/mcp/codex"}
		c.Labels = map[string]string{"/mcp/claude": "claude", "/mcp/codex": "codex"}
		c.Approvals = a
	})
	return f, a
}

func unescapeHTML(s string) string { return strings.ReplaceAll(s, "&amp;", "&") }

func TestApprovalLoginFlow(t *testing.T) {
	f, a := approvalFixture(t)
	p := newPKCE(t)
	rec := f.do(http.MethodGet, "/authorize?"+f.authParams(p, testPublic+"/mcp/codex").Encode(), nil, nil)
	body := rec.Body.String()
	code := codeRe.FindStringSubmatch(body)
	wait := waitRe.FindStringSubmatch(body)
	if rec.Code != 200 || code == nil || wait == nil {
		t.Fatalf("waiting page: %d %s", rec.Code, body)
	}
	waitURL := unescapeHTML(wait[1])
	if rec := f.do(http.MethodGet, waitURL, nil, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), code[1]) {
		t.Fatalf("still waiting: %d", rec.Code)
	}
	pending := a.Pending()
	if len(pending) != 1 || pending[0].Agent != "codex" || !strings.Contains(pending[0].What, "client.test") {
		t.Fatalf("pending %+v", pending)
	}
	if _, err := a.Decide(code[1], true, ""); err != nil {
		t.Fatal(err)
	}
	authCode := codeFrom(t, f.do(http.MethodGet, waitURL, nil, nil))
	access, _ := tokensFrom(t, f.exchange(authCode, p, ""))
	if rec := f.do(http.MethodPost, "/mcp/codex", nil, bearer(access)); rec.Code != 200 {
		t.Fatalf("approved token: %d", rec.Code)
	}
	// The approval is spent.
	if rec := f.do(http.MethodGet, waitURL, nil, nil); rec.Code == http.StatusFound {
		t.Fatal("approval reused")
	}
}

func TestApprovalDenied(t *testing.T) {
	f, a := approvalFixture(t)
	p := newPKCE(t)
	body := f.do(http.MethodGet, "/authorize?"+f.authParams(p, testPublic+"/mcp/claude").Encode(), nil, nil).Body.String()
	a.Decide(codeRe.FindStringSubmatch(body)[1], false, "")
	if rec := f.do(http.MethodGet, unescapeHTML(waitRe.FindStringSubmatch(body)[1]), nil, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rec.Code)
	}
}

func TestApprovalPickerWhenNoResource(t *testing.T) {
	f, a := approvalFixture(t)
	p := newPKCE(t)
	q := f.authParams(p, "")
	q.Del("resource")
	body := f.do(http.MethodGet, "/authorize?"+q.Encode(), nil, nil).Body.String()
	ticket := ticketRe.FindStringSubmatch(body)
	if ticket == nil || !strings.Contains(body, "<select") {
		t.Fatalf("no picker: %s", body)
	}
	rec := f.do(http.MethodPost, "/authorize", url.Values{"ticket": {ticket[1]}, "resource": {testPublic + "/mcp/claude"}}, nil)
	if codeRe.FindStringSubmatch(rec.Body.String()) == nil || a.Pending()[0].Agent != "claude" {
		t.Fatalf("pick: %d %s", rec.Code, rec.Body.String())
	}
}

func cookieHeader(rec interface{ Result() *http.Response }, jar map[string]string) {
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(jar, c.Name)
		} else {
			jar[c.Name] = c.Value
		}
	}
}

func jarHeaders(jar map[string]string) map[string]string {
	var parts []string
	for k, v := range jar {
		parts = append(parts, k+"="+v)
	}
	return map[string]string{"Cookie": strings.Join(parts, "; ")}
}

func TestBrowserSignInAndApprove(t *testing.T) {
	f, a := approvalFixture(t)
	jar := map[string]string{}
	rec := f.do(http.MethodGet, "/approve", nil, nil)
	cookieHeader(rec, jar)
	browserCode := codeRe.FindStringSubmatch(rec.Body.String())
	if browserCode == nil || jar[pendingCookie] == "" {
		t.Fatalf("browser sign-in page: %s", rec.Body.String())
	}
	// Without approval it stays a code page, and POSTs are refused.
	if rec := f.do(http.MethodPost, "/approve", url.Values{"code": {"X"}, "action": {"approve"}}, jarHeaders(jar)); rec.Code != http.StatusForbidden {
		t.Fatalf("unsigned POST: %d", rec.Code)
	}
	a.Decide(browserCode[1], true, "")
	rec = f.do(http.MethodGet, "/approve", nil, jarHeaders(jar))
	cookieHeader(rec, jar)
	if rec.Code != http.StatusSeeOther || jar[sessionCookie] == "" {
		t.Fatalf("session not issued: %d %v", rec.Code, jar)
	}

	// A client now waits; the signed-in browser approves it.
	p := newPKCE(t)
	body := f.do(http.MethodGet, "/authorize?"+f.authParams(p, testPublic+"/mcp/claude").Encode(), nil, nil).Body.String()
	clientCode := codeRe.FindStringSubmatch(body)[1]
	list := f.do(http.MethodGet, "/approve", nil, jarHeaders(jar)).Body.String()
	csrf := csrfRe.FindStringSubmatch(list)
	if csrf == nil || !strings.Contains(list, clientCode) {
		t.Fatalf("approvals page: %s", list)
	}
	if rec := f.do(http.MethodPost, "/approve", url.Values{"code": {clientCode}, "action": {"approve"}, "csrf": {"wrong"}}, jarHeaders(jar)); rec.Code != http.StatusForbidden {
		t.Fatalf("bad csrf: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/approve", url.Values{"code": {clientCode}, "action": {"approve"}, "csrf": {csrf[1]}}, jarHeaders(jar)); rec.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	codeFrom(t, f.do(http.MethodGet, unescapeHTML(waitRe.FindStringSubmatch(body)[1]), nil, nil))
}
