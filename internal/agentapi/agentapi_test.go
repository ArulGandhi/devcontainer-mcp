package agentapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/workspace"
)

func TestOverUnixSocket(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ws, err := workspace.Open(t.TempDir(), "https://x", []string{"claude", "codex"}, make([]byte, 32), log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir, err := os.MkdirTemp("", "aa") // short path: unix socket paths are limited to ~100 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, a := range ws.Agents {
		if err := Listen(ctx, dir+"/"+a, Config{Agent: a, W: ws, Logger: log}); err != nil {
			t.Fatal(err)
		}
	}
	client := func(agent string) *http.Client {
		return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", dir+"/"+agent+"/"+SocketName)
		}}}
	}
	waited := make(chan string)
	go func() {
		resp, err := client("codex").Post("http://combo/wait", "application/json", strings.NewReader(`{"seconds":5}`))
		if err != nil {
			waited <- err.Error()
			return
		}
		defer resp.Body.Close()
		var res workspace.WaitResult
		json.NewDecoder(resp.Body).Decode(&res)
		if len(res.Messages) != 1 {
			waited <- "no message"
			return
		}
		waited <- res.Messages[0].From + ":" + res.Messages[0].Text
	}()
	time.Sleep(50 * time.Millisecond)
	resp, err := client("claude").Post("http://combo/say", "application/json", strings.NewReader(`{"to":"codex","text":"ping"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("say: %v %v", err, resp)
	}
	if got := <-waited; got != "claude/main:ping" {
		t.Fatalf("codex got %q", got)
	}
	resp, _ = client("codex").Get("http://combo/whoami")
	var info map[string]any
	json.NewDecoder(resp.Body).Decode(&info)
	if info["me"] != "codex" {
		t.Fatalf("whoami %+v", info)
	}
	resp, _ = client("codex").Post("http://combo/wait", "application/json", strings.NewReader(`{"seconds":99999}`))
	if resp.StatusCode != 400 {
		t.Fatalf("over-long wait: %d", resp.StatusCode)
	}

	// Files: push raw bytes, then the log shows who did it, and a message carries the file with a link.
	req, _ := http.NewRequest(http.MethodPut, "http://combo/raw/report/draft.md", strings.NewReader("# hi"))
	req.Header.Set("X-Combo-Thread", "writer")
	resp, err = client("claude").Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("put: %v %v", err, resp.StatusCode)
	}
	resp, _ = client("codex").Get("http://combo/log?project=report")
	var log2 []map[string]any
	json.NewDecoder(resp.Body).Decode(&log2)
	if len(log2) != 1 || log2[0]["who"] != "claude/writer" {
		t.Fatalf("log %+v", log2)
	}
	resp, _ = client("claude").Post("http://combo/say", "application/json", strings.NewReader(`{"to":"codex/gpu","text":"see","files":["report/draft.md"]}`))
	if resp.StatusCode != 200 {
		t.Fatal("say with file")
	}
	req, _ = http.NewRequest(http.MethodGet, "http://combo/inbox", nil)
	req.Header.Set("X-Combo-Thread", "gpu")
	resp, _ = client("codex").Do(req)
	var inbox []workspace.MsgView
	json.NewDecoder(resp.Body).Decode(&inbox)
	if len(inbox) != 1 || !strings.HasPrefix(inbox[0].Links["report/draft.md"], "https://x/f/") {
		t.Fatalf("inbox %+v", inbox)
	}

	// Delegation: claude gives codex a task; codex finishes it; claude's wait sees the event.
	resp, _ = client("claude").Post("http://combo/tasks", "application/json", strings.NewReader(`{"to":"codex","title":"train","project":"report"}`))
	var task map[string]any
	json.NewDecoder(resp.Body).Decode(&task)
	id, _ := task["id"].(string)
	if id == "" {
		t.Fatalf("task %+v", task)
	}
	got := make(chan string)
	go func() {
		resp, err := client("claude").Post("http://combo/wait", "application/json", strings.NewReader(`{"on":["task:`+id+`"],"seconds":5}`))
		if err != nil {
			got <- err.Error()
			return
		}
		var res workspace.WaitResult
		json.NewDecoder(resp.Body).Decode(&res)
		if len(res.Events) == 0 {
			got <- "nothing"
			return
		}
		got <- res.Events[len(res.Events)-1].Kind
	}()
	time.Sleep(50 * time.Millisecond)
	resp, _ = client("codex").Post("http://combo/tasks/"+id+"/finish", "application/json", strings.NewReader(`{"note":"done","files":["report/draft.md"]}`))
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("finish: %s", b)
	}
	if g := <-got; g != "task" {
		t.Fatalf("wait got %q", g)
	}
}
