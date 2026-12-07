package bus

import (
	"context"
	"testing"
	"time"
)

func newBus(t *testing.T) *Bus {
	t.Helper()
	b, err := New([]string{"claude", "codex", "gemini"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSendAndTake(t *testing.T) {
	b := newBus(t)
	if _, err := b.Send("claude", "codex", "hi"); err != nil {
		t.Fatal(err)
	}
	msgs := b.Take("codex")
	if len(msgs) != 1 || msgs[0].From != "claude" || msgs[0].Text != "hi" || msgs[0].Seq != 1 {
		t.Fatalf("got %+v", msgs)
	}
	if len(b.Take("codex")) != 0 {
		t.Fatal("take must drain")
	}
}

func TestWaitWakesOnSend(t *testing.T) {
	b := newBus(t)
	got := make(chan []Msg)
	go func() {
		m, _ := b.Wait(context.Background(), "codex", 10*time.Second)
		got <- m
	}()
	time.Sleep(20 * time.Millisecond)
	b.Send("claude", "codex", "wake")
	select {
	case m := <-got:
		if len(m) != 1 || m[0].Text != "wake" {
			t.Fatalf("got %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not wake")
	}
}

func TestWaitTimesOutEmpty(t *testing.T) {
	b := newBus(t)
	m, err := b.Wait(context.Background(), "claude", 10*time.Millisecond)
	if err != nil || len(m) != 0 {
		t.Fatalf("got %v %v", m, err)
	}
}

func TestWaitReturnsQueuedImmediately(t *testing.T) {
	b := newBus(t)
	b.Send("codex", "claude", "early")
	start := time.Now()
	m, _ := b.Wait(context.Background(), "claude", time.Minute)
	if len(m) != 1 || time.Since(start) > time.Second {
		t.Fatalf("got %v after %v", m, time.Since(start))
	}
}

func TestBroadcastAndValidation(t *testing.T) {
	b := newBus(t)
	to, err := b.Send("claude", "all", "everyone")
	if err != nil || len(to) != 2 {
		t.Fatalf("broadcast to %v: %v", to, err)
	}
	if p := b.Pending(); p["codex"] != 1 || p["gemini"] != 1 || p["claude"] != 0 {
		t.Fatalf("pending %v", p)
	}
	for _, c := range [][3]string{{"claude", "claude", "x"}, {"claude", "nobody", "x"}, {"nobody", "codex", "x"}, {"claude", "codex", ""}} {
		if _, err := b.Send(c[0], c[1], c[2]); err == nil {
			t.Fatalf("send %v accepted", c)
		}
	}
}

func TestWaitHonoursContext(t *testing.T) {
	b := newBus(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Wait(ctx, "claude", time.Minute); err == nil {
		t.Fatal("cancelled wait returned no error")
	}
}
