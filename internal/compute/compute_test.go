package compute

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/events"
	"github.com/ArulGandhi/devcontainer-mcp/internal/workspace"
)

// A fake colab CLI that runs the wrapped script with the local python, as the remote VM would.
const fakeColab = `#!/bin/sh
for last; do :; done
exec python3 "$last"
`

func TestColabRunRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "colab"), []byte(fakeColab), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	w, err := workspace.Open(dir, srv.URL, []string{"claude", "codex"}, make([]byte, 32), log)
	if err != nil {
		t.Fatal(err)
	}
	h := w.Links.Handler(w.Store, nil, log)
	mux.Handle("/f/", h)
	mux.Handle("/fp/", h)
	os.WriteFile(filepath.Join(dir, "compute.json"), []byte(`{"colab":{"auth":"oauth2"}}`), 0o600)
	m, err := Open(dir, w, log)
	if err != nil {
		t.Fatal(err)
	}
	w.Store.Put("ml/nums.txt", strings.NewReader("1\n2\n3\n"), -1, "")
	c := workspace.Caller{Agent: "codex", Thread: "gpu"}
	script := "nums = [int(x) for x in open('in/nums.txt')]\nopen('out/total.txt','w').write(str(sum(nums)))\nprint('ok')\nraise SystemExit(4)"
	res, err := m.Run(context.Background(), c, map[string]any{"provider": "colab", "script": script, "inputs": []any{"ml/nums.txt"}, "title": "sum"})
	if err != nil {
		t.Fatal(err)
	}
	id := res.(Run).ID
	evs, _ := w.Events.Wait(context.Background(), 0, func(e events.Event) bool { return e.Kind == "compute" && e.Data.(Run).State == Failed }, 20*time.Second)
	if len(evs) == 0 {
		st, _ := m.Status(c, id)
		t.Fatalf("no finish event: %+v", st)
	}
	r := evs[len(evs)-1].Data.(Run)
	if r.ExitCode != 4 || !strings.Contains(r.Log, "uploaded 1 output") {
		t.Fatalf("run %+v", r)
	}
	f, _, err := w.Store.Open("ml/runs/" + id + "/out/total.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	if string(b) != "6" {
		t.Fatalf("total %q", b)
	}
	if msgs := w.Inbox(c, false); len(msgs) != 1 || len(msgs[0].Files) != 1 {
		t.Fatalf("finish message %+v", msgs)
	}
}
