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

	"github.com/ArulGandhi/devcontainer-mcp/internal/bus"
)

func TestOverUnixSocket(t *testing.T) {
	b, _ := bus.New([]string{"claude", "codex"})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir, err := os.MkdirTemp("", "aa") // short path: unix socket paths are limited to ~100 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, a := range b.Agents() {
		if err := Listen(ctx, dir+"/"+a, Config{Agent: a, Bus: b, Info: Info{Me: a, Agents: b.Agents()}, Logger: log}); err != nil {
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
		var msgs []bus.Msg
		json.NewDecoder(resp.Body).Decode(&msgs)
		if len(msgs) != 1 {
			waited <- "no message"
			return
		}
		waited <- msgs[0].From + ":" + msgs[0].Text
	}()
	time.Sleep(50 * time.Millisecond)
	resp, err := client("claude").Post("http://combo/say", "application/json", strings.NewReader(`{"to":"codex","text":"ping"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("say: %v %v", err, resp)
	}
	if got := <-waited; got != "claude:ping" {
		t.Fatalf("codex got %q", got)
	}
	resp, _ = client("codex").Get("http://combo/whoami")
	var info Info
	json.NewDecoder(resp.Body).Decode(&info)
	if info.Me != "codex" {
		t.Fatalf("whoami %+v", info)
	}
	resp, _ = client("codex").Post("http://combo/wait", "application/json", strings.NewReader(`{"seconds":99999}`))
	if resp.StatusCode != 400 {
		t.Fatalf("over-long wait: %d", resp.StatusCode)
	}
}
