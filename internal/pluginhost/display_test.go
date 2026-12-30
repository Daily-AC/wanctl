package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"wanctl/internal/protocol"
)

func TestOnlySignedDisplayControlCanNegotiateMonitor(t *testing.T) {
	for _, tc := range []struct {
		method, capture, monitor string
		ok                       bool
	}{
		{"control", "h264", "active", true}, {"control", "h264", "", false}, {"control", "h264", "disabled", false},
		{"control", "", "active", false}, {"view", "h264", "", true}, {"view", "h264", "active", false}, {"", "h264", "active", false},
	} {
		left, right := net.Pipe()
		id := identity{"remote-desktop", "1.0.0", HostAPI, tc.method}
		if tc.method == "" {
			id = identity{}
		}
		done := make(chan error, 1)
		go func() { done <- exchange(left, true, id, nil) }()
		_, data, err := protocol.ReadBoundedFrame(right)
		var h greeting
		if err != nil || protocol.DecodeStrict(data, &h) != nil || h.Display != tc.method {
			t.Fatal("bad signed probe")
		}
		reply, _ := json.Marshal(greeting{Op: "ext_ok", ID: id.id, Version: id.version, HostAPI: id.api, ExtVersion: 1, Capture: tc.capture, Monitor: tc.monitor})
		if protocol.WriteBoundedFrame(right, protocol.FrameJSON, reply) != nil {
			t.Fatal("write")
		}
		if err := <-done; (err == nil) != tc.ok {
			t.Fatalf("%+v got %v", tc, err)
		}
		left.Close()
		right.Close()
	}
}

func TestDisplayPhysicalCooldown(t *testing.T) {
	ctx := t.Context()
	peer := peerFixture(t)
	cleaned := make(chan Cause, 2)
	a := NewControl(peer.device, "console", DesktopTTL, func(_ context.Context, _ Lease, c Cause) error { cleaned <- c; return nil })
	now := time.Unix(10, 0)
	a.now = func() time.Time { return now }
	r := desktopRequest("human")
	r.Resource = "display/human"
	if _, err := a.BindDesktop(ctx, peer, r, 0); !errors.Is(err, ErrDenied) {
		t.Fatal("unnegotiated display control")
	}
	for _, host := range []Host{DisabledHost{}, &userHost{}} {
		if _, err := a.BindDisplay(ctx, host, peer, r, 0); !errors.Is(err, ErrDenied) {
			t.Fatal("display not opted in")
		}
	}
	child := func() *process {
		done := make(chan struct{})
		return &process{display: "control", done: done, cancel: func() { close(done) }}
	}
	bound, err := a.bindDesktop(ctx, peer, r, 0, child())
	if err != nil || bound.Resource != "display/human/1" {
		t.Fatal(err)
	}
	if !bound.desktop.stopInput(PhysicalInput) {
		t.Fatal("stop")
	}
	select {
	case <-bound.desktop.lease.Done():
	default:
		t.Fatal("writer survived")
	}
	select {
	case c := <-cleaned:
		if c != PhysicalInput {
			t.Fatal(c)
		}
	case <-time.After(time.Second):
		t.Fatal("cleanup waited for viewer FIN")
	}
	if err := bound.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
	for _, intent := range []string{"ai", "human"} {
		r.Resource = "display/" + intent
		if _, err := a.bindDesktop(ctx, peer, r, a.Epoch(), child()); !errors.Is(err, ErrCooldown) {
			t.Fatal("cooldown bypass", err)
		}
	}
	now = now.Add(2 * time.Second)
	next, err := a.bindDesktop(ctx, peer, r, a.Epoch(), child())
	if err != nil {
		t.Fatal(err)
	}
	if err := next.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
}

func TestPhysicalReasonRejectedOnNetwork(t *testing.T) {
	a, b := muxPair(t)
	_, remote := openPair(t, t.Context(), a, b)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.receiveLocked(envelope{V: 1, SID: remote.id, Op: "input_stopped", Reason: PhysicalInput}) != ErrProtocol {
		t.Fatal("network forged physical stop")
	}
}

func TestSignedAbortCleanupFence(t *testing.T) {
	host, _, _, _, _ := signedChild(t)
	host.(*userHost).opts.EnableDisplay = true
	for _, tc := range []struct {
		name   string
		code   Code
		failed bool
	}{
		{"cancel", "", true}, {"reset", Failed, true}, {"uncertain-exit", Revoked, true},
		{"drained-after-error", Cancelled, false}, {"clean-abort", Denied, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			p := peerFixture(t)
			a := NewControl(p.device, "console", DesktopTTL, stopped)
			req := desktopRequest("human")
			req.Resource = "display/human"
			bound, err := a.BindDisplay(ctx, host, p, req, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer bound.ReleaseDesktop()
			child := bound.desktop.child
			stream, err := child.mux.Open(ctx, bound)
			if err != nil {
				t.Fatal(err)
			}
			if tc.code == "" {
				err = stream.Close()
			} else {
				err = stream.Reset(tc.code)
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-child.done:
			case <-ctx.Done():
				t.Fatal("signed child stalled")
			}
			err = bound.ReleaseDesktop()
			if tc.failed && !errors.Is(err, ErrStopped) || !tc.failed && err != nil {
				t.Fatalf("release result: %v", err)
			}
			_, release, err := a.BeginAction(ctx, a.Epoch(), true)
			if release != nil {
				release()
			}
			if tc.failed && !errors.Is(err, ErrStopped) || !tc.failed && err != nil {
				t.Fatalf("writer after abort: %v", err)
			}
			if tc.failed {
				if _, err := a.BindDesktop(ctx, p, desktopRequest("human"), a.Epoch()); err == nil {
					t.Fatal("new writer after failed release")
				}
			}
		})
	}
}
