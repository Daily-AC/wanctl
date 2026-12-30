package pluginhost

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/desktop"
	"wanctl/internal/protocol"
)

func TestPhysicalStopSharesScreenshotCleanup(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			peer := peerFixture(t)
			var service desktop.Service
			var calls atomic.Int32
			a := NewControl(peer.device, "console", DesktopTTL, func(ctx context.Context, _ Lease, cause Cause) error {
				n := calls.Add(1)
				if cause != PhysicalInput {
					t.Errorf("second cleanup cause %s", cause)
				}
				if err := service.Quiesce(ctx); err != nil {
					return err
				}
				if fail && n == 1 {
					return errors.New("first cleanup failed")
				}
				return nil
			})
			now := time.Unix(1, 0)
			a.now = func() time.Time { return now }
			r := desktopRequest("human")
			r.Resource = "display/human"
			done := make(chan struct{})
			bound, err := a.bindDesktop(ctx, peer, r, 0, &process{display: "control", done: done, cancel: func() { close(done) }})
			if err != nil {
				t.Fatal(err)
			}
			entered, cancelled, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(returned)
				service.Do(ctx, "owner", "test", "screenshot", desktop.NewID(), &protocol.DesktopRequest{}, func(ctx context.Context, _ desktop.Job) (protocol.DesktopResult, []byte, error) {
					close(entered)
					<-ctx.Done()
					close(cancelled)
					time.Sleep(100 * time.Millisecond)
					return protocol.DesktopResult{}, nil, ctx.Err()
				})
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("mock screenshot did not start")
			}
			if !bound.desktop.stopInput(PhysicalInput) {
				t.Fatal("physical stop failed")
			}
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				t.Fatal("screenshot not cancelled")
			}
			released := make(chan error, 2)
			for range 2 {
				go func() { released <- bound.ReleaseDesktop() }()
			}
			select {
			case err := <-released:
				t.Errorf("early release %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			<-returned
			if t.Failed() {
				return
			}
			for range 2 {
				select {
				case err := <-released:
					if fail && !errors.Is(err, ErrStopped) || !fail && err != nil {
						t.Fatalf("release=%v, fail=%t", err, fail)
					}
				case <-time.After(time.Second):
					t.Fatal("release stalled")
				}
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("%d cleanups", n)
			}
			now = now.Add(2 * time.Second)
			_, release, err := a.BeginAction(ctx, a.Epoch(), true)
			if release != nil {
				release()
			}
			if fail && !errors.Is(err, ErrStopped) || !fail && err != nil {
				t.Fatalf("next action=%v, fail=%t", err, fail)
			}
		})
	}
}

func TestActionPhysicalCooldown(t *testing.T) {
	a := NewControl("device", "session", DesktopTTL, stopped)
	now := time.Unix(1, 0)
	a.now = func() time.Time { return now }
	a.Revoke(PhysicalInput)
	now = now.Add(2*time.Second - time.Nanosecond)
	for _, fresh := range []bool{true, false} {
		_, release, err := a.BeginAction(t.Context(), a.Epoch(), fresh)
		if release != nil {
			release()
		}
		if !errors.Is(err, ErrCooldown) {
			t.Errorf("fresh=%t: %v", fresh, err)
		}
	}
	now = now.Add(time.Nanosecond)
	_, release, err := a.BeginAction(t.Context(), a.Epoch(), true)
	if err != nil {
		t.Fatal(err)
	}
	release()
}
