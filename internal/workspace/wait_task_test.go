package workspace

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/tasks"
)

func TestWaitSeesTaskFinish(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	w, err := Open(t.TempDir(), "https://x.example", []string{"claude", "codex"}, []byte("0123456789abcdef0123456789abcdef"), log)
	if err != nil {
		t.Fatal(err)
	}
	w.Wire() // up.go calls Wire a second time
	me := Caller{Agent: "claude", Thread: "writer"}
	other := Caller{Agent: "codex", Thread: "reviewer"}
	tk, err := w.Delegate(me, "codex", "t", "b", "p", nil)
	if err != nil {
		t.Fatal(err)
	}
	r0, _ := w.Wait(context.Background(), me, nil, 0, 100*time.Millisecond)
	if _, err := w.UpdateTask(other, tk.ID, tasks.Accepted, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.UpdateTask(other, tk.ID, tasks.Done, "ok", nil); err != nil {
		t.Fatal(err)
	}
	r, _ := w.Wait(context.Background(), me, []string{"task:" + tk.ID}, r0.Cursor, time.Second)
	if len(r.Events) == 0 {
		t.Fatalf("no task events; r0=%+v r=%+v", r0, r)
	}
}
