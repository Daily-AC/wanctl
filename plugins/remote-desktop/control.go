package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

type Mode string

const (
	ViewOnly Mode = "view-only"
	Human    Mode = "human"
	AI       Mode = "ai"
)

type Cause string

const (
	Escape        Cause = "escape"
	PhysicalInput Cause = "physical_input"
	Disconnected  Cause = "disconnected"
	Stopped       Cause = "stopped"
	Expired       Cause = "expired"
	Transfer      Cause = "handoff"
)

var (
	errDenied  = errors.New("input_denied")
	errBusy    = errors.New("writer_busy")
	errStopped = errors.New("desktop_stopped")
)

// The binding is an opaque, authenticated per-open reference. The real
// device/session/peer fingerprint tuple stays in the user helper. Neither a
// wire message nor a DataChannel label can supply a Lease or an approval.
type Lease struct {
	binding string
	Mode    Mode
	Epoch   uint64
	Expires time.Time
	ctx     context.Context
	cancel  context.CancelFunc
	stop    func() bool
}

type Approval struct {
	binding       string
	mode          Mode
	observedEpoch uint64
	expires       time.Time
}

type Control interface {
	TryAcquire(context.Context, *Approval) (*Lease, error)
	Handoff(context.Context, *Lease, *Approval) (*Lease, error)
	Revoke(Cause)
}

// Quiesce releases pressed buttons and keys, drains pending actions and
// invalidates old frame/element references. Errors permanently fence input.
type Quiesce func(context.Context, *Lease, Cause) error

type Arbiter struct {
	mu                         sync.Mutex
	epoch, seq                 uint64
	current                    *Lease
	pending                    *Approval
	observed, draining, failed bool
	inFlight                   chan struct{}
	drained                    chan struct{}
	cause                      Cause
	quiesce                    Quiesce
	armed                      func() bool
	changed                    chan struct{}
}

var _ Control = (*Arbiter)(nil)

func newControl(quiesce Quiesce) *Arbiter {
	return &Arbiter{quiesce: quiesce, failed: quiesce == nil, changed: make(chan struct{}, 1)}
}

func (a *Arbiter) notify() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

type Status struct {
	Mode  Mode   `json:"mode"`
	Epoch uint64 `json:"epoch"`
	Ready bool   `json:"ready"`
	Cause Cause  `json:"reason,omitempty"`
}

func (a *Arbiter) status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := Status{Mode: ViewOnly, Epoch: a.epoch, Cause: a.cause}
	if a.valid(a.current) {
		s.Mode = a.current.Mode
		s.Ready = a.observed
	}
	return s
}

// Only the trusted side of an already approved control open may call this.
// Prompt epoch is sampled before consent. A stop invalidates even a decision
// that was still waiting for its response.
func (a *Arbiter) approve(binding string, mode Mode, promptEpoch uint64, until time.Time) (*Approval, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if binding == "" || mode != Human && mode != AI || a.failed || a.draining ||
		promptEpoch != a.epoch || time.Until(until) <= 0 || time.Until(until) > time.Minute {
		return nil, errDenied
	}
	a.pending = &Approval{binding, mode, promptEpoch, until}
	return a.pending, nil
}

func (a *Arbiter) consume(ctx context.Context, approval *Approval) bool {
	if a.failed || a.draining || approval == nil || a.pending != approval ||
		a.epoch != approval.observedEpoch || ctx.Err() != nil || !time.Now().Before(approval.expires) {
		return false
	}
	a.pending = nil
	return true
}

func (a *Arbiter) TryAcquire(ctx context.Context, approval *Approval) (*Lease, error) {
	if !a.mu.TryLock() {
		return nil, errBusy
	}
	defer a.mu.Unlock()
	if a.draining || a.current != nil {
		return nil, errBusy
	}
	if !a.consume(ctx, approval) {
		return nil, errDenied
	}
	return a.issue(ctx, approval)
}

func (a *Arbiter) issue(ctx context.Context, approval *Approval) (*Lease, error) {
	if a.failed || a.armed != nil && !a.armed() || ctx.Err() != nil || !time.Now().Before(approval.expires) {
		return nil, errStopped
	}
	a.epoch++
	leaseCtx, cancel := context.WithDeadline(ctx, approval.expires)
	deadline, _ := leaseCtx.Deadline()
	l := &Lease{binding: approval.binding, Mode: approval.mode, Epoch: a.epoch, Expires: deadline, ctx: leaseCtx, cancel: cancel}
	a.current, a.seq, a.observed, a.cause = l, 0, false, ""
	l.stop = context.AfterFunc(leaseCtx, func() {
		cause := Disconnected
		if errors.Is(leaseCtx.Err(), context.DeadlineExceeded) {
			cause = Expired
		}
		a.revoke(cause, l)
	})
	a.notify()
	return l, nil
}

func (a *Arbiter) valid(l *Lease) bool {
	return l != nil && a.current == l && (a.armed == nil || a.armed()) && !a.failed && !a.draining && l.ctx.Err() == nil && time.Now().Before(l.Expires)
}

// The publisher supplies a new frame after takeover. A message claiming to
// have seen a frame is never sufficient.
func (a *Arbiter) observedFrame(l *Lease) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.valid(l) && !a.observed {
		a.observed = true
		a.notify()
	}
}

type Input struct {
	Type  string `json:"type"`
	Epoch uint64 `json:"epoch"`
	Seq   uint64 `json:"seq"`
	Code  string `json:"code,omitempty"`
	// Explicit zero denotes the upper-left edge or primary button.
	X      *float64 `json:"x,omitempty"`
	Y      *float64 `json:"y,omitempty"`
	Button *int     `json:"button,omitempty"`
}

type Apply func(context.Context, *Lease, Input) error

// No work queue. An uncertain apply consumes its sequence, and revoke can
// cancel it without waiting on a mutex held by the capture/input adapter.
func (a *Arbiter) Dispatch(l *Lease, e Input, apply Apply) error {
	a.mu.Lock()
	if !a.valid(l) || !a.observed || apply == nil || l.Epoch != e.Epoch || e.Seq == 0 || e.Seq != a.seq+1 {
		a.mu.Unlock()
		return errDenied
	}
	if a.inFlight != nil {
		a.mu.Unlock()
		return errBusy
	}
	done := make(chan struct{})
	a.inFlight, a.seq = done, e.Seq
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.inFlight = nil
		close(done)
		a.mu.Unlock()
	}()
	if err := l.ctx.Err(); err != nil {
		return err
	}
	return apply(l.ctx, l, e)
}

func (a *Arbiter) Handoff(ctx context.Context, old *Lease, approval *Approval) (*Lease, error) {
	if !a.mu.TryLock() {
		return nil, errBusy
	}
	if !a.valid(old) || !a.consume(ctx, approval) {
		a.mu.Unlock()
		return nil, errDenied
	}
	epoch, done := a.fence(Transfer)
	a.mu.Unlock()
	err := a.drain(old, Transfer, done)
	a.mu.Lock()
	defer a.mu.Unlock()
	close(a.drained)
	a.draining = false
	a.failed = a.failed || err != nil
	if a.epoch != epoch {
		return nil, errStopped
	}
	return a.issue(ctx, approval)
}

func (a *Arbiter) Revoke(cause Cause) { a.revoke(cause, nil) }

func (a *Arbiter) revoke(cause Cause, expected *Lease) {
	a.mu.Lock()
	old := a.current
	if expected != nil && expected != old {
		a.mu.Unlock()
		return
	}
	_, done := a.fence(cause)
	a.mu.Unlock()
	if old == nil {
		return
	}
	err := a.drain(old, cause, done)
	a.mu.Lock()
	close(a.drained)
	a.draining = false
	a.failed = a.failed || err != nil
	a.mu.Unlock()
}

func (a *Arbiter) fence(cause Cause) (uint64, <-chan struct{}) {
	a.epoch++
	a.pending, a.observed, a.cause = nil, false, cause
	if l := a.current; l != nil {
		a.current = nil
		a.draining = true
		a.drained = make(chan struct{})
		l.stop()
		l.cancel()
	}
	a.notify()
	return a.epoch, a.inFlight
}

// A deadline watcher and a transport callback can fence the same writer.
// The second caller must join the first before acknowledging a clean FIN.
func (a *Arbiter) join() error {
	a.mu.Lock()
	done := a.drained
	a.mu.Unlock()
	if done != nil {
		<-done
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failed {
		return errStopped
	}
	return nil
}

func (a *Arbiter) drain(l *Lease, cause Cause, done <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := a.quiesce(ctx, l, cause); err != nil {
		return err
	}
	return ctx.Err()
}
