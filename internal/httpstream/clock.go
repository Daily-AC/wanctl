// Package httpstream provides deterministic clock and chaos-network seams for
// simulating the HTTP long-poll carrier and relay queue without real sockets
// or wall-clock sleeps.
package httpstream

import (
	"sync"
	"time"
)

// Clock abstracts time so transport retries, poll timeouts, and session
// reaping can run under a deterministic virtual clock in L4 simulation.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// RealClock delegates directly to the standard library wall clock.
type RealClock struct{}

func (RealClock) Now() time.Time                         { return time.Now() }
func (RealClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

type simWaiter struct {
	deadline time.Time
	ch       chan time.Time
}

// SimClock is a manually-advanced virtual clock for deterministic simulation.
// Advancing the clock fires every waiter whose deadline <= now in
// deterministic chronological order.
type SimClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*simWaiter
}

// NewSimClock constructs a virtual clock anchored at start.
func NewSimClock(start time.Time) *SimClock {
	return &SimClock{now: start}
}

func (c *SimClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *SimClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waiters = append(c.waiters, &simWaiter{deadline: c.now.Add(d), ch: ch})
	return ch
}

// Advance moves the virtual clock forward by d and triggers all due timers.
func (c *SimClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	var pending []*simWaiter
	var ready []*simWaiter
	for _, w := range c.waiters {
		if !w.deadline.After(now) {
			ready = append(ready, w)
		} else {
			pending = append(pending, w)
		}
	}
	c.waiters = pending
	c.mu.Unlock()
	for _, w := range ready {
		select {
		case w.ch <- now:
		default:
		}
	}
	return now
}

// Waiters returns how many timers are currently parked on this clock.
func (c *SimClock) Waiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}
