package pluginhost

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	bot    = Principal{"lab", "console", "ai-fp"}
	person = Principal{"lab", "console", "user-fp"}
)

func stopped(context.Context, Lease, Cause) error      { return nil }
func applied(context.Context, Lease, InputEvent) error { return nil }

func acquire(t *testing.T, a *Arbiter, ctx context.Context, p Principal, m Mode) Lease {
	t.Helper()
	if _, err := a.Approve(p, m, a.Epoch()); err != nil {
		t.Fatal(err)
	}
	l, err := a.TryAcquire(ctx, p, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Observed(l); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestControlExclusiveAndSequenceBound(t *testing.T) {
	a := NewControl("lab", "console", time.Minute, stopped)
	defer a.Revoke(Stopped)
	if _, err := a.TryAcquire(t.Context(), bot, AI); !errors.Is(err, ErrDenied) {
		t.Fatal("input granted without consent")
	}
	for _, p := range []Principal{{"other", "console", "ai"}, {"lab", "other", "ai"}, {"lab", "console", ""}} {
		if _, err := a.Approve(p, AI, a.Epoch()); !errors.Is(err, ErrDenied) {
			t.Fatal("wrong principal")
		}
	}
	if _, err := a.Approve(bot, AI, a.Epoch()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	winners := make(chan Lease, 20)
	for range 20 {
		wg.Go(func() {
			l, err := a.TryAcquire(t.Context(), bot, AI)
			if err == nil {
				winners <- l
			} else if !errors.Is(err, ErrBusy) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("writers: %d", len(winners))
	}
	l := <-winners
	if _, err := a.TryAcquire(t.Context(), person, Human); !errors.Is(err, ErrBusy) {
		t.Fatal("competing writer queued")
	}
	e := InputEvent{Epoch: l.Epoch, Seq: 1}
	if err := a.Dispatch(t.Context(), l, e, applied); !errors.Is(err, ErrDenied) {
		t.Fatal("input before observation")
	}
	if err := a.Observed(l); err != nil {
		t.Fatal(err)
	}
	fake := l
	fake.HolderFP = "other"
	if a.Dispatch(t.Context(), fake, e, applied) == nil {
		t.Fatal("accepted forged holder")
	}
	if err := a.Dispatch(t.Context(), l, e, applied); err != nil {
		t.Fatal(err)
	}
	if a.Dispatch(t.Context(), l, e, applied) == nil {
		t.Fatal("replayed seq")
	}
	e.Seq = 3
	if a.Dispatch(t.Context(), l, e, applied) == nil {
		t.Fatal("accepted sequence gap")
	}
	e.Seq = 2
	fail := func(context.Context, Lease, InputEvent) error { return ErrUnknown }
	if err := a.Dispatch(t.Context(), l, e, fail); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	if a.Dispatch(t.Context(), l, e, applied) == nil {
		t.Fatal("replayed failed input")
	}
}

func TestHandoffDrainsBeforeIssuingAndNeverRestores(t *testing.T) {
	var finished, cleared atomic.Bool
	reasons := make(chan Cause, 4)
	a := NewControl("lab", "console", time.Minute, func(ctx context.Context, old Lease, why Cause) error {
		if !finished.Load() {
			t.Error("cleanup before action stopped")
		}
		select {
		case <-old.Done():
		default:
			t.Error("old lease not cancelled")
		}
		cleared.Store(true)
		reasons <- why
		return nil
	})
	defer a.Revoke(Stopped)
	first := acquire(t, a, t.Context(), bot, AI)
	started := make(chan struct{})
	go func() {
		_ = a.Dispatch(t.Context(), first, InputEvent{Epoch: first.Epoch, Seq: 1}, func(ctx context.Context, _ Lease, _ InputEvent) error {
			close(started)
			<-ctx.Done()
			finished.Store(true)
			return ctx.Err()
		})
	}()
	<-started
	if err := a.Dispatch(t.Context(), first, InputEvent{Epoch: first.Epoch, Seq: 2}, applied); !errors.Is(err, ErrBusy) {
		t.Fatal("second input queued")
	}
	approval, err := a.Approve(person, Human, first.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Handoff(t.Context(), first, person, Approval{}); !errors.Is(err, ErrDenied) {
		t.Fatal("handoff without consent")
	}
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	second, err := a.Handoff(ctx, first, person, approval)
	if err != nil || second.Mode != Human || second.Epoch <= first.Epoch || !cleared.Load() {
		t.Fatalf("handoff: %+v %v", second, err)
	}
	if why := <-reasons; why != Transfer {
		t.Fatal(why)
	}
	if a.Observed(first) == nil {
		t.Fatal("stale observation accepted")
	}
	if a.Dispatch(t.Context(), second, InputEvent{Epoch: second.Epoch, Seq: 1}, applied) == nil {
		t.Fatal("old frame accepted")
	}
	if err := a.Observed(second); err != nil {
		t.Fatal(err)
	}
	if a.Dispatch(t.Context(), second, InputEvent{Epoch: first.Epoch, Seq: 1}, applied) == nil {
		t.Fatal("old event accepted")
	}
	if err := a.Dispatch(t.Context(), second, InputEvent{Epoch: second.Epoch, Seq: 1}, applied); err != nil {
		t.Fatal(err)
	}
	disconnect()
	select {
	case why := <-reasons:
		if why != Disconnected {
			t.Fatal(why)
		}
	case <-time.After(time.Second):
		t.Fatal("disconnect did not quiesce")
	}
	if a.Observed(first) == nil || a.Observed(second) == nil {
		t.Fatal("writer survived disconnect")
	}
	if _, err := a.TryAcquire(t.Context(), bot, AI); err == nil {
		t.Fatal("AI automatically resumed")
	}
	if _, err := a.Handoff(t.Context(), second, bot, approval); err == nil {
		t.Fatal("replayed approval")
	}
}

func TestPhysicalInputAndEscapeOverrideHandoff(t *testing.T) {
	for _, why := range []Cause{PhysicalInput, Escape} {
		t.Run(string(why), func(t *testing.T) {
			started, finish := make(chan struct{}), make(chan struct{})
			a := NewControl("lab", "console", time.Minute, func(ctx context.Context, l Lease, c Cause) error {
				if c == Transfer {
					close(started)
					<-finish
				}
				return nil
			})
			defer a.Revoke(Stopped)
			old := acquire(t, a, t.Context(), bot, AI)
			auth, err := a.Approve(person, Human, old.Epoch)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := a.Handoff(t.Context(), old, person, auth); done <- err }()
			<-started
			if _, err := a.TryAcquire(t.Context(), bot, AI); !errors.Is(err, ErrBusy) {
				t.Fatal("input granted during handoff")
			}
			a.Revoke(why)
			close(finish)
			if err := <-done; !errors.Is(err, ErrStopped) {
				t.Fatal("physical input did not abort handoff")
			}
			if _, err := a.Approve(bot, AI, old.Epoch); !errors.Is(err, ErrDenied) {
				t.Fatal("accepted late approval")
			}
			if _, err := a.TryAcquire(t.Context(), person, Human); err == nil {
				t.Fatal("pending approval survived stop")
			}
			fresh := acquire(t, a, t.Context(), bot, AI)
			a.Revoke(why)
			select {
			case <-fresh.Done():
			default:
				t.Fatal("lease survived manual stop")
			}
			if err := a.Dispatch(t.Context(), fresh, InputEvent{Epoch: fresh.Epoch, Seq: 1}, applied); err == nil {
				t.Fatal("input after stop")
			}
		})
	}
}

func TestFailedQuiesceStaysStoppedAndExpiry(t *testing.T) {
	a := NewControl("lab", "console", time.Minute, func(context.Context, Lease, Cause) error { return errors.New("held key") })
	l := acquire(t, a, t.Context(), bot, AI)
	approval, err := a.Approve(person, Human, l.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Handoff(t.Context(), l, person, approval); !errors.Is(err, ErrStopped) {
		t.Fatal("ignored held key")
	}
	if _, err := a.Approve(bot, AI, a.Epoch()); err == nil {
		t.Fatal("approval bypassed failed cleanup")
	}
	if _, err := a.TryAcquire(t.Context(), bot, AI); !errors.Is(err, ErrStopped) {
		t.Fatal("reactivated failed helper")
	}
	expired := make(chan Cause, 1)
	b := NewControl("lab", "console", 25*time.Millisecond, func(_ context.Context, _ Lease, c Cause) error { expired <- c; return nil })
	l = acquire(t, b, t.Context(), person, Human)
	select {
	case why := <-expired:
		if why != Expired {
			t.Fatal(why)
		}
	case <-time.After(time.Second):
		t.Fatal("lease not expired")
	}
	if b.Observed(l) == nil {
		t.Fatal("expired epoch observed")
	}
}
