package input

import (
	"math"
	"sync/atomic"
	"testing"
	"time"
)

type recorder struct {
	events []Event
	tag    uint64
	fail   bool
}

func (r *recorder) Post(e Event, tag uint64) error {
	if tag == 0 || r.tag != 0 && r.tag != tag {
		panic("missing nonce")
	}
	r.tag = tag
	r.events = append(r.events, e)
	if r.fail {
		return ErrDenied
	}
	return nil
}
func TestMonitor(t *testing.T) {
	for _, activity := range []Activity{Motion, Press, Disabled} {
		m := NewMonitor(Nonce())
		if !m.Armed() {
			t.Fatal("failed arm")
		}
		m.Observe(Motion, m.nonce, 500, 500)
		m.Observe(Press, m.nonce, 0, 0)
		m.Observe(Motion, 0, 3, 4)
		m.Observe(Motion, 0, -6, 0)
		if !m.Active() {
			t.Fatal("early trip")
		}
		m.Observe(activity, 0, 0, 1)
		if m.Active() || m.Armed() {
			t.Fatal("trip was not permanent")
		}
	}
	if NewMonitor(0).Armed() {
		t.Fatal("zero nonce")
	}
}

func TestBoundsAndFlood(t *testing.T) {
	if Pixel(-2, 1280) != 0 || Pixel(2, 1280) != 1279 || Pixel(.5, 1440) != 720 || Absolute(0, 1920, -1920, 3840) != 32776 || Absolute(1, 1920, -1920, 3840) != 65535 {
		t.Fatal("scaled display mapping")
	}
	m := NewMonitor(Nonce())
	m.Armed()
	r := &recorder{}
	s := Track(r, m)
	for _, bad := range []Event{{Type: "keydown", Code: "MetaLeft"}, {Type: "pointerdown", Button: 3}, {Type: "pointermove", X: math.NaN()}, {Type: "pointermove", Y: 2}, {Type: "keyup", Code: "KeyA"}} {
		if s.Apply(bad) == nil {
			t.Fatal("invalid event")
		}
	}
	if len(r.events) != 0 {
		t.Fatal("invalid injection")
	}
	for range 250 {
		_ = s.Apply(Event{Type: "pointermove"})
	}
	if len(r.events) > 240 {
		t.Fatal("unbounded flood")
	}
}

func TestReleaseEvenAfterFailure(t *testing.T) {
	r := &recorder{}
	m := NewMonitor(Nonce())
	m.Armed()
	s := Track(r, m)
	for _, ev := range []Event{{Type: "keydown", Code: "ShiftLeft"}, {Type: "keydown", Code: "KeyA"}, {Type: "pointerdown", Button: 2}} {
		if s.Apply(ev) != nil {
			t.Fatal(ev)
		}
	}
	r.fail = true
	m.Observe(Disabled, m.nonce, 0, 0)
	if s.ReleaseAll() == nil || len(r.events) != 6 || !r.events[3].Release || r.events[3].Type != "pointerup" || r.events[4].Code != "KeyA" || r.events[5].Code != "ShiftLeft" {
		t.Fatal("incomplete release")
	}
	r.fail = false
	if s.ReleaseAll() != nil || s.ReleaseAll() != nil || len(r.events) != 9 || s.Apply(Event{Type: "pointermove"}) == nil {
		t.Fatal("retry, idempotence or fence")
	}
}

func TestHeartbeatFencesBeforeInjection(t *testing.T) {
	var elapsed atomic.Int64
	m := NewMonitor(Nonce())
	if !m.ArmPump(func() time.Time { return time.Unix(0, elapsed.Load()) }) {
		t.Fatal("arm")
	}
	r := &recorder{}
	s := Track(r, m)
	elapsed.Store(int64(pumpTimeout - time.Millisecond))
	if !m.heartbeat() || s.Apply(Event{Type: "keydown", Code: "KeyZ"}) != nil {
		t.Fatal("fresh pump denied")
	}
	elapsed.Add(int64(pumpTimeout))
	if s.Apply(Event{Type: "pointerdown"}) == nil || len(r.events) != 1 || m.Active() || m.heartbeat() {
		t.Fatal("stale pump admitted input")
	}
	select {
	case <-m.Stopped():
	default:
		t.Fatal("missed stop")
	}
	if err := s.ReleaseAll(); err != nil || len(r.events) != 2 || r.events[1].Type != "keyup" {
		t.Fatal("release blocked")
	}
}
