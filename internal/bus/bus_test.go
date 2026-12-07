package bus

import (
	"context"
	"testing"
	"time"
)

func newBus(t *testing.T, dir string) *Bus {
	t.Helper()
	b, err := Open(dir, []string{"claude", "codex", "owner"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestThreadsAndCursors(t *testing.T) {
	b := newBus(t, "")
	b.Send("claude/report", "codex", "to all codex threads", nil, "")
	b.Send("claude/report", "codex/gpu", "only gpu", []string{"p/a.pdf"}, "")
	if got := b.Take("codex/gpu"); len(got) != 2 || got[1].Files[0] != "p/a.pdf" {
		t.Fatalf("gpu got %+v", got)
	}
	if got := b.Take("codex/main"); len(got) != 1 || got[0].Text != "to all codex threads" {
		t.Fatalf("main got %+v", got)
	}
	if len(b.Take("codex/gpu")) != 0 {
		t.Fatal("cursor did not advance")
	}
	if len(b.History("codex", 10)) != 2 {
		t.Fatal("history must keep read mail")
	}
	if _, err := b.Send("claude", "claude", "x", nil, ""); err == nil {
		t.Fatal("self send")
	}
	if _, err := b.Send("claude", "codex/Bad Name", "x", nil, ""); err == nil {
		t.Fatal("bad thread accepted")
	}
	to, _ := b.Send("owner", "all", "hello", nil, "")
	if len(to) != 2 {
		t.Fatalf("all went to %v", to)
	}
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()
	b := newBus(t, dir)
	b.Send("claude", "codex", "one", nil, "")
	b.Send("claude", "codex", "two", nil, "")
	b.Take("codex")
	b.Send("claude", "codex", "three", nil, "")
	b2 := newBus(t, dir)
	got := b2.Take("codex")
	if len(got) != 1 || got[0].Text != "three" || got[0].Seq != 3 {
		t.Fatalf("after reopen %+v", got)
	}
	b2.Send("claude", "codex", "four", nil, "")
	if m := b2.Take("codex"); len(m) != 1 || m[0].Seq != 4 {
		t.Fatalf("seq continues: %+v", m)
	}
}

func TestWaitWakesOnSend(t *testing.T) {
	b := newBus(t, "")
	got := make(chan []Msg)
	go func() {
		m, _ := b.Wait(context.Background(), "codex/x", 10*time.Second)
		got <- m
	}()
	time.Sleep(20 * time.Millisecond)
	b.Send("claude", "codex/y", "other thread", nil, "")
	b.Send("claude", "codex/x", "wake", nil, "")
	select {
	case m := <-got:
		if len(m) != 1 || m[0].Text != "wake" {
			t.Fatalf("got %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not wake")
	}
}
