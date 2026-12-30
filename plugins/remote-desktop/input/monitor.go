package input

import (
	"math"
	"sync"
	"time"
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
	now      func() time.Time
	beat     time.Time
}

func NewMonitor(nonce uint64) *Monitor { return &Monitor{nonce: nonce, stop: make(chan struct{})} }

const pumpTimeout = 150 * time.Millisecond

// Armed is for simulated monitors without a native event loop.
func (m *Monitor) Armed() bool { return m.arm(nil) }

// ArmPump starts an independent watchdog. The same deadline is checked
// synchronously by Active so even a delayed watchdog cannot authorize input.
func (m *Monitor) ArmPump(now func() time.Time) bool {
	if now == nil || !m.arm(now) {
		return false
	}
	go func() {
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-tick.C:
				if !m.Active() {
					return
				}
			}
		}
	}()
	return true
}

func (m *Monitor) arm(now func() time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.stop:
		return false
	default:
	}
	if m.active || m.nonce == 0 {
		return false
	}
	m.now = now
	if now != nil {
		m.beat = now()
	}
	m.active = true
	return true
}

func (m *Monitor) Active() bool { return m.fresh(false) }

// A late pump cannot revive a timed-out monitor.
func (m *Monitor) heartbeat() bool { return m.fresh(true) }

func (m *Monitor) fresh(refresh bool) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active && m.now != nil {
		now := m.now()
		if now.Sub(m.beat) >= pumpTimeout {
			m.active = false
			close(m.stop)
		} else if refresh {
			m.beat = now
		}
	}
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
