package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func noKeys(context.Context, *Lease, Cause) error  { return nil }
func discard(context.Context, *Lease, Input) error { return nil }

func grant(t *testing.T, a *Arbiter, mode Mode) *Approval {
	t.Helper()
	approval, err := a.approve("approved-"+string(mode), mode, a.status().Epoch, time.Now().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return approval
}

func TestSingleWriterAndFencing(t *testing.T) {
	a := newControl(noKeys)
	ctx := t.Context()
	if a.status().Mode != ViewOnly {
		t.Fatal("not view-only initially")
	}
	if _, err := a.TryAcquire(ctx, &Approval{}); !errors.Is(err, errDenied) {
		t.Fatal("forged approval")
	}
	ai, err := a.TryAcquire(ctx, grant(t, a, AI))
	if err != nil {
		t.Fatal(err)
	}
	e := Input{Epoch: ai.Epoch, Seq: 1}
	if a.Dispatch(ai, e, discard) == nil {
		t.Fatal("no fresh observation")
	}
	a.observedFrame(ai)
	if err := a.Dispatch(ai, e, discard); err != nil {
		t.Fatal(err)
	}
	if a.Dispatch(ai, e, discard) == nil {
		t.Fatal("replayed sequence")
	}
	human := grant(t, a, Human)
	if _, err := a.TryAcquire(ctx, human); !errors.Is(err, errBusy) {
		t.Fatal("two writers")
	}
	owner, err := a.Handoff(ctx, ai, human)
	if err != nil || owner.Epoch <= ai.Epoch {
		t.Fatal("failed human takeover", err)
	}
	a.observedFrame(ai)
	if a.status().Ready {
		t.Fatal("old frame reused")
	}
	a.observedFrame(owner)
	if a.Dispatch(ai, Input{Epoch: ai.Epoch, Seq: 2}, discard) == nil ||
		a.Dispatch(owner, e, discard) == nil {
		t.Fatal("stale writer or epoch")
	}
	if _, err := a.TryAcquire(ctx, grant(t, a, AI)); !errors.Is(err, errBusy) {
		t.Fatal("AI displaced human")
	}
	if a.Dispatch(owner, Input{Epoch: owner.Epoch, Seq: 1}, discard) != nil {
		t.Fatal("human denied")
	}
	back, err := a.Handoff(ctx, owner, grant(t, a, AI))
	if err != nil || back.Mode != AI || back.Epoch <= owner.Epoch {
		t.Fatal("explicit return failed")
	}
	late := grant(t, a, Human)
	a.Revoke(Disconnected)
	if a.status().Mode != ViewOnly {
		t.Fatal("disconnect resumed a writer")
	}
	if _, err := a.TryAcquire(ctx, late); err == nil {
		t.Fatal("late consent reused")
	}
	if _, err := a.approve("later", Human, back.Epoch, time.Now().Add(time.Second)); err == nil {
		t.Fatal("late prompt")
	}
}

func TestEmergencyStopDuringHandoff(t *testing.T) {
	for _, cause := range []Cause{PhysicalInput, Escape, Disconnected} {
		t.Run(string(cause), func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			var finished atomic.Bool
			a := newControl(func(ctx context.Context, _ *Lease, _ Cause) error {
				if !finished.Load() {
					t.Error("cleanup raced input")
				}
				close(entered)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			old, err := a.TryAcquire(t.Context(), grant(t, a, AI))
			if err != nil {
				t.Fatal(err)
			}
			a.observedFrame(old)
			began := make(chan struct{})
			go func() {
				_ = a.Dispatch(old, Input{Epoch: old.Epoch, Seq: 1}, func(ctx context.Context, _ *Lease, _ Input) error {
					close(began)
					<-ctx.Done()
					finished.Store(true)
					return ctx.Err()
				})
			}()
			<-began
			to := grant(t, a, Human)
			done := make(chan error, 1)
			go func() {
				_, err := a.Handoff(t.Context(), old, to)
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("drain did not start")
			}
			a.Revoke(cause)
			close(release)
			if !errors.Is(<-done, errStopped) || a.status().Mode != ViewOnly || a.status().Cause != cause {
				t.Fatal("transfer survived emergency stop")
			}
		})
	}
}

func TestDeadlineAndFailedCleanupStayStopped(t *testing.T) {
	drained := make(chan struct{})
	a := newControl(func(context.Context, *Lease, Cause) error { close(drained); return errStopped })
	approval, err := a.approve("grant", Human, 0, time.Now().Add(80*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	l, err := a.TryAcquire(t.Context(), approval)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("no expiry")
	}
	if a.Dispatch(l, Input{Epoch: l.Epoch, Seq: 1}, discard) == nil || a.status().Cause != Expired {
		t.Fatal("expired writer")
	}
	if _, err := a.approve("new", AI, a.status().Epoch, time.Now().Add(time.Second)); err == nil {
		t.Fatal("failed cleanup allowed AI")
	}
}
