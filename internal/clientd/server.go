package clientd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"wanctl/internal/apppaths"
	"wanctl/internal/client"
	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
	"wanctl/internal/transport"
)

type handler func(context.Context, *client.SessionPool, Start, <-chan []byte, func(Event) error) (json.RawMessage, error)

type server struct {
	endpoint  endpoint
	pools     Pools
	snapshot  func() (PoolKey, error)
	refreshMu sync.Mutex
	handle    handler
}

func (s *server) refresh() (PoolKey, error) {
	// Serialize observations so an older snapshot cannot overwrite a newer one.
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	key, err := s.snapshot()
	if err != nil {
		s.pools.Invalidate()
		return key, err
	}
	s.pools.refresh(key)
	return key, nil
}

// Serve is for a dedicated process. Pin the profile for its entire lifetime,
// even if active-profile is later changed by another CLI.
func Serve(ctx context.Context, idle time.Duration) error {
	if os.Getenv("WANCTL_TOKEN") != "" {
		return ErrUnavailable
	}
	ep, err := currentEndpoint()
	if err != nil {
		return err
	}
	if err := apppaths.SetActiveProfile(ep.profile); err != nil {
		return err
	}
	s := &server{endpoint: ep, snapshot: ep.snapshot, handle: ep.dispatch}
	return s.serve(ctx, ep, idle)
}

func (s *server) serve(parent context.Context, ep endpoint, idle time.Duration) error {
	root, err := localuser.PrivateDir(ep.dir, true)
	if err != nil {
		return err
	}
	defer root.Close()
	lockFile, err := lock(root, "daemon.lock")
	if err != nil {
		return err
	}
	defer lockFile.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	l, err := ep.listen(ctx)
	if err != nil {
		return err
	}
	defer l.Close()
	secret, err := newSecret(root)
	if err != nil {
		return err
	}
	defer root.Remove(secretName)
	defer s.pools.Close()

	slots := make(chan struct{}, 32)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	var last atomic.Int64
	started := time.Now()
	wg.Go(func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if idle > 0 && len(slots) == 0 && time.Since(started)-time.Duration(last.Load()) >= idle {
					cancel()
					return
				}
				if _, err := s.refresh(); err != nil {
					cancel()
					return
				}
			}
		}
	})
	for {
		c, err := l.accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, ErrAuth) {
				continue
			}
			return err
		}
		select {
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { last.Store(int64(time.Since(started))); <-slots }()
				s.serveConn(ctx, c, ep.scope, secret)
			})
		default:
			c.Close()
		}
	}
}

func (s *server) serveConn(parent context.Context, c connection, scope string, secret []byte) {
	defer c.Close()
	stop := context.AfterFunc(parent, func() { c.Close() })
	defer stop()
	if c.SetDeadline(time.Now().Add(handshakeTimeout)) != nil || serverHello(c, scope, secret) != nil {
		return
	}
	var frame startFrame
	if readJSON(c, &frame) != nil {
		return
	}
	req := frame.Request
	reject := func(code string) { _ = writeJSON(c, control{Kind: "error", ID: req.ID, Code: code}) }
	if frame.Kind != "start" || !req.valid() {
		reject(ErrProtocol.Error())
		return
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if req.BudgetMS == 0 { // valid only for an exec with no wire deadline
		ctx, cancel = context.WithCancel(parent)
	} else {
		ctx, cancel = context.WithTimeout(parent, time.Duration(req.BudgetMS)*time.Millisecond)
	}
	defer cancel()
	key, err := s.refresh()
	if err != nil || req.ConfigEpoch != key.ConfigEpoch || key.Profile != scope {
		reject(ErrStale.Error())
		return
	}
	if req.Op == "invalidate" {
		// A local logout/pin-change notification must revoke the old pool
		// even if the notifier disconnects before reading its acknowledgement.
		s.pools.Invalidate()
		if writeJSON(c, control{Kind: "accepted", ID: req.ID}) == nil {
			_ = writeJSON(c, control{Kind: "result", ID: req.ID, Result: json.RawMessage(`{}`)})
		}
		return
	}
	l, err := s.pools.acquire(ctx, key)
	if err != nil {
		reject(ErrStale.Error())
		return
	}
	defer l.release()
	handle := s.handle
	if req.Op == "remote-desktop" {
		handle, err = s.endpoint.prepareDesktop(l.ctx, key, req)
		if err != nil {
			if errors.Is(err, ErrStale) {
				reject(ErrStale.Error())
			} else {
				reject("denied")
			}
			return
		}
	}
	deadline, _ := ctx.Deadline()
	// Keep the handshake deadline through accepted, then switch to the
	// caller's deadline (possibly none). Lease cancellation still wakes I/O.
	stopWrite := context.AfterFunc(l.ctx, func() { c.SetWriteDeadline(time.Now()) })
	if writeJSON(c, control{Kind: "accepted", ID: req.ID}) != nil || c.SetDeadline(deadline) != nil || l.ctx.Err() != nil {
		stopWrite()
		return
	}
	// A pending desktop approval can last longer than the viewer. Read
	// through its bounded set of complete signals so cancel/EOF is never
	// stuck behind an offer or trickle while mux.Open awaits local consent.
	depth := 1
	if req.Op == "remote-desktop" {
		depth = maxDesktopCandidates + 3 // offer, candidates, end, stop
	}
	in := make(chan []byte, depth)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		readInput(l.ctx, c, req, in)
	}()
	result, err := handle(l.ctx, l.pool, req, in, func(e Event) error {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		var t protocol.FrameType
		switch e.Kind {
		case "data":
			t = protocol.FrameData
		case "stdout":
			t = protocol.FrameStdout
		case "stderr":
			t = protocol.FrameStderr
		default:
			return ErrProtocol
		}
		return protocol.WriteBoundedFrame(c, t, e.Data)
	})
	if stopWrite() && l.ctx.Err() == nil {
		if errors.Is(err, client.ErrOutcomeUnknown) || errors.Is(err, ErrOutcomeUnknown) {
			reject(ErrOutcomeUnknown.Error())
		} else if errors.Is(err, ErrStale) {
			reject(ErrStale.Error())
		} else if errors.Is(err, pluginhost.ErrCooldown) {
			reject("physical_cooldown")
		} else if errors.Is(err, pluginhost.ErrDenied) {
			reject("denied")
		} else if detail := deviceError(err); detail != "" && req.Op != "remote-desktop" {
			_ = writeJSON(c, control{Kind: "error", ID: req.ID, Code: "device_error", Detail: detail})
		} else if err != nil || !json.Valid(result) {
			reject("call_failed")
		} else {
			_ = writeJSON(c, control{Kind: "result", ID: req.ID, Result: result})
		}
	}
	cancel()
	c.Close()
	<-done
}

func readInput(ctx context.Context, c connection, req Start, in chan []byte) {
	desktop := req.Op == "remote-desktop"
	signals := signalFrames{id: req.ID, toDevice: true}
	left := 512 << 10
	for {
		t, data, err := protocol.ReadBoundedFrame(c)
		if err != nil {
			return
		}
		switch t {
		case protocol.FrameData:
			if in == nil {
				return
			}
			if desktop {
				left -= len(data)
				if left < 0 || signals.feed(data, func(frame []byte) error {
					select {
					case in <- bytes.Clone(frame):
						return nil
					default:
						return ErrProtocol
					}
				}) != nil {
					return
				}
				continue
			}
			select {
			case in <- data:
			case <-ctx.Done():
				return
			}
		case protocol.FrameJSON:
			var msg control
			if protocol.DecodeStrict(data, &msg) != nil || msg.ID != req.ID || msg.Code != "" || msg.Detail != "" || len(msg.Result) != 0 {
				return
			}
			if msg.Kind == "cancel" {
				return
			}
			if msg.Kind != "fin" || in == nil || desktop && (!signals.stopped || signals.pending.Len() != 0) {
				return
			}
			close(in)
			in = nil
		default:
			return
		}
	}
}

// Preserve actionable trust prompts and refusals without serializing arbitrary
// transport or configuration errors (which can contain local credentials).
func deviceError(err error) string {
	switch err.(type) {
	case *client.TrustRequiredError, *client.RejectError, *transport.MismatchError:
		if detail := err.Error(); len(detail) <= 8<<10 {
			return detail
		}
	}
	return ""
}

func (ep endpoint) dispatch(ctx context.Context, pool *client.SessionPool, s Start, _ <-chan []byte, emit func(Event) error) (json.RawMessage, error) {
	switch s.Op {
	case "ping":
		return ep.ping(ctx, pool, s)
	case "status", "exec":
		c, err := client.New()
		if err != nil {
			return nil, err
		}
		c.UseSingleAttemptPool(pool)
		if s.Op == "exec" {
			req, err := s.execRequest()
			if err != nil {
				return nil, err
			}
			out, err := c.ExecOut(ctx, req, outputWriter{"stdout", emit}, outputWriter{"stderr", emit})
			if !out.Executed {
				return nil, err
			}
			exit := execResult{Executed: true, Code: &out.Code}
			if err != nil {
				var warning *client.UnelevatedExitError
				if !errors.As(err, &warning) {
					return nil, err
				}
				exit.Warning = warningUnelevated
			}
			return json.Marshal(exit)
		}
		status, err := c.Status(ctx, s.Target)
		if err != nil {
			return nil, err
		}
		return json.Marshal(status)
	}
	return nil, ErrProtocol
}
