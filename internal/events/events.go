// Package events is the instance's event stream: messages, file changes, task and job updates, compute runs.
// Agents watch it with one long poll (wait), the way a person watches a log: give a cursor, get what is new.
package events

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Event is one thing that happened. To lists the agents it concerns; empty means every agent.
type Event struct {
	Seq  int64     `json:"seq"`
	At   time.Time `json:"at"`
	Kind string    `json:"kind"` // message, file, task, job, compute
	Key  string    `json:"key"`  // message id, file path, task/job/run id
	To   []string  `json:"to,omitempty"`
	Data any       `json:"data,omitempty"`
}

// For reports whether the event concerns agent.
func (e Event) For(agent string) bool { return len(e.To) == 0 || slices.Contains(e.To, agent) }

const keep = 4000

type Hub struct {
	mu     sync.Mutex
	seq    int64
	ring   []Event
	notify chan struct{}
	now    func() time.Time
}

func New() *Hub { return &Hub{notify: make(chan struct{}), now: time.Now} }

// Publish records an event and wakes every waiter.
func (h *Hub) Publish(kind, key string, to []string, data any) Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	e := Event{Seq: h.seq, At: h.now().UTC(), Kind: kind, Key: key, To: to, Data: data}
	h.ring = append(h.ring, e)
	if len(h.ring) > keep {
		h.ring = slices.Clone(h.ring[len(h.ring)-keep:])
	}
	close(h.notify)
	h.notify = make(chan struct{})
	return e
}

// Cursor is the newest sequence number; events after it are new.
func (h *Hub) Cursor() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seq
}

// Since returns events after cursor that match, oldest first.
func (h *Hub) Since(cursor int64, match func(Event) bool) []Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Event
	for _, e := range h.ring {
		if e.Seq > cursor && match(e) {
			out = append(out, e)
		}
	}
	return out
}

// Wait blocks until an event after cursor matches, timeout passes, or ctx ends. It returns the matching
// events and the cursor to pass next time (which skips the non-matching ones it saw).
func (h *Hub) Wait(ctx context.Context, cursor int64, match func(Event) bool, timeout time.Duration) ([]Event, int64) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		ch := h.notify
		top := h.seq
		h.mu.Unlock()
		if cursor > top {
			cursor = top // the instance restarted; the counter began again
		}
		if got := h.Since(cursor, match); len(got) > 0 {
			return got, got[len(got)-1].Seq
		}
		select {
		case <-ch:
		case <-deadline.C:
			return nil, top
		case <-ctx.Done():
			return nil, top
		}
	}
}
