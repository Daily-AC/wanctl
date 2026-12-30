package input

import (
	"math"
	"sync"
)

type Activity int

const (
	Motion Activity = iota
	Press
	Disabled
)

// Physical callbacks only update this latch. Never wait for a transport,
// encoder or a potentially blocking OS release inside an event hook.
type Monitor struct {
	mu       sync.Mutex
	nonce    uint64
	stop     chan struct{}
	distance float64
	active   bool
}

func NewMonitor(nonce uint64) *Monitor { return &Monitor{nonce: nonce, stop: make(chan struct{})} }
func (m *Monitor) Armed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.stop:
		return false
	default:
	}
	m.active = m.nonce != 0
	return m.active
}
func (m *Monitor) Active() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}
func (m *Monitor) Stopped() <-chan struct{} { return m.stop }
func (m *Monitor) Observe(kind Activity, tag uint64, dx, dy float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.stop:
		return
	default:
	}
	if kind != Disabled && tag == m.nonce && tag != 0 {
		return
	}
	if kind == Motion {
		m.distance += math.Hypot(dx, dy)
		if m.distance < 12 {
			return
		}
	}
	m.active = false
	close(m.stop)
}
