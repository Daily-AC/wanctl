package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"wanctl/plugins/remote-desktop/capture"
	"wanctl/plugins/remote-desktop/input"
)

type fakeInjector struct {
	mu            sync.Mutex
	events        []input.Event
	refuseRelease bool
}

func (f *fakeInjector) Post(e input.Event, n uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n == 0 {
		panic("missing session tag")
	}
	f.events = append(f.events, e)
	if f.refuseRelease && e.Release {
		return input.ErrDenied
	}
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

// Exercise the actual wire and DataChannel callbacks with a recording
// injector. No native input, hook, permission check or screen is involved.
func TestDisplayTransportDrains(t *testing.T) {
	for _, path := range []string{"channel", "stdio", "escape", "tap-disabled", "pump-stall", "motion", "cancel", "reset", "cancel-clean", "reset-clean"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			f := &fakeInjector{refuseRelease: path == "cancel" || path == "reset"}
			var elapsed atomic.Int64
			b := fakeBackend(f)
			if path == "pump-stall" {
				b.arm = func(m *input.Monitor) (input.Injector, func(), error) {
					if !m.ArmPump(func() time.Time { return time.Unix(0, elapsed.Load()) }) {
						return nil, nil, input.ErrMonitor
					}
					return f, func() { m.Observe(input.Disabled, 0, 0, 0) }, nil
				}
			}
			d, err := b.prepare("control", &hello{})
			must(t, err)
			defer d.close()
			s, err := d.session(ctx, openRequest{RequestID: sessionID, Method: "control", Resource: "display/human/19"})
			must(t, err)
			s.source = &capture.Synthetic{}
			pc, err := loopbackAPI().NewPeerConnection(webrtc.Configuration{})
			must(t, err)
			defer pc.Close()
			v := &viewer{pc: pc, frames: make(chan []byte, 8), replies: make(chan reply, 64)}
			host, child := net.Pipe()
			defer host.Close()
			defer child.Close()
			must(t, host.SetDeadline(time.Now().Add(8*time.Second)))
			w := newWire(ctx, stdio{child, child})
			done := make(chan error, 1)
			go func() { done <- w.stream(ctx, s, maxChunk) }()
			packets := make(chan frame, 16)
			go func() {
				defer close(packets)
				for {
					pkt, err := readFrame(host)
					if err != nil {
						return
					}
					select {
					case packets <- pkt:
					case <-ctx.Done():
						return
					}
				}
			}()
			var seq uint64
			v.negotiate(t, ctx, sessionID, func(sig Signal) {
				seq++
				sendPacket(t, host, data(seq, jsonPacket(sig).encode()))
			}, func() Signal {
				pkt := take(t, packets)
				var sig Signal
				must(t, json.Unmarshal(pkt.data[dataHeader+5:], &sig))
				return sig
			})
			state := v.state(t, Human)
			v.send(t, Input{Type: "keydown", Code: "KeyZ", Seq: 1, Epoch: state.Epoch}, "ack")
			v.send(t, Input{Type: "pointerdown", Button: new(0), X: new(.1), Y: new(.5), Seq: 2, Epoch: state.Epoch}, "ack")
			switch path {
			case "cancel", "reset", "cancel-clean", "reset-clean":
				abort := envelope{V: 1, SID: 1, Op: strings.TrimSuffix(path, "-clean")}
				if abort.Op == "reset" {
					abort.Code = "cancelled"
				}
				sendPacket(t, host, jsonPacket(abort))
				packet := take(t, packets)
				var reply envelope
				must(t, strict(packet.data, &reply))
				err := take(t, done)
				f.mu.Lock()
				defer f.mu.Unlock()
				if !f.refuseRelease {
					if reply.Op != "close" || err != nil || len(f.events) != 4 {
						t.Fatalf("clean abort: %s, %v, events=%d", reply.Op, err, len(f.events))
					}
					return
				}
				if reply != (envelope{V: 1, SID: 1, Op: "reset", Code: "failed"}) || !errors.Is(err, errStopped) || !errors.Is(err, input.ErrDenied) {
					t.Fatalf("lost cleanup failure: %s/%s, stream=%v, events=%d", reply.Op, reply.Code, err, len(f.events))
				}
				if len(f.events) != 6 {
					t.Fatalf("expected two downs and two release attempts per key/button, got %d", len(f.events))
				}
				for i := 2; i < 6; i += 2 {
					if f.events[i].Type != "pointerup" || f.events[i].Button != 0 || f.events[i+1].Type != "keyup" || f.events[i+1].Code != "KeyZ" {
						t.Fatal("incomplete retry")
					}
				}
				return
			case "channel":
				must(t, v.dc.Close())
			case "stdio":
				must(t, host.Close())
			default:
				if path == "escape" {
					v.send(t, Input{Type: "keydown", Code: "Escape"}, "state")
				} else if path == "pump-stall" {
					// No callback or input polling: only the independent timer can stop this.
					elapsed.Store(int64(time.Second))
				} else if path == "motion" {
					s.monitor.Observe(input.Motion, 0, 12, 0)
				} else {
					s.monitor.Observe(input.Disabled, 0, 0, 0)
				}
				var pkt frame
				select {
				case pkt = <-packets:
				case <-time.After(time.Second):
					t.Fatal("no prompt stop notice")
				}
				f.mu.Lock()
				released := len(f.events) == 4
				f.mu.Unlock()
				if !released {
					t.Fatal("stop reported before release")
				}
				var notice stopNotice
				must(t, strict(pkt.data, &notice))
				if notice.Op != "input_stopped" || notice.SID != 1 || (notice.Reason == PhysicalInput) != (path != "escape") {
					t.Fatal("wrong local stop reason")
				}
				must(t, host.Close())
			}
			_ = take(t, done)
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.events) != 4 || f.events[2].Type != "pointerup" || f.events[3].Type != "keyup" {
				t.Fatal("transport returned before releases")
			}
		})
	}
}

func TestTapLostBeforeLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	d, err := fakeBackend(&fakeInjector{}).prepare("control", &hello{})
	must(t, err)
	defer d.close()
	s, err := d.session(ctx, openRequest{RequestID: sessionID, Method: "control", Resource: "display/ai/1"})
	must(t, err)
	d.monitor.Observe(input.Disabled, 0, 0, 0)
	if lease, err := s.control.TryAcquire(ctx, s.approved); err == nil || lease != nil {
		t.Fatal("issued a lease after hook failure")
	}
}
