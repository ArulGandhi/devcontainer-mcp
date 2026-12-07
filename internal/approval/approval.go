// Package approval holds requests that wait for the owner to say yes: an MCP client asking to connect
// as an agent, a box asking to join, a browser asking to be signed in. Each request has a short code
// the owner compares on both screens before approving from the terminal or a signed-in browser.
package approval

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

type Kind string

const (
	Client  Kind = "client"  // an MCP client wants a token for an agent
	Box     Kind = "box"     // a machine wants to join as an agent's box
	Browser Kind = "browser" // a browser wants to become an owner session
)

type State string

const (
	Pending  State = "pending"
	Approved State = "approved"
	Denied   State = "denied"
	Expired  State = "expired"
)

const DefaultTTL = 10 * time.Minute

// Request is a snapshot of one request.
type Request struct {
	ID      string    `json:"id"`
	Code    string    `json:"code"`
	Kind    Kind      `json:"kind"`
	Agent   string    `json:"agent,omitempty"`
	What    string    `json:"what"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
	State   State     `json:"state"`
}

func (r Request) String() string {
	s := fmt.Sprintf("%s  %s: %s", r.Code, r.Kind, r.What)
	if r.Agent != "" {
		s += " (as " + r.Agent + ")"
	}
	return s
}

type entry struct {
	Request
	done chan struct{}
}

type Approvals struct {
	mu   sync.Mutex
	reqs map[string]*entry
	subs map[chan Request]struct{}
	ttl  time.Duration
	Now  func() time.Time
}

func New(ttl time.Duration) *Approvals {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Approvals{reqs: map[string]*entry{}, subs: map[chan Request]struct{}{}, ttl: ttl, Now: time.Now}
}

const maxPending = 50

// Open creates a pending request and tells every subscriber about it.
func (a *Approvals) Open(kind Kind, agent, what string) (Request, error) {
	id, err := randomString("abcdefghijklmnopqrstuvwxyz0123456789", 24)
	if err != nil {
		return Request{}, err
	}
	a.mu.Lock()
	now := a.Now()
	a.pruneLocked(now)
	n := 0
	for _, e := range a.reqs {
		if e.State == Pending {
			n++
		}
	}
	if n >= maxPending {
		a.mu.Unlock()
		return Request{}, errors.New("too many requests are waiting for approval")
	}
	var code string
	for {
		// No 0/O, 1/I/L: the code is read off one screen and typed or compared on another.
		c, err := randomString("ABCDEFGHJKMNPQRSTUVWXYZ23456789", 8)
		if err != nil {
			a.mu.Unlock()
			return Request{}, err
		}
		code = c[:4] + "-" + c[4:]
		if a.byCodeLocked(code) == nil {
			break
		}
	}
	e := &entry{Request: Request{ID: id, Code: code, Kind: kind, Agent: agent, What: what, Created: now, Expires: now.Add(a.ttl), State: Pending}, done: make(chan struct{})}
	a.reqs[id] = e
	snap := e.Request
	subs := make([]chan Request, 0, len(a.subs))
	for ch := range a.subs {
		subs = append(subs, ch)
	}
	a.mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- snap:
		default:
		}
	}
	return snap, nil
}

// NormalizeCode accepts what a person types: any case, with or without the dash or spaces.
func NormalizeCode(code string) string {
	c := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
	if len(c) != 8 {
		return c
	}
	return c[:4] + "-" + c[4:]
}

func (a *Approvals) byCodeLocked(code string) *entry {
	for _, e := range a.reqs {
		if e.Code == code {
			return e
		}
	}
	return nil
}

// Decide approves or denies the pending request with this code. agent, when not empty, overrides the agent
// the request asked for (the owner may assign a box to a different agent).
func (a *Approvals) Decide(code string, approve bool, agent string) (Request, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(a.Now())
	e := a.byCodeLocked(NormalizeCode(code))
	if e == nil || e.State != Pending {
		return Request{}, fmt.Errorf("no pending request with code %s", NormalizeCode(code))
	}
	if approve {
		e.State = Approved
		if agent != "" {
			e.Agent = agent
		}
	} else {
		e.State = Denied
	}
	close(e.done)
	return e.Request, nil
}

// Get returns the request by ID; an unknown ID reports Expired.
func (a *Approvals) Get(id string) Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(a.Now())
	e, ok := a.reqs[id]
	if !ok {
		return Request{ID: id, State: Expired}
	}
	return e.Request
}

// Consume returns an approved request and forgets it, so one approval is used once.
func (a *Approvals) Consume(id string) (Request, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.reqs[id]
	if !ok || e.State != Approved {
		return Request{}, false
	}
	delete(a.reqs, id)
	return e.Request, true
}

// Wait blocks until the request is decided, expires, or ctx ends, then returns its state.
func (a *Approvals) Wait(ctx context.Context, id string) Request {
	a.mu.Lock()
	e, ok := a.reqs[id]
	a.mu.Unlock()
	if !ok {
		return Request{ID: id, State: Expired}
	}
	t := time.NewTimer(time.Until(e.Expires))
	defer t.Stop()
	select {
	case <-e.done:
	case <-t.C:
	case <-ctx.Done():
	}
	return a.Get(id)
}

// Pending lists waiting requests, oldest first.
func (a *Approvals) Pending() []Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(a.Now())
	var out []Request
	for _, e := range a.reqs {
		if e.State == Pending {
			out = append(out, e.Request)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

// Subscribe returns a channel that receives each new request. Slow readers miss requests rather than block.
func (a *Approvals) Subscribe() (<-chan Request, func()) {
	ch := make(chan Request, 16)
	a.mu.Lock()
	a.subs[ch] = struct{}{}
	a.mu.Unlock()
	return ch, func() {
		a.mu.Lock()
		delete(a.subs, ch)
		a.mu.Unlock()
	}
}

// pruneLocked marks pending requests past their expiry and drops decided ones an hour later.
func (a *Approvals) pruneLocked(now time.Time) {
	for id, e := range a.reqs {
		if e.State == Pending && !now.Before(e.Expires) {
			e.State = Expired
			close(e.done)
		}
		if e.State != Pending && now.Sub(e.Expires) > time.Hour {
			delete(a.reqs, id)
		}
	}
}

func randomString(alphabet string, n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, n)
	for i, v := range b {
		out[i] = alphabet[int(v)%len(alphabet)] // tiny modulo bias is fine for codes compared by eye
	}
	return string(out), nil
}
