// Package boxes is the instance side of remote compute. A box is a podman container on some machine that
// joined with a device code and now dials out to the instance for work, so it needs no open port.
// Each box belongs to one agent, and a machine may host several boxes.
// The agent hands out shell tasks; the scheduler gives each to a free box of that agent and collects the result.
package boxes

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"
)

type TaskState string

const (
	Queued    TaskState = "queued"
	Running   TaskState = "running"
	Done      TaskState = "done"   // ran to completion; see ExitCode
	Failed    TaskState = "failed" // could not run: box lost, timed out, out of retries
	Cancelled TaskState = "cancelled"
)

const (
	MaxScript      = 256 << 10
	MaxOutput      = 1 << 20
	DefaultTimeout = 30 * time.Minute
	MaxTimeout     = 24 * time.Hour
	OfflineAfter   = 75 * time.Second
	maxTasks       = 10000
)

// Spec is one task as the agent asks for it.
type Spec struct {
	Script  string            `json:"script"`
	Box     string            `json:"box,omitempty"` // empty: any free box of the agent
	Env     map[string]string `json:"env,omitempty"`
	Timeout float64           `json:"timeout_seconds,omitempty"`
	Retries int               `json:"retries,omitempty"` // extra attempts when the box is lost
	Label   string            `json:"label,omitempty"`
}

// Task is a spec plus its life so far.
type Task struct {
	ID       string            `json:"id"`
	Job      string            `json:"job"`
	Agent    string            `json:"-"`
	Label    string            `json:"label,omitempty"`
	Script   string            `json:"-"`
	Env      map[string]string `json:"-"`
	Pin      string            `json:"pinned_box,omitempty"`
	Timeout  time.Duration     `json:"-"`
	Retries  int               `json:"-"`
	State    TaskState         `json:"state"`
	Box      string            `json:"box,omitempty"`
	Attempts int               `json:"attempts"`
	ExitCode int               `json:"exit_code"`
	Stdout   string            `json:"stdout"`
	Stderr   string            `json:"stderr"`
	Error    string            `json:"error,omitempty"`
	Queued   time.Time         `json:"queued_at"`
	Started  time.Time         `json:"started_at,omitzero"`
	Finished time.Time         `json:"finished_at,omitzero"`
}

func (t *Task) final() bool { return t.State == Done || t.State == Failed || t.State == Cancelled }

// Box is a joined box as the scheduler sees it.
type Box struct {
	Name     string    `json:"name"`
	Agent    string    `json:"agent"`
	Host     string    `json:"host,omitempty"`
	Slots    int       `json:"slots"`
	CPUs     int       `json:"cpus,omitempty"`
	MemoryMB int       `json:"memory_mb,omitempty"`
	LastSeen time.Time `json:"last_seen,omitzero"`
	Online   bool      `json:"online"`
	Running  []string  `json:"running"`
}

// Assignment is what a box receives to run.
type Assignment struct {
	ID      string            `json:"id"`
	Script  string            `json:"script"`
	Env     map[string]string `json:"env,omitempty"`
	Timeout float64           `json:"timeout_seconds"`
}

type boxState struct {
	Box
	wake chan struct{}
}

type Scheduler struct {
	mu     sync.Mutex
	boxes  map[string]*boxState // key agent/name
	tasks  map[string]*Task
	order  []string // task IDs in queue order
	change chan struct{}
	log    *slog.Logger
	Now    func() time.Time
}

func NewScheduler(log *slog.Logger) *Scheduler {
	return &Scheduler{boxes: map[string]*boxState{}, tasks: map[string]*Task{}, change: make(chan struct{}), log: log, Now: time.Now}
}

func key(agent, name string) string { return agent + "/" + name }

// broadcastLocked wakes everyone waiting on any change: boxes polling for work and agents waiting for results.
func (s *Scheduler) broadcastLocked() {
	close(s.change)
	s.change = make(chan struct{})
}

// Register makes a box known (on join, and again on every poll from a restarted instance).
func (s *Scheduler) Register(b Box) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(b.Agent, b.Name)
	if old, ok := s.boxes[k]; ok {
		old.Host, old.Slots, old.CPUs, old.MemoryMB = b.Host, max(b.Slots, 1), b.CPUs, b.MemoryMB
		return
	}
	b.Slots = max(b.Slots, 1)
	s.boxes[k] = &boxState{Box: b}
}

// Forget drops a box; its running tasks are treated as lost.
func (s *Scheduler) Forget(agent, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.boxes[key(agent, name)]; ok {
		s.loseLocked(b, "box removed")
		delete(s.boxes, key(agent, name))
		s.broadcastLocked()
	}
}

// Boxes lists the agent's boxes.
func (s *Scheduler) Boxes(agent string) []Box {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	var out []Box
	for _, b := range s.boxes {
		if b.Agent == agent || agent == "" {
			c := b.Box
			c.Running = append([]string{}, b.Running...)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Agent+out[i].Name < out[j].Agent+out[j].Name })
	return out
}

func newID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// Submit queues the specs as one job and returns the job ID and task IDs in spec order.
func (s *Scheduler) Submit(agent string, specs []Spec) (string, []string, error) {
	if len(specs) == 0 {
		return "", nil, errors.New("no tasks")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	if len(s.tasks)+len(specs) > maxTasks {
		return "", nil, fmt.Errorf("too many tasks are held (%d); wait for some to finish", len(s.tasks))
	}
	for i, sp := range specs {
		switch {
		case sp.Script == "" || len(sp.Script) > MaxScript:
			return "", nil, fmt.Errorf("task %d: script must be 1 to %d bytes", i, MaxScript)
		case sp.Timeout < 0 || time.Duration(sp.Timeout*float64(time.Second)) > MaxTimeout:
			return "", nil, fmt.Errorf("task %d: timeout_seconds must be at most %d", i, int(MaxTimeout.Seconds()))
		case sp.Retries < 0 || sp.Retries > 10:
			return "", nil, fmt.Errorf("task %d: retries must be 0 to 10", i)
		case sp.Box != "":
			if _, ok := s.boxes[key(agent, sp.Box)]; !ok {
				return "", nil, fmt.Errorf("task %d: you have no box named %q", i, sp.Box)
			}
		}
	}
	job := newID("j")
	now := s.Now()
	ids := make([]string, len(specs))
	for i, sp := range specs {
		timeout := DefaultTimeout
		if sp.Timeout > 0 {
			timeout = time.Duration(sp.Timeout * float64(time.Second))
		}
		t := &Task{ID: newID("t"), Job: job, Agent: agent, Label: sp.Label, Script: sp.Script, Env: sp.Env, Pin: sp.Box,
			Timeout: timeout, Retries: sp.Retries, State: Queued, Queued: now}
		s.tasks[t.ID] = t
		s.order = append(s.order, t.ID)
		ids[i] = t.ID
	}
	s.log.Info("job submitted", "agent", agent, "job", job, "tasks", len(specs))
	s.broadcastLocked()
	return job, ids, nil
}

// Job returns the tasks of a job in submission order. Waiting up to wait for all of them to finish.
func (s *Scheduler) Job(ctx context.Context, agent, job string, wait time.Duration) ([]Task, error) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		s.sweepLocked()
		var out []Task
		finished := true
		for _, id := range s.order {
			t := s.tasks[id]
			if t.Job == job && t.Agent == agent {
				out = append(out, *t)
				finished = finished && t.final()
			}
		}
		ch := s.change
		s.mu.Unlock()
		if out == nil {
			return nil, fmt.Errorf("no job %q", job)
		}
		if finished || wait <= 0 {
			return out, nil
		}
		select {
		case <-ch:
		case <-deadline.C:
			return out, nil
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(10 * time.Second): // re-check boxes that went silent
		}
	}
}

// Jobs lists the agent's job IDs with counts by state.
func (s *Scheduler) Jobs(agent string) map[string]map[TaskState]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]map[TaskState]int{}
	for _, id := range s.order {
		t := s.tasks[id]
		if t.Agent != agent {
			continue
		}
		if out[t.Job] == nil {
			out[t.Job] = map[TaskState]int{}
		}
		out[t.Job][t.State]++
	}
	return out
}

// Cancel stops a job's or a single task's unfinished tasks. Running ones are killed on their box.
func (s *Scheduler) Cancel(agent, id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	now := s.Now()
	for _, t := range s.tasks {
		if t.Agent == agent && (t.Job == id || t.ID == id) && !t.final() {
			t.State, t.Error, t.Finished = Cancelled, "cancelled", now
			n++
		}
	}
	if n > 0 {
		s.broadcastLocked()
	}
	return n
}

// Poll is a box asking for work. It reports which tasks it still runs, and gets new assignments plus
// the IDs it must kill. It blocks up to wait when there is nothing to say.
func (s *Scheduler) Poll(ctx context.Context, agent, name string, running []string, wait time.Duration) ([]Assignment, []string, error) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		b, ok := s.boxes[key(agent, name)]
		if !ok {
			s.mu.Unlock()
			return nil, nil, errors.New("unknown box")
		}
		s.sweepLocked()
		b.LastSeen, b.Online = s.Now(), true
		kill := s.reconcileLocked(b, running)
		assigned := s.assignLocked(b)
		ch := s.change
		s.mu.Unlock()
		if len(assigned) > 0 || len(kill) > 0 || wait <= 0 {
			return assigned, kill, nil
		}
		select {
		case <-ch:
		case <-deadline.C:
			return nil, nil, nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// reconcileLocked compares what the box says it runs with what the scheduler thinks. Tasks the box dropped
// (it restarted) are lost; tasks it runs that are no longer wanted are to be killed.
func (s *Scheduler) reconcileLocked(b *boxState, reported []string) []string {
	var kill []string
	for _, id := range reported {
		t, ok := s.tasks[id]
		if !ok || t.Box != b.Name || t.State != Running {
			kill = append(kill, id)
		}
	}
	var still []string
	for _, id := range b.Running {
		t := s.tasks[id]
		switch {
		case t == nil || t.final():
		case !slices.Contains(reported, id) && s.Now().Sub(t.Started) > 5*time.Second:
			s.requeueLocked(t, "box restarted while running it")
		default:
			still = append(still, id)
		}
	}
	b.Running = still
	return kill
}

func (s *Scheduler) assignLocked(b *boxState) []Assignment {
	var out []Assignment
	now := s.Now()
	for _, id := range s.order {
		if len(b.Running) >= b.Slots {
			break
		}
		t := s.tasks[id]
		if t.State != Queued || t.Agent != b.Agent || t.Pin != "" && t.Pin != b.Name {
			continue
		}
		t.State, t.Box, t.Started = Running, b.Name, now
		t.Attempts++
		b.Running = append(b.Running, t.ID)
		out = append(out, Assignment{ID: t.ID, Script: t.Script, Env: t.Env, Timeout: t.Timeout.Seconds()})
	}
	if len(out) > 0 {
		s.broadcastLocked()
	}
	return out
}

func (s *Scheduler) requeueLocked(t *Task, why string) {
	if t.Attempts > t.Retries {
		t.State, t.Error, t.Finished = Failed, why, s.Now()
	} else {
		t.State, t.Box, t.Error = Queued, "", why
	}
	s.broadcastLocked()
}

func (s *Scheduler) loseLocked(b *boxState, why string) {
	for _, id := range b.Running {
		if t := s.tasks[id]; t != nil && !t.final() {
			s.requeueLocked(t, why)
		}
	}
	b.Running = nil
}

// sweepLocked marks silent boxes offline and gives their tasks to others.
func (s *Scheduler) sweepLocked() {
	now := s.Now()
	for _, b := range s.boxes {
		if b.Online && now.Sub(b.LastSeen) > OfflineAfter {
			b.Online = false
			s.log.Warn("box offline", "agent", b.Agent, "box", b.Name, "running", len(b.Running))
			s.loseLocked(b, "box "+b.Name+" went offline")
		}
	}
}

// Sweep runs sweepLocked every few seconds until ctx ends.
func (s *Scheduler) Sweep(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.mu.Lock()
			s.sweepLocked()
			s.mu.Unlock()
		}
	}
}

// Result is what a box reports for a finished task.
type Result struct {
	ID       string `json:"id"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error,omitempty"` // set when the task could not run or timed out
}

func (s *Scheduler) Complete(agent, name string, r Result) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[r.ID]
	if !ok || t.Agent != agent || t.Box != name {
		return errors.New("no such task on this box")
	}
	if b, ok := s.boxes[key(agent, name)]; ok {
		b.Running = slices.DeleteFunc(b.Running, func(id string) bool { return id == r.ID })
	}
	if t.final() {
		s.broadcastLocked()
		return nil // cancelled meanwhile: keep that
	}
	t.ExitCode, t.Stdout, t.Stderr, t.Error, t.Finished = r.ExitCode, clip(r.Stdout), clip(r.Stderr), r.Error, s.Now()
	t.State = Done
	if r.Error != "" {
		t.State = Failed
	}
	s.log.Info("task finished", "agent", agent, "box", name, "task", t.ID, "state", t.State, "exit_code", r.ExitCode)
	s.broadcastLocked()
	return nil
}

func clip(s string) string {
	if len(s) > MaxOutput {
		return s[:MaxOutput] + "\n[truncated]"
	}
	return s
}

// pruneLocked forgets finished tasks after an hour so memory stays bounded.
func (s *Scheduler) pruneLocked() {
	now := s.Now()
	kept := s.order[:0]
	for _, id := range s.order {
		t := s.tasks[id]
		if t.final() && now.Sub(t.Finished) > time.Hour {
			delete(s.tasks, id)
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}
