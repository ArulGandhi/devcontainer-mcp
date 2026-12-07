package workspace

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
)

// TestWrapTaskRoundTrip runs a wrapped task with bash: it reads an input from the store and its outputs
// land back in the store, all through signed links.
func TestWrapTaskRoundTrip(t *testing.T) {
	for _, tool := range []string{"bash", "curl", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	w, err := Open(t.TempDir(), srv.URL, []string{"claude", "codex"}, make([]byte, 32), log)
	if err != nil {
		t.Fatal(err)
	}
	h := w.Links.Handler(w.Store, nil, log)
	mux.Handle("/f/", h)
	mux.Handle("/fp/", h)
	if _, err := w.Store.Put("proj/data.txt", strings.NewReader("3\n4\n"), -1, ""); err != nil {
		t.Fatal(err)
	}
	script, err := w.WrapTask(boxes.Task{ID: "t1", Timeout: time.Minute, Inputs: []string{"proj/data.txt"},
		Outputs: []string{"out/*.txt"}, Script: "mkdir -p out; awk '{s+=$1} END {print s}' in/data.txt > out/sum.txt; echo 'x' > 'out/a b.txt'; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("exit: %v\n%s", err, out)
	}
	f, _, err := w.Store.Open("proj/runs/t1/out/sum.txt")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b, _ := io.ReadAll(f)
	if strings.TrimSpace(string(b)) != "7" {
		t.Fatalf("sum %q", b)
	}
	if _, err := w.Store.Stat("proj/runs/t1/out/a b.txt", false); err != nil {
		t.Fatalf("spaced name: %v\n%s", err, out)
	}
}
