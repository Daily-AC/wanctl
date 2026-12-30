package pluginhost

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Desktop is the user-session adapter contract. Signaling or viewing alone
// never grants input. All legacy, OpenCU and human inputs go through the same
// arbiter in the user helper for a device and active desktop.
type Desktop interface {
	Signal(context.Context, Stream, VerifiedGrant) error
	Input(context.Context, Lease, InputEvent) error
	Stop(Cause)
}

type Control interface {
	TryAcquire(context.Context, Principal, Mode) (Lease, error)
	Handoff(context.Context, Lease, Principal, Approval) (Lease, error)
	Revoke(Cause)
}

type Cause string

const (
	PhysicalInput Cause = "physical_input"
	Escape        Cause = "escape"
	Disconnected  Cause = "disconnected"
	Expired       Cause = "expired"
	Transfer      Cause = "handoff"
	Stopped       Cause = "stopped"
)

type Mode string

const (
	AI    Mode = "ai"
	Human Mode = "human"
)

var ErrStopped = errors.New("desktop_stopped")

type Principal struct{ Device, Session, HolderFP string }

type Lease struct {
	Principal
	Mode    Mode
	Epoch   uint64
	Expires time.Time
	done    <-chan struct{}
}

func (l Lease) Done() <-chan struct{} { return l.done }

type InputEvent struct {
	Epoch, Seq uint64
	Data       []byte
}

// Approval is local, single-use, and tied to the epoch the person approved.
// No JSON field, policy bypass, or remembered decision can construct one.
type Approval struct{ decision *decision }

type decision struct {
	principal Principal
	mode      Mode
	epoch     uint64
	expires   time.Time
}

// Quiesce must flush queued actions, release pressed keys and buttons, and
// invalidate screenshots and element indices. Failure leaves input stopped.
type Quiesce func(context.Context, Lease, Cause) error

type Arbiter struct {
	now                        func() time.Time
	cooldown                   time.Time
	mu                         sync.Mutex
	device, session            string
	ttl                        time.Duration
	quiesce                    Quiesce
	epoch                      uint64
	active                     Lease
	ctx                        context.Context
	cancel                     context.CancelFunc
	stopWatch                  func() bool
	pending                    Approval
	stopping, failed, observed bool
	seq                        uint64
	inFlight                   chan struct{}
	actionCancel               context.CancelFunc
	resumeRequired             bool
}

var _ Control = (*Arbiter)(nil)

func NewControl(device, session string, ttl time.Duration, stop Quiesce) *Arbiter {
	return &Arbiter{now: time.Now, device: device, session: session, ttl: min(ttl, maxGrant), quiesce: stop,
		failed: device == "" || session == "" || ttl <= 0 || stop == nil}
}

// Epoch is read by the trusted local UI before showing a consent prompt.
func (a *Arbiter) Epoch() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.epoch
}

// Approve is called only for a fresh, explicit local human decision. A prompt
// displayed before a stop or handoff cannot authorize the new generation.
func (a *Arbiter) Approve(p Principal, mode Mode, promptEpoch uint64) (Approval, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failed || a.stopping || a.epoch != promptEpoch || p.Device != a.device || p.Session != a.session ||
		p.HolderFP == "" || mode != AI && mode != Human {
		return Approval{}, ErrDenied
	}
	a.pending = Approval{&decision{p, mode, promptEpoch, time.Now().Add(30 * time.Second)}}
	return a.pending, nil
}

func (a *Arbiter) TryAcquire(ctx context.Context, p Principal, mode Mode) (Lease, error) {
	if !a.mu.TryLock() {
		return Lease{}, ErrBusy
	}
	defer a.mu.Unlock()
	if a.failed {
		return Lease{}, ErrStopped
	}
	if a.stopping || a.active.done != nil || a.inFlight != nil {
		return Lease{}, ErrBusy
	}
	d := a.pending.decision
	if d == nil || d.principal != p || d.mode != mode || d.epoch != a.epoch {
		return Lease{}, ErrDenied
	}
	return a.issueLocked(ctx, d)
}

func (a *Arbiter) issueLocked(ctx context.Context, d *decision) (Lease, error) {
	a.pending = Approval{}
	if ctx.Err() != nil || !time.Now().Before(d.expires) || a.epoch >= 1<<53-1 {
		return Lease{}, ErrDenied
	}
	a.epoch++
	a.ctx, a.cancel = context.WithTimeout(ctx, a.ttl)
	expires, _ := a.ctx.Deadline()
	l := Lease{d.principal, d.mode, a.epoch, expires, a.ctx.Done()}
	a.active = l
	a.observed = false
	a.seq = 0
	leaseCtx := a.ctx
	a.stopWatch = context.AfterFunc(leaseCtx, func() {
		reason := Disconnected
		if errors.Is(leaseCtx.Err(), context.DeadlineExceeded) {
			reason = Expired
		}
		a.revoke(reason, l.Epoch)
	})
	return l, nil
}

func (a *Arbiter) validLocked(l Lease) bool {
	return l.done != nil && l == a.active && !a.failed && !a.stopping && a.ctx.Err() == nil && time.Now().Before(l.Expires)
}

// Observed records a fresh observation by the trusted desktop adapter, after
// the current epoch was issued. The preceding holder's frame is insufficient.
func (a *Arbiter) Observed(l Lease) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.validLocked(l) {
		return ErrDenied
	}
	a.observed = true
	return nil
}

// Dispatch serializes physical injection without queuing. Revocation cancels
// the in-flight action before quiescing the adapter. A failed action consumes
// its sequence number to prevent replay after an uncertain outcome.
func (a *Arbiter) Dispatch(ctx context.Context, l Lease, e InputEvent, apply func(context.Context, Lease, InputEvent) error) error {
	a.mu.Lock()
	if !a.validLocked(l) || !a.observed || e.Epoch != l.Epoch || e.Seq == 0 || e.Seq != a.seq+1 || apply == nil || ctx.Err() != nil {
		a.mu.Unlock()
		return ErrDenied
	}
	if a.inFlight != nil {
		a.mu.Unlock()
		return ErrBusy
	}
	done := make(chan struct{})
	a.inFlight = done
	a.seq = e.Seq
	action, cancel := context.WithCancel(a.ctx)
	stop := context.AfterFunc(ctx, cancel)
	a.mu.Unlock()
	defer func() {
		stop()
		cancel()
		a.mu.Lock()
		a.inFlight = nil
		close(done)
		a.mu.Unlock()
	}()
	if err := action.Err(); err != nil {
		return err
	}
	return apply(action, l, e)
}

func (a *Arbiter) Handoff(ctx context.Context, old Lease, p Principal, approval Approval) (Lease, error) {
	if !a.mu.TryLock() {
		return Lease{}, ErrBusy
	}
	d := approval.decision
	if !a.validLocked(old) || d == nil || a.pending != approval || d.principal != p || d.epoch != a.epoch ||
		!time.Now().Before(d.expires) || ctx.Err() != nil {
		a.mu.Unlock()
		return Lease{}, ErrDenied
	}
	return a.transferLocked(ctx, old, d)
}

func (a *Arbiter) transferLocked(ctx context.Context, old Lease, d *decision) (Lease, error) {
	marker, wait := a.stopLocked()
	a.mu.Unlock()
	err := a.drain(old, Transfer, wait)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopping = false
	if err != nil {
		a.failed = true
		return Lease{}, ErrStopped
	}
	// Physical events and Esc advance the epoch even during cleanup.
	if a.epoch != marker || a.failed {
		return Lease{}, ErrStopped
	}
	return a.issueLocked(ctx, d)
}

// Revoke is unconditional, including for an idle device or pending transfer.
// A disconnect never restores a previous holder.
func (a *Arbiter) Revoke(cause Cause) { a.revoke(cause, 0) }

func (a *Arbiter) revoke(cause Cause, expected uint64) {
	a.mu.Lock()
	old := a.active
	if expected != 0 && expected != old.Epoch {
		a.mu.Unlock()
		return
	}
	if cause == PhysicalInput {
		a.cooldown = a.now().Add(2 * time.Second)
	}
	alreadyStopping := a.stopping
	_, wait := a.stopLocked()
	a.mu.Unlock()
	if alreadyStopping || old.done == nil && wait == nil {
		return
	}
	a.finishRevoke(old, cause, wait)
}

func (a *Arbiter) finishRevoke(old Lease, cause Cause, wait <-chan struct{}) {
	a.completeRevoke(a.drain(old, cause, wait))
}

func (a *Arbiter) completeRevoke(err error) {
	a.mu.Lock()
	a.stopping = false
	a.failed = a.failed || err != nil
	a.mu.Unlock()
}

func (a *Arbiter) stopLocked() (uint64, <-chan struct{}) {
	a.epoch++
	a.pending = Approval{}
	a.observed = false
	if a.actionCancel != nil {
		a.stopping = true
		a.actionCancel()
		a.resumeRequired = true
	}
	if a.active.done != nil {
		a.stopping = true
		a.active = Lease{}
		a.stopWatch()
		a.cancel()
	}
	return a.epoch, a.inFlight
}

func (a *Arbiter) drain(old Lease, cause Cause, wait <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := a.quiesce(ctx, old, cause); err != nil {
		return err
	}
	return ctx.Err()
}
