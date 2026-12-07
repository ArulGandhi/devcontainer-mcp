package links

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/store"
)

func setup(t *testing.T) (*Signer, *store.Store, *httptest.Server) {
	st, err := store.Open(t.TempDir(), store.Options{MinFree: 1})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s := NewSigner(make([]byte, 32), srv.URL)
	h := s.Handler(st, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux.Handle("/f/", h)
	mux.Handle("/fp/", h)
	return s, st, srv
}

func do(t *testing.T, method, url, body string, hdr ...string) (int, string) {
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestPutGetRules(t *testing.T) {
	s, _, _ := setup(t)
	put, err := s.Make("PUT", "rep/My Notes (v1).md", 5)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := do(t, "PUT", put.URL, "hello", "X-Content-SHA256", strings.Repeat("0", 64)); code != 422 {
		t.Fatalf("bad checksum: %d", code)
	}
	if code, body := do(t, "PUT", put.URL, "hello"); code != 201 || !strings.Contains(body, `"bytes":5`) {
		t.Fatalf("put: %d %s", code, body)
	}
	if code, _ := do(t, "PUT", put.URL, "again"); code != 409 {
		t.Fatalf("overwrite: %d", code)
	}
	if code, _ := do(t, "GET", put.URL, ""); code != 403 {
		t.Fatalf("put link used for get: %d", code)
	}
	get, _ := s.Make("GET", "rep/My Notes (v1).md", 5)
	if code, body := do(t, "GET", get.URL, ""); code != 200 || body != "hello" {
		t.Fatalf("get: %d %q", code, body)
	}
	if code, _ := do(t, "GET", strings.Replace(get.URL, "v1", "v2", 1), ""); code != 403 {
		t.Fatalf("tampered path: %d", code)
	}
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if code, _ := do(t, "GET", get.URL, ""); code != 403 {
		t.Fatalf("expired: %d", code)
	}
	if _, err := s.Make("GET", "../etc/passwd", 5); err == nil {
		t.Fatal("bad path signed")
	}
}

func TestPrefix(t *testing.T) {
	s, st, _ := setup(t)
	base, err := s.MakePrefix("proj/runs/t1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if code, b := do(t, "PUT", base+"/out/a.json", "{}"); code != 201 {
		t.Fatalf("prefix put: %d %s", code, b)
	}
	if _, err := st.Stat("proj/runs/t1/out/a.json", false); err != nil {
		t.Fatal(err)
	}
	if code, _ := do(t, "PUT", strings.Replace(base, "/t1", "/t2", 1)+"/x", "{}"); code != 403 {
		t.Fatalf("other folder: %d", code)
	}
	if code, _ := do(t, "PUT", base, "{}"); code != 403 {
		t.Fatalf("the folder itself: %d", code)
	}
}
