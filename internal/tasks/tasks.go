// Package tasks is delegation between agents: one agent (or thread) hands another a piece of work with a
// brief and files, the other accepts it and finishes it with a note and result files. State survives restarts.
package tasks

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type State string

const (
	StateOpen State = "open"
	Accepted  State = "accepted"
	Done      State = "done"
	Failed    State = "failed"
	Dropped   State = "dropped" // withdrawn by the one who asked
)

type Task struct {
	ID       string    `json:"id"`
	From     string    `json:"from"` // address that delegated
	To       string    `json:"to"`   // agent or agent/thread it was given to
	Taker    string    `json:"taker,omitempty"`
	Title    string    `json:"title"`
	Brief    string    `json:"brief"`
	Project  string    `json:"project,omitempty"`
	Files    []string  `json:"files,omitempty"`
	State    State     `json:"state"`
	Note     string    `json:"note,omitempty"`
	Results  []string  `json:"results,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	Finished time.Time `json:"finished,omitzero"`
}

// Terminal reports whether nothing more will happen to the task.
func (t Task) Terminal() bool { return t.State == Done || t.State == Failed || t.State == Dropped }

type Book struct {
	mu    sync.Mutex
	path  string
	tasks map[string]*Task
	now   func() time.Time
	// OnChange is called (outside the lock) after every change.
	OnChange func(Task)
}

// Open loads path ("" keeps tasks in memory).
func Open(path string) (*Book, error) {
	b := &Book{path: path, tasks: map[string]*Task{}, now: time.Now}
	if path == "" {
		return b, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	var list []*Task
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, t := range list {
		b.tasks[t.ID] = t
	}
	return b, nil
}

func (b *Book) saveLocked() error {
	if b.path == "" {
		return nil
	}
	// Keep every open task and the newest 500 finished ones.
	list := make([]*Task, 0, len(b.tasks))
	for _, t := range b.tasks {
		list = append(list, t)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Created.Before(list[j].Created) })
	var done int
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Terminal() {
			if done++; done > 500 {
				delete(b.tasks, list[i].ID)
				list = append(list[:i], list[i+1:]...)
			}
		}
	}
	raw, _ := json.MarshalIndent(list, "", " ")
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.path)
}

func newID() string {
	var r [4]byte
	_, _ = rand.Read(r[:])
	return fmt.Sprintf("T-%x", r)
}

func agentOf(addr string) string { a, _, _ := strings.Cut(addr, "/"); return a }

// Create records a new open task.
func (b *Book) Create(from, to, title, brief, project string, files []string) (Task, error) {
	title, brief = strings.TrimSpace(title), strings.TrimSpace(brief)
	switch {
	case title == "" || len(title) > 200:
		return Task{}, errors.New("title must be 1 to 200 characters")
	case len(brief) > 32<<10:
		return Task{}, errors.New("brief is longer than 32 KB")
	case agentOf(from) == agentOf(to):
		return Task{}, errors.New("delegate to another agent (use a message for your own threads)")
	}
	b.mu.Lock()
	now := b.now().UTC()
	t := &Task{ID: newID(), From: from, To: to, Title: title, Brief: brief, Project: project, Files: files,
		State: StateOpen, Created: now, Updated: now}
	b.tasks[t.ID] = t
	err := b.saveLocked()
	out := *t
	b.mu.Unlock()
	if err == nil && b.OnChange != nil {
		b.OnChange(out)
	}
	return out, err
}

// Get returns a task if agent is on either side of it.
func (b *Book) Get(agent, id string) (Task, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.tasks[strings.TrimSpace(id)]
	if !ok || (agentOf(t.From) != agent && agentOf(t.To) != agent) {
		return Task{}, fmt.Errorf("no task %q", id)
	}
	return *t, nil
}

// List returns the agent's tasks, both given and received, newest first. all=false hides finished ones
// older than a day.
func (b *Book) List(agent string, all bool) []Task {
	b.mu.Lock()
	defer b.mu.Unlock()
	cutoff := b.now().Add(-24 * time.Hour)
	out := []Task{}
	for _, t := range b.tasks {
		if agentOf(t.From) != agent && agentOf(t.To) != agent {
			continue
		}
		if !all && t.Terminal() && t.Updated.Before(cutoff) {
			continue
		}
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// Update moves a task along. The receiver accepts, finishes or fails it; the sender may drop it.
func (b *Book) Update(by, id string, to State, note string, results []string) (Task, error) {
	b.mu.Lock()
	t, ok := b.tasks[strings.TrimSpace(id)]
	if !ok {
		b.mu.Unlock()
		return Task{}, fmt.Errorf("no task %q", id)
	}
	me := agentOf(by)
	receiver, sender := agentOf(t.To) == me, agentOf(t.From) == me
	var err error
	switch {
	case !receiver && !sender:
		err = fmt.Errorf("no task %q", id)
	case t.Terminal():
		err = fmt.Errorf("task %s is already %s", t.ID, t.State)
	case to == Dropped && !sender:
		err = errors.New("only the agent that delegated a task can drop it")
	case (to == Accepted || to == Done || to == Failed) && !receiver:
		err = fmt.Errorf("task %s was given to %s", t.ID, t.To)
	case to == Accepted && t.State != StateOpen:
		err = fmt.Errorf("task %s is %s", t.ID, t.State)
	}
	if err != nil {
		b.mu.Unlock()
		return Task{}, err
	}
	now := b.now().UTC()
	t.State, t.Updated = to, now
	if to == Accepted || t.Taker == "" && receiver {
		t.Taker = by
	}
	if note != "" {
		t.Note = note
	}
	t.Results = append(t.Results, results...)
	if t.Terminal() {
		t.Finished = now
	}
	err = b.saveLocked()
	out := *t
	b.mu.Unlock()
	if err == nil && b.OnChange != nil {
		b.OnChange(out)
	}
	return out, err
}
