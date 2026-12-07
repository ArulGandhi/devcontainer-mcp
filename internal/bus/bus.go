// Package bus is the mailbox between agents, their threads and the owner. An MCP server cannot start a turn
// in a client, so a waiting agent calls Wait, which returns as soon as mail arrives.
//
// Addresses are "agent" or "agent/thread" (one conversation of that agent, e.g. "claude/report"). Mail to a
// bare agent reaches each of its threads; mail to a thread reaches only that thread. Every address keeps its
// own read cursor, so reading is not destructive and history stays. Messages survive restarts (bus.jsonl).
package bus

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/events"
)

// Msg is one message. Seq increases across the whole bus.
type Msg struct {
	Seq   int64     `json:"seq"`
	From  string    `json:"from"`
	To    string    `json:"to"`
	Text  string    `json:"text"`
	Files []string  `json:"files,omitempty"` // store paths that go with the message
	Task  string    `json:"task,omitempty"`  // task id, for task notices
	At    time.Time `json:"at"`
}

const (
	MaxText  = 64 << 10
	maxFiles = 50
	keep     = 5000 // messages kept in memory and in bus.jsonl after compaction
)

var threadName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// Split parses an address into agent and thread ("" for a bare agent).
func Split(addr string) (agent, thread string) {
	agent, thread, _ = strings.Cut(addr, "/")
	return
}

// ValidThread reports whether t can name a thread.
func ValidThread(t string) bool { return threadName.MatchString(t) }

type Bus struct {
	mu      sync.Mutex
	agents  []string
	msgs    []Msg
	seq     int64
	cursors map[string]int64
	notify  map[string]chan struct{} // per agent
	file    *os.File
	dir     string
	ev      *events.Hub
	now     func() time.Time
}

// Open loads dir/bus.jsonl and dir/bus-cursors.json. dir "" keeps everything in memory. ev may be nil.
func Open(dir string, agents []string, ev *events.Hub) (*Bus, error) {
	if len(agents) < 2 {
		return nil, errors.New("a bus needs at least two agents")
	}
	b := &Bus{agents: slices.Clone(agents), cursors: map[string]int64{}, notify: map[string]chan struct{}{}, dir: dir, ev: ev, now: time.Now}
	for _, a := range agents {
		if _, dup := b.notify[a]; dup || a == "" || strings.Contains(a, "/") {
			return nil, fmt.Errorf("agent name %q is empty, repeated or has a /", a)
		}
		b.notify[a] = make(chan struct{})
	}
	if dir == "" {
		return b, nil
	}
	path := filepath.Join(dir, "bus.jsonl")
	if f, err := os.Open(path); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 128<<10), 1<<20)
		for sc.Scan() {
			var m Msg
			if json.Unmarshal(sc.Bytes(), &m) == nil && m.Seq > b.seq {
				b.msgs = append(b.msgs, m)
				b.seq = m.Seq
			}
		}
		f.Close()
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "bus-cursors.json")); err == nil {
		_ = json.Unmarshal(raw, &b.cursors)
	}
	// Compact: rewrite with only the last keep messages.
	if len(b.msgs) > keep {
		b.msgs = slices.Clone(b.msgs[len(b.msgs)-keep:])
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriter(f)
	for _, m := range b.msgs {
		line, _ := json.Marshal(m)
		w.Write(append(line, '\n'))
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	f.Close()
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	b.file, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	return b, err
}

func (b *Bus) Agents() []string { return slices.Clone(b.agents) }

func (b *Bus) known(agent string) bool { _, ok := b.notify[agent]; return ok }

// Check validates an address.
func (b *Bus) Check(addr string) error {
	a, t := Split(addr)
	if !b.known(a) {
		return fmt.Errorf("unknown agent %q; agents are %v", a, b.agents)
	}
	if strings.Contains(addr, "/") && !ValidThread(t) {
		return fmt.Errorf("thread %q: lower-case letters, digits, . _ -, up to 32", t)
	}
	return nil
}

// Send delivers text from an address to an agent, a thread, or "all" (every other agent).
func (b *Bus) Send(from, to, text string, files []string, task string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.Check(from); err != nil {
		return nil, fmt.Errorf("sender: %w", err)
	}
	if text == "" || len(text) > MaxText {
		return nil, fmt.Errorf("message must be 1 to %d bytes", MaxText)
	}
	if len(files) > maxFiles {
		return nil, fmt.Errorf("at most %d files per message", maxFiles)
	}
	fromAgent, _ := Split(from)
	var targets []string
	switch {
	case to == "all" || to == "":
		for _, a := range b.agents {
			if a != fromAgent {
				targets = append(targets, a)
			}
		}
	case to == from:
		return nil, errors.New("cannot send to yourself")
	default:
		if err := b.Check(to); err != nil {
			return nil, err
		}
		targets = []string{to}
	}
	for _, t := range targets {
		b.seq++
		m := Msg{Seq: b.seq, From: from, To: t, Text: text, Files: files, Task: task, At: b.now().UTC()}
		b.msgs = append(b.msgs, m)
		if b.file != nil {
			line, _ := json.Marshal(m)
			if _, err := b.file.Write(append(line, '\n')); err != nil {
				return nil, fmt.Errorf("save message: %w", err)
			}
		}
		agent, _ := Split(t)
		close(b.notify[agent])
		b.notify[agent] = make(chan struct{})
		if b.ev != nil {
			b.ev.Publish("message", fmt.Sprint(m.Seq), []string{agent}, m)
		}
	}
	if len(b.msgs) > 2*keep {
		b.msgs = slices.Clone(b.msgs[len(b.msgs)-keep:])
	}
	return targets, nil
}

// For reports whether m is mail for addr.
func For(m Msg, addr string) bool {
	agent, _ := Split(addr)
	return m.To == addr || m.To == agent
}

func (b *Bus) cursorLocked(addr string) int64 {
	if c, ok := b.cursors[addr]; ok {
		return c
	}
	// A new thread starts where its agent's main inbox is, so it doesn't replay old mail.
	agent, _ := Split(addr)
	return max(b.cursors[agent], b.cursors[agent+"/main"])
}

func (b *Bus) unreadLocked(addr string) []Msg {
	c := b.cursorLocked(addr)
	var out []Msg
	for _, m := range b.msgs {
		if m.Seq > c && For(m, addr) {
			out = append(out, m)
		}
	}
	return out
}

// Unread returns addr's unread mail without marking it read.
func (b *Bus) Unread(addr string) []Msg {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unreadLocked(addr)
}

// Take returns addr's unread mail and marks it read.
func (b *Bus) Take(addr string) []Msg {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.unreadLocked(addr)
	if len(out) > 0 {
		b.cursors[addr] = out[len(out)-1].Seq
		b.saveCursorsLocked()
	}
	return out
}

func (b *Bus) saveCursorsLocked() {
	if b.dir == "" {
		return
	}
	raw, _ := json.Marshal(b.cursors)
	tmp := filepath.Join(b.dir, "bus-cursors.json.tmp")
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(b.dir, "bus-cursors.json"))
	}
}

// Pending reports unread counts per agent (mail to the bare agent or any of its threads not yet read by
// its main inbox), for dashboards.
func (b *Bus) Pending() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]int{}
	for _, a := range b.agents {
		c := b.cursorLocked(a)
		for _, m := range b.msgs {
			if ag, _ := Split(m.To); ag == a && m.Seq > c {
				out[a]++
			}
		}
	}
	return out
}

// Wait returns addr's unread mail (marking it read), blocking up to timeout while there is none.
func (b *Bus) Wait(ctx context.Context, addr string, timeout time.Duration) ([]Msg, error) {
	agent, _ := Split(addr)
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		b.mu.Lock()
		ch, ok := b.notify[agent]
		n := len(b.unreadLocked(addr))
		b.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("unknown agent %q", agent)
		}
		if n > 0 {
			return b.Take(addr), nil
		}
		select {
		case <-ch:
		case <-t.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// History returns up to n recent messages, oldest first. With agent set, only those its addresses sent or received.
func (b *Bus) History(agent string, n int) []Msg {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Msg
	for i := len(b.msgs) - 1; i >= 0 && len(out) < n; i-- {
		m := b.msgs[i]
		fa, _ := Split(m.From)
		ta, _ := Split(m.To)
		if agent == "" || fa == agent || ta == agent {
			out = append(out, m)
		}
	}
	slices.Reverse(out)
	return out
}
