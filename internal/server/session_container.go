package server

import (
	"context"
	"errors"
	"sync"
)

// cancelGate binds cancellation to a single request generation (ADR 0011) so a
// late watcher from request A can never kill request B after disarm.
type cancelGate struct {
	mu       sync.Mutex
	next     uint64
	live     uint64
	firedGen uint64
	err      error
	kill     func() error
}

func newCancelGate(kill func() error) *cancelGate { return &cancelGate{kill: kill} }

func (g *cancelGate) arm(ctx context.Context) (disarm func() (bool, error)) {
	done := ctx.Done()
	if done == nil {
		return func() (bool, error) { return false, nil }
	}
	g.mu.Lock()
	g.next++
	mine := g.next
	g.live = mine
	g.mu.Unlock()

	stop := make(chan struct{})
	go func() {
		select {
		case <-done:
			g.fire(mine)
		case <-stop:
		}
	}()
	var once sync.Once
	return func() (bool, error) {
		once.Do(func() { close(stop) })
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.live == mine {
			g.live = 0
		}
		if g.firedGen != mine {
			return false, nil
		}
		return true, g.err
	}
}

func (g *cancelGate) fire(gen uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if gen == 0 || g.live != gen {
		return
	}
	g.live = 0
	g.firedGen = gen
	g.err = g.kill()
}

// ErrSessionCancelled reports that the controller cancelled the command and tore down its session.
var ErrSessionCancelled = errors.New("session cancelled by the controller")

// ErrSessionUnusable reports that the session was already closed before the command was submitted.
var ErrSessionUnusable = errors.New("session closed before the command was submitted")
