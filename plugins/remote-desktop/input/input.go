// Package input implements a single-use, monitored desktop input session.
package input

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"
)

var (
	ErrDenied        = errors.New("input_denied")
	ErrAccessibility = errors.New("accessibility_permission_required")
	ErrMonitor       = errors.New("physical_monitor_unavailable")
	allowed          = regexp.MustCompile("^(Key[A-Z]|Digit[0-9]|Arrow(Up|Down|Left|Right)|Enter|Backspace|Space|Tab|Delete|Home|End|PageUp|PageDown|ShiftLeft|ShiftRight)$")
)

func Allowed(code string) bool { return allowed.MatchString(code) }

type Event struct {
	Type, Code string
	X, Y       float64
	Button     int
	Release    bool // emergency button-up must not move the local pointer
}

type Injector interface{ Post(Event, uint64) error }

// The capture may be scaled. Map normalized video coordinates directly
// into logical display points, then into the virtual desktop on Windows.
func Pixel(f float64, size int) int {
	return int(math.Round(min(1, max(0, f)) * float64(size-1)))
}
func Absolute(f float64, size, origin, span int) int {
	return Pixel(float64(Pixel(f, size)-origin)/float64(span-1), 65536)
}

func Nonce() uint64 {
	var buf [8]byte
	for {
		rand.Read(buf[:])
		if n := binary.LittleEndian.Uint64(buf[:]); n != 0 {
			return n
		}
	}
}

type InputStateTracker struct {
	mu       sync.Mutex
	monitor  *Monitor
	injector Injector
	held     []Event
	since    time.Time
	count    int
	closed   bool
}

func Track(i Injector, m *Monitor) *InputStateTracker {
	return &InputStateTracker{monitor: m, injector: i}
}

func (s *InputStateTracker) Apply(e Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.injector == nil || !s.monitor.Active() || e.Release {
		return ErrDenied
	}
	if time.Since(s.since) >= time.Second {
		s.since = time.Now()
		s.count = 0
	}
	s.count++
	if s.count > 240 {
		return ErrDenied
	}
	switch e.Type {
	case "keydown", "keyup":
		if !Allowed(e.Code) || e.X != 0 || e.Y != 0 || e.Button != 0 {
			return ErrDenied
		}
	case "pointermove", "pointerdown", "pointerup":
		if e.Code != "" || e.Button < 0 || e.Button > 2 || !(e.X >= 0 && e.X <= 1 && e.Y >= 0 && e.Y <= 1) {
			return ErrDenied
		}
	default:
		return ErrDenied
	}
	index := slices.IndexFunc(s.held, func(h Event) bool { return h.Code == e.Code && h.Button == e.Button })
	switch e.Type {
	case "keydown", "pointerdown":
		if index >= 0 {
			return ErrDenied
		}
		// Retain an uncertain down too. Teardown must try its matching up.
		s.held = append(s.held, e)
	case "keyup", "pointerup":
		if index < 0 {
			return ErrDenied
		}
	}
	if !s.monitor.Active() || s.injector.Post(e, s.monitor.nonce) != nil {
		return ErrDenied
	}
	if e.Type == "keyup" || e.Type == "pointerup" {
		s.held = slices.Delete(s.held, index, index+1)
	}
	return nil
}

// Release in reverse press order so modifiers outlive chords. Emergency
// releases bypass the monitor and flood limit, and attempt every event.
func (s *InputStateTracker) ReleaseAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var err error
	for i := len(s.held) - 1; i >= 0; i-- {
		e := s.held[i]
		if e.Code != "" {
			e.Type = "keyup"
		} else {
			e.Type = "pointerup"
		}
		e.Release = true
		if s.injector.Post(e, s.monitor.nonce) != nil {
			err = ErrDenied
		} else {
			s.held = slices.Delete(s.held, i, i+1)
		}
	}
	return err
}
