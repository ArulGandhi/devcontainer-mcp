package approval

import (
	"context"
	"testing"
	"time"
)

func TestApproveFlow(t *testing.T) {
	a := New(time.Minute)
	sub, stop := a.Subscribe()
	defer stop()
	r, err := a.Open(Client, "codex", "ChatGPT")
	if err != nil {
		t.Fatal(err)
	}
	if got := <-sub; got.Code != r.Code {
		t.Fatalf("subscriber saw %v", got)
	}
	if len(a.Pending()) != 1 {
		t.Fatal("not pending")
	}
	done := make(chan Request)
	go func() { done <- a.Wait(context.Background(), r.ID) }()
	lower := "  " + string([]byte{r.Code[0] + 32}) + r.Code[1:4] + r.Code[5:] // lower-case first letter, no dash
	if r.Code[0] >= '2' && r.Code[0] <= '9' {
		lower = r.Code[:4] + r.Code[5:]
	}
	if _, err := a.Decide(lower, true, ""); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.State != Approved || got.Agent != "codex" {
		t.Fatalf("got %+v", got)
	}
	if _, err := a.Decide(r.Code, true, ""); err == nil {
		t.Fatal("decided twice")
	}
	if _, ok := a.Consume(r.ID); !ok {
		t.Fatal("consume approved")
	}
	if _, ok := a.Consume(r.ID); ok {
		t.Fatal("consumed twice")
	}
}

func TestDenyAndOverrideAgent(t *testing.T) {
	a := New(time.Minute)
	r1, _ := a.Open(Box, "claude", "laptop")
	r2, _ := a.Open(Box, "claude", "server")
	a.Decide(r1.Code, false, "")
	a.Decide(r2.Code, true, "codex")
	if a.Get(r1.ID).State != Denied || a.Get(r2.ID).Agent != "codex" {
		t.Fatalf("%+v %+v", a.Get(r1.ID), a.Get(r2.ID))
	}
}

func TestExpiry(t *testing.T) {
	a := New(time.Minute)
	now := time.Now()
	a.Now = func() time.Time { return now }
	r, _ := a.Open(Client, "claude", "x")
	now = now.Add(2 * time.Minute)
	if a.Get(r.ID).State != Expired {
		t.Fatal("not expired")
	}
	if _, err := a.Decide(r.Code, true, ""); err == nil {
		t.Fatal("approved an expired request")
	}
	if got := a.Wait(context.Background(), r.ID); got.State != Expired {
		t.Fatalf("wait %v", got.State)
	}
}

func TestNormalizeCode(t *testing.T) {
	if got := NormalizeCode(" abcd efgh "); got != "ABCD-EFGH" {
		t.Fatal(got)
	}
}
