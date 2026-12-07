// Package bus is the mailbox between agents. An MCP server cannot start a turn in a client,
// so an agent that is blocked on another calls Wait, which returns as soon as mail arrives.
package bus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Msg is one message. Seq increases across the whole bus, so a reader can tell order and gaps.
type Msg struct {
	Seq  int64     `json:"seq"`
	From string    `json:"from"`
	To   string    `json:"to"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

const (
	MaxText     = 64 << 10
	maxPending  = 1000
	historySize = 500
)

type Bus struct {
	mu     sync.Mutex
	agents []string
	box    map[string][]Msg
	notify map[string]chan struct{}
	seq    int64
	recent []Msg // the last historySize messages, for dashboards and history()
	now    func() time.Time
}

func New(agents []string) (*Bus, error) {
	if len(agents) < 2 {
		return nil, errors.New("a bus needs at least two agents")
	}
	b := &Bus{agents: slices.Clone(agents), box: map[string][]Msg{}, notify: map[string]chan struct{}{}, now: time.Now}
	for _, a := range agents {
		if _, dup := b.notify[a]; dup || a == "" {
			return nil, fmt.Errorf("agent name %q is empty or repeated", a)
		}
		b.notify[a] = make(chan struct{})
	}
	return b, nil
}

func (b *Bus) Agents() []string { return slices.Clone(b.agents) }

// Send delivers text from one agent to another, or to every other agent when to is "all".
func (b *Bus) Send(from, to, text string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.notify[from]; !ok {
		return nil, fmt.Errorf("unknown sender %q", from)
	}
	if text == "" || len(text) > MaxText {
		return nil, fmt.Errorf("message must be 1 to %d bytes", MaxText)
	}
	var targets []string
	switch {
	case to == "all":
		for _, a := range b.agents {
			if a != from {
				targets = append(targets, a)
			}
		}
	case to == from:
		return nil, errors.New("cannot send to yourself")
	default:
		if _, ok := b.notify[to]; !ok {
			return nil, fmt.Errorf("unknown agent %q; agents are %v", to, b.agents)
		}
		targets = []string{to}
	}
	for _, t := range targets {
		if len(b.box[t]) >= maxPending {
			return nil, fmt.Errorf("%s has %d unread messages; wait for them to catch up", t, maxPending)
		}
	}
	for _, t := range targets {
		b.seq++
		m := Msg{Seq: b.seq, From: from, To: t, Text: text, At: b.now().UTC()}
		b.box[t] = append(b.box[t], m)
		b.recent = append(b.recent, m)
		if len(b.recent) > historySize {
			b.recent = b.recent[len(b.recent)-historySize:]
		}
		close(b.notify[t])
		b.notify[t] = make(chan struct{})
	}
	return targets, nil
}

// Take drains and returns the agent's unread messages.
func (b *Bus) Take(me string) []Msg {
	b.mu.Lock()
	defer b.mu.Unlock()
	msgs := b.box[me]
	delete(b.box, me)
	return msgs
}

// Pending reports how many unread messages each agent has.
func (b *Bus) Pending() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]int{}
	for _, a := range b.agents {
		out[a] = len(b.box[a])
	}
	return out
}

// Wait returns the agent's unread messages, blocking up to timeout (or until ctx ends) while there are none.
// An empty result means nothing arrived in time.
func (b *Bus) Wait(ctx context.Context, me string, timeout time.Duration) ([]Msg, error) {
	b.mu.Lock()
	ch, ok := b.notify[me]
	n := len(b.box[me])
	b.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown agent %q", me)
	}
	if n == 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.Take(me), nil
}

// History returns up to n recent messages, oldest first. With agent set, only those it sent or received.
func (b *Bus) History(agent string, n int) []Msg {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Msg
	for i := len(b.recent) - 1; i >= 0 && len(out) < n; i-- {
		m := b.recent[i]
		if agent == "" || m.From == agent || m.To == agent {
			out = append(out, m)
		}
	}
	slices.Reverse(out)
	return out
}
