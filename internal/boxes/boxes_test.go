package boxes

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func sched() *Scheduler {
	return NewScheduler(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestTasksGoOnlyToOwnAgentsBoxes(t *testing.T) {
	s := sched()
	s.Register(Box{Name: "a1", Agent: "claude", Slots: 2})
	s.Register(Box{Name: "b1", Agent: "codex", Slots: 2})
	job, ids, err := s.Submit("claude", []Spec{{Script: "echo 1"}, {Script: "echo 2"}, {Script: "echo 3"}})
	if err != nil || len(ids) != 3 {
		t.Fatal(err)
	}
	got, _, _ := s.Poll(context.Background(), "codex", "b1", nil, 0)
	if len(got) != 0 {
		t.Fatalf("codex box got claude's work: %v", got)
	}
	got, _, _ = s.Poll(context.Background(), "claude", "a1", nil, 0)
	if len(got) != 2 {
		t.Fatalf("slots not honoured: %d", len(got))
	}
	for _, a := range got {
		s.Complete("claude", "a1", Result{ID: a.ID, Stdout: "ok"})
	}
	got, _, _ = s.Poll(context.Background(), "claude", "a1", nil, 0)
	if len(got) != 1 {
		t.Fatalf("third task: %d", len(got))
	}
	s.Complete("claude", "a1", Result{ID: got[0].ID, ExitCode: 3})
	tasks, _ := s.Job(context.Background(), "claude", job, time.Second)
	if len(tasks) != 3 || tasks[2].State != Done || tasks[2].ExitCode != 3 || tasks[0].Stdout != "ok" {
		t.Fatalf("job %+v", tasks)
	}
	if _, err := s.Job(context.Background(), "codex", job, 0); err == nil {
		t.Fatal("another agent read the job")
	}
}

func TestPinnedTask(t *testing.T) {
	s := sched()
	s.Register(Box{Name: "x", Agent: "claude", Slots: 4})
	s.Register(Box{Name: "y", Agent: "claude", Slots: 4})
	s.Submit("claude", []Spec{{Script: "gpu", Box: "y"}})
	if got, _, _ := s.Poll(context.Background(), "claude", "x", nil, 0); len(got) != 0 {
		t.Fatal("pinned task went elsewhere")
	}
	if got, _, _ := s.Poll(context.Background(), "claude", "y", nil, 0); len(got) != 1 {
		t.Fatal("pinned box got nothing")
	}
	if _, _, err := s.Submit("claude", []Spec{{Script: "x", Box: "nope"}}); err == nil {
		t.Fatal("pin to unknown box accepted")
	}
}

func TestPollWakesOnSubmit(t *testing.T) {
	s := sched()
	s.Register(Box{Name: "a", Agent: "claude", Slots: 1})
	got := make(chan int)
	go func() {
		a, _, _ := s.Poll(context.Background(), "claude", "a", nil, 5*time.Second)
		got <- len(a)
	}()
	time.Sleep(30 * time.Millisecond)
	s.Submit("claude", []Spec{{Script: "x"}})
	select {
	case n := <-got:
		if n != 1 {
			t.Fatal(n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("poll did not wake")
	}
}

func TestOfflineBoxRequeuesWithRetries(t *testing.T) {
	s := sched()
	now := time.Now()
	s.Now = func() time.Time { return now }
	s.Register(Box{Name: "a", Agent: "claude"})
	s.Register(Box{Name: "b", Agent: "claude"})
	job, _, _ := s.Submit("claude", []Spec{{Script: "x", Retries: 1}, {Script: "y"}})
	s.Poll(context.Background(), "claude", "a", nil, 0) // takes x
	s.Poll(context.Background(), "claude", "b", nil, 0) // takes y
	now = now.Add(OfflineAfter + time.Second)
	s.Poll(context.Background(), "claude", "b", nil, 0) // b is alive but no longer reports y: lost
	tasks, _ := s.Job(context.Background(), "claude", job, 0)
	if tasks[0].State != Running || tasks[0].Box != "b" || tasks[0].Attempts != 2 {
		t.Fatalf("x should be retried on b: %+v", tasks[0])
	}
	if tasks[1].State != Failed {
		t.Fatalf("y has no retries and should fail: %+v", tasks[1])
	}
}

func TestCancelKillsOnBox(t *testing.T) {
	s := sched()
	s.Register(Box{Name: "a", Agent: "claude"})
	job, _, _ := s.Submit("claude", []Spec{{Script: "sleep 100"}})
	got, _, _ := s.Poll(context.Background(), "claude", "a", nil, 0)
	if n := s.Cancel("codex", job); n != 0 {
		t.Fatal("other agent cancelled")
	}
	if n := s.Cancel("claude", job); n != 1 {
		t.Fatal(n)
	}
	_, kill, _ := s.Poll(context.Background(), "claude", "a", []string{got[0].ID}, 0)
	if len(kill) != 1 || kill[0] != got[0].ID {
		t.Fatalf("kill %v", kill)
	}
	s.Complete("claude", "a", Result{ID: got[0].ID, ExitCode: 137})
	tasks, _ := s.Job(context.Background(), "claude", job, 0)
	if tasks[0].State != Cancelled {
		t.Fatalf("%+v", tasks[0])
	}
}
