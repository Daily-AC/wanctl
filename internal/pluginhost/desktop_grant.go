package pluginhost

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DesktopTTL is shorter than the extension maximum. A handoff always needs
// a fresh stream, local decision and nonce.
const DesktopTTL = 55 * time.Second

func DesktopNonce(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// DesktopIntent interprets an untrusted request, never a grant. An epoch,
// input capability or other resource supplied by a peer is invalid.
func (r OpenRequest) DesktopIntent() (string, bool) {
	if r.Plugin != "remote-desktop" || !DesktopNonce(r.RequestID) || r.Forward != (Forward{}) ||
		r.desktop != nil || !time.Now().Before(r.Deadline) || time.Until(r.Deadline) > DesktopTTL {
		return "", false
	}
	switch {
	case r.Method == "view" && (r.Resource == "synthetic" || r.Resource == "display"):
		return "view", true
	case r.Method == "control" && (r.Resource == "synthetic/human" || r.Resource == "display/human"):
		return "human", true
	case r.Method == "control" && (r.Resource == "synthetic/ai" || r.Resource == "display/ai"):
		return "ai", true
	default:
		return "", false
	}
}

// A binding is local to one pending stream. It is never encoded in the
// extension envelope. Only its resolved resource reaches the child.
type desktopBinding struct {
	child           *process
	physicalCleanup chan error
	arbiter         *Arbiter
	peer            Peer
	wire            OpenRequest
	lease           Lease
	ctx             context.Context
	done            chan struct{}
	once            sync.Once
	admitted        atomic.Bool
	released        bool
	cancel          context.CancelFunc
	detach          func() bool
	draining        *time.Timer
}

// BindDesktop may be called only after a fresh, device-local decision.
// promptEpoch is the value observed by the helper before showing the prompt.
func (a *Arbiter) BindDesktop(ctx context.Context, p Peer, r OpenRequest, promptEpoch uint64) (OpenRequest, error) {
	return a.bindDesktop(ctx, p, r, promptEpoch, nil)
}

func (a *Arbiter) bindDesktop(ctx context.Context, p Peer, r OpenRequest, promptEpoch uint64, child *process) (OpenRequest, error) {
	intent, ok := r.DesktopIntent()
	if r.IsDisplay() != (child != nil) || child != nil && child.display != r.Method {
		return OpenRequest{}, ErrDenied
	}
	if child != nil {
		select {
		case <-child.done:
			return OpenRequest{}, ErrDenied
		default:
		}
		if intent != "view" && a.CoolingDown() {
			return OpenRequest{}, ErrCooldown
		}
	}
	if !ok || ctx.Err() != nil || r.streamID == 0 || p.device != a.device || p.session == "" || p.fingerprint == "" {
		return OpenRequest{}, ErrDenied
	}
	b := &desktopBinding{child: child, arbiter: a, peer: p, wire: r, ctx: ctx}
	if intent == "view" {
		a.mu.Lock()
		valid := !a.failed && !a.stopping && a.epoch == promptEpoch
		a.mu.Unlock()
		if !valid {
			return OpenRequest{}, ErrDenied
		}
	} else {
		principal := Principal{Device: a.device, Session: a.session, HolderFP: p.fingerprint}
		approval, err := a.Approve(principal, Mode(intent), promptEpoch)
		if err != nil {
			return OpenRequest{}, err
		}
		l, err := a.claim(ctx, approval)
		if err != nil {
			return OpenRequest{}, err
		}
		a.mu.Lock()
		if !a.validLocked(l) || a.inFlight != nil {
			a.mu.Unlock()
			a.revoke(Stopped, l.Epoch)
			return OpenRequest{}, ErrDenied
		}
		// The signed child is the sole desktop writer. A takeover cancels
		// its context, then drains this fence before issuing another epoch.
		b.ctx, b.cancel = context.WithCancel(ctx)
		b.detach = context.AfterFunc(a.ctx, b.cancel)
		b.lease, b.done = l, make(chan struct{})
		a.inFlight = b.done
		a.resumeRequired = true
		a.mu.Unlock()
		r.Resource += "/" + strconv.FormatUint(l.Epoch, 10)
	}
	r.desktop = b
	return r, nil
}

func (r OpenRequest) DesktopAuthorized(p Peer) bool {
	b := r.desktop
	if b == nil || b.peer != p || b.ctx.Err() != nil {
		return false
	}
	expected := b.wire
	expected.desktop = b
	a := b.arbiter
	a.mu.Lock()
	defer a.mu.Unlock()
	if b.released || a.failed {
		return false
	}
	if b.lease.done != nil {
		// The signed child can downgrade once to a bounded cleanup-only
		// state. The write lease is already cancelled in this state.
		live := b.draining == nil && a.validLocked(b.lease)
		draining := b.draining != nil && a.stopping && a.epoch == b.lease.Epoch+1
		if (!live && !draining) || a.inFlight != b.done {
			return false
		}
		expected.Resource += "/" + strconv.FormatUint(b.lease.Epoch, 10)
	}
	return r == expected
}

// inputStopped is a one-way notification from the signed child after
// its DataChannel emergency stop. It contains no input and cannot be sent
// over the network mux. Advance the lease epoch now, even if the viewer
// never sends stop/FIN. Permit only a short drain before killing the child.
func (b *desktopBinding) inputStopped() bool { return b.stopInput("") }
func (b *desktopBinding) stopInput(reason Cause) bool {
	if b == nil || b.done == nil || reason != "" && (reason != PhysicalInput || b.child == nil) {
		return false
	}
	a := b.arbiter
	a.mu.Lock()
	defer a.mu.Unlock()
	if b.released || b.draining != nil || !a.validLocked(b.lease) || a.inFlight != b.done || !b.detach() {
		return false
	}
	a.stopLocked()
	if reason == PhysicalInput {
		a.cooldown = a.now().Add(2 * time.Second)
		b.physicalCleanup = make(chan error, 1)
		go func() { b.physicalCleanup <- a.drain(b.lease, PhysicalInput, nil) }()
	}
	b.draining = time.AfterFunc(time.Second, b.cancel)
	return true
}

// ReleaseDesktop joins quiescence on an orderly shutdown. A stale release
// (including a late return from a preempted child) cannot stop a new writer.
func (r OpenRequest) ReleaseDesktop() error {
	b := r.desktop
	if b == nil {
		return ErrDenied
	}
	b.once.Do(func() {
		var childErr error
		if b.child != nil {
			childErr = b.child.Close()
		}
		a := b.arbiter
		a.mu.Lock()
		// Publish uncertainty before waking a takeover waiting on b.done.
		// Neither a subsequent quiesce nor a late FIN can clear this fence.
		a.failed = a.failed || childErr != nil
		b.released = true
		draining := b.draining != nil
		if draining {
			b.draining.Stop()
		}
		if b.done != nil {
			b.detach()
			b.cancel()
			if a.inFlight == b.done {
				a.inFlight = nil
			}
			close(b.done)
		}
		a.mu.Unlock()
		if b.physicalCleanup != nil {
			// The physical interrupt started quiescence immediately. Join that
			// exact result outside the arbiter lock before acknowledging FIN.
			a.completeRevoke(<-b.physicalCleanup)
		} else if draining {
			a.finishRevoke(b.lease, Escape, nil)
		} else if b.done != nil {
			a.revoke(Stopped, b.lease.Epoch)
		}
	})
	a := b.arbiter
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failed || b.done != nil && (a.stopping || a.epoch != b.lease.Epoch+1) {
		return ErrStopped
	}
	return nil
}

// Only a locally approved human can interrupt an AI writer or a legacy
// batch. No simultaneous acquisition, automatic retry or queued transfer.
func (a *Arbiter) claim(ctx context.Context, approval Approval) (Lease, error) {
	a.mu.Lock()
	d := approval.decision
	if d == nil || a.pending != approval || a.epoch != d.epoch || a.failed || a.stopping || ctx.Err() != nil {
		a.mu.Unlock()
		return Lease{}, ErrDenied
	}
	if a.active.done == nil && a.inFlight == nil {
		defer a.mu.Unlock()
		return a.issueLocked(ctx, d)
	}
	if d.mode != Human || a.active.done != nil && !a.validLocked(a.active) || a.active.Mode == Human {
		a.pending = Approval{}
		a.mu.Unlock()
		return Lease{}, ErrBusy
	}
	return a.transferLocked(ctx, a.active, d)
}

// Controls reports a reservation even on systems without native act support.
// The dispatch boundary can distinguish writer contention from a missing backend.
func (a *Arbiter) Controls() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopping || a.failed || a.active.done != nil
}

// BeginAction reserves the same writer slot for one native legacy/OpenCU
// call. The synthetic AI lease never grants native access, even to its own
// controller. Existing native policy and observation checks still apply.
func (a *Arbiter) BeginAction(ctx context.Context, epoch uint64, fresh bool) (context.Context, func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failed || a.stopping || ctx.Err() != nil || a.epoch != epoch {
		return nil, nil, ErrStopped
	}
	if a.now().Before(a.cooldown) {
		return nil, nil, ErrCooldown
	}
	if a.active.done != nil || a.inFlight != nil {
		return nil, nil, ErrBusy
	}
	if a.resumeRequired && !fresh {
		return nil, nil, ErrDenied
	}
	a.resumeRequired = false
	action, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	a.inFlight, a.actionCancel = done, cancel
	return action, sync.OnceFunc(func() {
		cancel()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.inFlight, a.actionCancel = nil, nil
		close(done)
	}), nil
}

const PhysicalCooldown Code = "physical_cooldown"

var ErrCooldown = errors.New(string(PhysicalCooldown))

func (r OpenRequest) IsDisplay() bool {
	return r.Resource == "display" || strings.HasPrefix(r.Resource, "display/")
}

func (a *Arbiter) CoolingDown() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.now().Before(a.cooldown)
}

// Discovery only. A successful probe is never reusable as a grant.
func DisplayAvailable(ctx context.Context, host Host) bool {
	h, ok := host.(*userHost)
	if !ok || !h.opts.EnableDisplay || disabled() {
		return false
	}
	p, err := h.start(ctx, "remote-desktop", "view", "probe")
	if err != nil {
		return false
	}
	p.Close()
	return true
}

// BindDisplay negotiates with the exact signed child used for this open.
// No caller-supplied capabilities, cached probe or prior process can arm it.
func (a *Arbiter) BindDisplay(ctx context.Context, host Host, p Peer, r OpenRequest, epoch uint64) (OpenRequest, error) {
	h, ok := host.(*userHost)
	intent, valid := r.DesktopIntent()
	if !ok || !h.opts.EnableDisplay || disabled() || !valid || !r.IsDisplay() || r.streamID == 0 || p.device != a.device || p.session == "" || p.fingerprint == "" {
		return OpenRequest{}, ErrDenied
	}
	if intent != "view" && a.CoolingDown() {
		return OpenRequest{}, ErrCooldown
	}
	child, err := h.start(ctx, r.Plugin, r.Method, r.Method)
	if err != nil {
		return OpenRequest{}, ErrDenied
	}
	bound, err := a.bindDesktop(ctx, p, r, epoch, child)
	if err != nil {
		child.Close()
	}
	return bound, err
}
