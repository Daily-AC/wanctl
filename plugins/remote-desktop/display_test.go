package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"wanctl/plugins/remote-desktop/capture"
	"wanctl/plugins/remote-desktop/input"
)

type fakeInjector struct {
	mu     sync.Mutex
	events []input.Event
}

func (f *fakeInjector) Post(e input.Event, n uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n == 0 {
		panic("missing session tag")
	}
	f.events = append(f.events, e)
	return nil
}
func fakeBackend(injector input.Injector) backend {
	return backend{func() error { return nil }, func() (capture.Source, error) { return &capture.Video{Cleanup: func() {}}, nil },
		func(m *input.Monitor) (input.Injector, func(), error) {
			if injector == nil {
				return nil, nil, input.ErrMonitor
			}
			m.Armed()
			return injector, func() {}, nil
		}}
}
func TestDisplayRequiresArmedMonitor(t *testing.T) {
	b := fakeBackend(nil)
	var h hello
	if d, err := b.prepare("control", &h); !errors.Is(err, input.ErrMonitor) || d != nil || h.Monitor != "" {
		t.Fatal("unmonitored grant")
	}
	d, err := b.prepare("view", &h)
	must(t, err)
	s, err := d.session(t.Context(), openRequest{Resource: "display", Method: "view"})
	must(t, err)
	if s.apply != nil || s.approved != nil || h.Monitor != "" || h.Capture != "h264" {
		t.Fatal("view acquired input")
	}
	if _, err := d.session(t.Context(), openRequest{Resource: "display/human/1", Method: "control"}); err == nil {
		t.Fatal("grant changed during open")
	}
	b.check = func() error { return capture.ErrScreen }
	if _, err := b.prepare("view", &h); capabilityCode(err) != "screen_recording_permission_required" {
		t.Fatal("permission lost")
	}
}

func TestDisplayReleasesBeforeTeardown(t *testing.T) {
	for _, cause := range []Cause{Stopped, Escape, Disconnected, PhysicalInput, Transfer, Expired} {
		t.Run(string(cause), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second*5)
			defer cancel()
			f := &fakeInjector{}
			var h hello
			d, err := fakeBackend(f).prepare("control", &h)
			must(t, err)
			defer d.close()
			if h.Monitor != "active" {
				t.Fatal("missing proof")
			}
			s, err := d.session(ctx, openRequest{RequestID: sessionID, Resource: "display/human/13", Method: "control"})
			must(t, err)
			a := s.control
			l, err := a.TryAcquire(ctx, s.approved)
			must(t, err)
			a.observedFrame(l)
			x, b := 0.5, 2
			must(t, a.Dispatch(l, Input{Epoch: 13, Seq: 1, Type: "keydown", Code: "ShiftRight"}, s.apply))
			must(t, a.Dispatch(l, Input{Epoch: 13, Seq: 2, Type: "pointerdown", Button: &b, X: &x, Y: &x}, s.apply))
			if cause == Transfer {
				_, err := a.Handoff(ctx, l, grant(t, a, AI))
				must(t, err)
			} else {
				a.Revoke(cause)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.events) != 4 || f.events[2].Type != "pointerup" || f.events[3].Type != "keyup" {
				t.Fatal("held input survived stop")
			}
		})
	}
}
