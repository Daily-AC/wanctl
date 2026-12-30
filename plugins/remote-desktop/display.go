package main

import (
	"context"
	"errors"
	"strings"

	"wanctl/plugins/remote-desktop/capture"
	"wanctl/plugins/remote-desktop/input"
)

var (
	errCleanup  = errors.New("input_cleanup_failed")
	errReleased = errors.New("input_released_after_session_error")
)

type backend struct {
	check func() error
	open  func() (capture.Source, error)
	arm   func(*input.Monitor) (input.Injector, func(), error)
}
type display struct {
	method       string
	source       func() (capture.Source, error)
	monitor      *input.Monitor
	tracker      *input.InputStateTracker
	closeMonitor func()
}

func (d *display) close() error {
	if d == nil || d.tracker == nil {
		return nil
	}
	defer d.closeMonitor()
	return d.tracker.ReleaseAll()
}

// Only the dedicated signed child's hello can request a display preflight.
// Probes never install a hook or create a frame source.
func (b backend) prepare(method string, reply *hello) (*display, error) {
	if method == "" {
		return nil, nil
	}
	if method != "probe" && method != "view" && method != "control" {
		return nil, errProtocol
	}
	if err := b.check(); err != nil {
		return nil, err
	}
	reply.Capture = "h264"
	d := &display{method: method, source: b.open}
	if method == "control" {
		d.monitor = input.NewMonitor(input.Nonce())
		injector, stop, err := b.arm(d.monitor)
		if err != nil {
			return nil, err
		}
		if stop == nil || injector == nil || !d.monitor.Active() {
			if stop != nil {
				stop()
			}
			return nil, input.ErrMonitor
		}
		d.tracker = input.Track(injector, d.monitor)
		d.closeMonitor = stop
		reply.Monitor = "active"
	}
	return d, nil
}

func capabilityCode(err error) string {
	for _, e := range []error{capture.ErrUnsupported, capture.ErrScreen, capture.ErrEncoder, input.ErrAccessibility, input.ErrMonitor} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return "capture_unavailable"
}

func (d *display) session(ctx context.Context, r openRequest) (*session, error) {
	if d == nil || d.method != r.Method || d.method == "probe" || r.Resource != "display" && !strings.HasPrefix(r.Resource, "display/") {
		return nil, errDenied
	}
	if d.method == "control" && !d.monitor.Active() {
		return nil, input.ErrMonitor
	}
	sink := &syntheticInput{}
	s := &session{display: d, id: r.RequestID, api: loopbackAPI(), control: newControl(sink.quiesce)}
	if d.method == "view" {
		if r.Resource != "display" {
			return nil, errDenied
		}
	} else {
		s.monitor = d.monitor
		s.control = newControl(func(context.Context, *Lease, Cause) error { return d.tracker.ReleaseAll() })
		s.control.armed = d.monitor.Active
		s.apply = func(ctx context.Context, _ *Lease, e Input) error {
			if ctx.Err() != nil {
				return errStopped
			}
			ev := input.Event{Type: e.Type, Code: e.Code}
			if e.X != nil {
				ev.X, ev.Y, ev.Button = *e.X, *e.Y, *e.Button
			}
			return d.tracker.Apply(ev)
		}
		if _, err := approveControl(ctx, r, s, "display/"); err != nil {
			return nil, err
		}
	}
	source, err := d.source()
	if err != nil {
		return nil, err
	}
	if _, ok := source.(capture.H264Source); !ok || d.monitor != nil && !d.monitor.Active() {
		source.Close()
		return nil, errDenied
	}
	s.source = source
	return s, nil
}
