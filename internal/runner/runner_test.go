package runner

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestHostSelf(t *testing.T) {
	h := &Host{Home: t.TempDir(), Env: []string{"COMBO_AGENT=x"}, MaxOutput: 1 << 10}
	res, err := h.Exec(context.Background(), strings.NewReader("hi"), "sh", "-c", `echo "$HOME|$COMBO_AGENT|$(cat)"; exit 3`)
	if err != nil || res.ExitCode != 3 || strings.TrimSpace(res.Stdout) != h.Home+"|x|hi" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestHostCancelKillsDetached(t *testing.T) {
	home := t.TempDir()
	h := &Host{Home: home, MaxOutput: 1 << 10}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	// A detached child that would touch a file after 2s must die with the run.
	_, err := h.Exec(ctx, nil, "sh", "-c", `setsid sh -c 'sleep 2; touch "$HOME/alive"' & sleep 30`)
	if err == nil {
		t.Fatal("expected a stop error")
	}
	time.Sleep(2500 * time.Millisecond)
	res, _ := (&Host{Home: home, MaxOutput: 64}).Exec(context.Background(), nil, "sh", "-c", `test -e "$HOME/alive" && echo yes || echo no`)
	if strings.TrimSpace(res.Stdout) != "no" {
		t.Fatal("detached child survived the cancel")
	}
}

func TestOutputIsTruncated(t *testing.T) {
	h := &Host{Home: t.TempDir(), MaxOutput: 8}
	res, err := h.Exec(context.Background(), nil, "sh", "-c", "echo 0123456789")
	if err != nil || !res.Truncated || res.Stdout != "01234567" {
		t.Fatalf("%+v %v", res, err)
	}
}
