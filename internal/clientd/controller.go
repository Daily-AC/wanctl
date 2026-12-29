package clientd

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"wanctl/internal/protocol"
)

type Controller interface {
	Open(context.Context, Start) (Call, error)
}

// Call has a single reader. Send and CloseSend are serialized independently
// of Recv. A caller abandoning a call must Cancel it or cancel its context.
type Call interface {
	Send([]byte) error
	CloseSend() error
	Recv() (Event, error)
	Cancel() error
}

type Event struct {
	Kind string
	Seq  uint64
	Data []byte
}

// Local can delegate to a process-local implementation only before start.
// Authentication and scope errors never enter the fallback path.
type Local struct {
	AutoStart bool
	Disabled  bool
	Fallback  Controller
}

func (l Local) Open(ctx context.Context, s Start) (Call, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.ID == "" {
		s.ID = rand.Text()
	}
	started := time.Now()
	d := budget(ctx, s.BudgetMS)
	if d < time.Millisecond {
		return nil, context.DeadlineExceeded
	}
	s.BudgetMS = uint32(d / time.Millisecond)
	if !s.valid() {
		return nil, ErrProtocol
	}
	if l.Disabled || os.Getenv("WANCTL_TOKEN") != "" {
		return l.fallback(ctx, s, ErrUnavailable)
	}
	ep, err := currentEndpoint()
	if err != nil {
		return l.fallback(ctx, s, err)
	}
	key, err := ep.snapshot()
	if err != nil {
		return l.fallback(ctx, s, err)
	}
	if s.ConfigEpoch == 0 {
		s.ConfigEpoch = key.ConfigEpoch
	}
	if key.ConfigEpoch != s.ConfigEpoch {
		return nil, ErrStale
	}
	connectCtx, cancel := context.WithDeadline(ctx, started.Add(min(d, handshakeTimeout)))
	defer cancel()
	c, err := ep.connect(connectCtx, l.AutoStart)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			err = ErrUnavailable
		}
		return l.fallback(ctx, s, err)
	}
	remain := d - time.Since(started)
	if remain < time.Millisecond {
		c.Close()
		return nil, context.DeadlineExceeded
	}
	s.BudgetMS = uint32(remain / time.Millisecond)
	return l.openConnected(ctx, s, c, ep.scope, ep.secret)
}

func (l Local) fallback(ctx context.Context, s Start, err error) (Call, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if l.Fallback != nil && errors.Is(err, ErrUnavailable) {
		return l.Fallback.Open(ctx, s)
	}
	return nil, err
}

func (l Local) openConnected(ctx context.Context, s Start, c connection, scope string, secret func() ([]byte, error)) (Call, error) {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	fail := func(err error) (Call, error) {
		stop()
		c.Close()
		return nil, err
	}
	started := time.Now()
	limit := budget(ctx, s.BudgetMS)
	if err := c.SetDeadline(started.Add(min(limit, handshakeTimeout))); err != nil {
		return fail(err)
	}
	if err := clientHello(c, scope, secret); err != nil {
		fail(err)
		return l.fallback(ctx, s, err)
	}
	d := limit - time.Since(started)
	if d < time.Millisecond {
		return fail(context.DeadlineExceeded)
	}
	s.BudgetMS = uint32(d / time.Millisecond)
	if err := c.SetDeadline(time.Now().Add(d)); err != nil {
		return fail(err)
	}
	b, err := json.Marshal(startFrame{"start", s})
	if err != nil {
		return fail(ErrProtocol)
	}
	if len(b) > protocol.MaxControl {
		// A large script can use the original CLI path. No start was written.
		fail(ErrUnavailable)
		return l.fallback(ctx, s, ErrUnavailable)
	}
	// A partial write may already have committed a request. No retries or
	// fallbacks below this boundary, including loss of accepted.
	if err := protocol.WriteBoundedFrame(c, protocol.FrameJSON, b); err != nil {
		return fail(ErrOutcomeUnknown)
	}
	var ack control
	if readJSON(c, &ack) != nil || ack.ID != s.ID || ack.Detail != "" || len(ack.Result) != 0 {
		return fail(ErrOutcomeUnknown)
	}
	if ack.Kind == "error" && ack.Code != "" {
		return fail(remoteError(ack.Code))
	}
	if ack.Kind != "accepted" || ack.Code != "" {
		return fail(ErrOutcomeUnknown)
	}
	return &remoteCall{c: c, id: s.ID, stop: stop}, nil
}

func remoteError(code string) error {
	switch code {
	case "outcome_unknown":
		return ErrOutcomeUnknown
	case "stale_epoch":
		return ErrStale
	case "invalid_clientd_request":
		return ErrProtocol
	case "cancelled":
		return context.Canceled
	case "deadline":
		return context.DeadlineExceeded
	default:
		return errors.New("clientd_call_failed")
	}
}

type remoteCall struct {
	c         connection
	id        string
	stop      func() bool
	closeOnce sync.Once
	writeMu   sync.Mutex
	sentEOF   bool
	seq       uint64
	terminal  bool
}

func (r *remoteCall) close() {
	r.closeOnce.Do(func() { r.stop(); r.c.Close() })
}

func (r *remoteCall) Send(data []byte) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.sentEOF {
		return io.ErrClosedPipe
	}
	if len(data) == 0 || len(data) > protocol.MaxChunk {
		return protocol.ErrBadFrame
	}
	if err := protocol.WriteBoundedFrame(r.c, protocol.FrameData, data); err != nil {
		r.close()
		return ErrOutcomeUnknown
	}
	return nil
}

func (r *remoteCall) CloseSend() error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if r.sentEOF {
		return nil
	}
	r.sentEOF = true
	if err := writeJSON(r.c, control{Kind: "fin", ID: r.id}); err != nil {
		r.close()
		return ErrOutcomeUnknown
	}
	return nil
}

func (r *remoteCall) Cancel() error {
	// Closing also cancels on the server, including when a writer is stuck.
	if r.writeMu.TryLock() {
		r.sentEOF = true
		if r.c.SetWriteDeadline(time.Now().Add(100*time.Millisecond)) == nil {
			_ = writeJSON(r.c, control{Kind: "cancel", ID: r.id})
		}
		r.writeMu.Unlock()
	}
	r.close()
	return nil
}

func (r *remoteCall) Recv() (Event, error) {
	if r.terminal {
		return Event{}, io.EOF
	}
	t, b, err := protocol.ReadBoundedFrame(r.c)
	if err != nil {
		r.close()
		return Event{}, ErrOutcomeUnknown
	}
	r.seq++
	e := Event{Seq: r.seq, Data: b}
	switch t {
	case protocol.FrameData:
		e.Kind = "data"
	case protocol.FrameStdout:
		e.Kind = "stdout"
	case protocol.FrameStderr:
		e.Kind = "stderr"
	case protocol.FrameJSON:
		r.close()
		var m control
		if protocol.DecodeStrict(b, &m) != nil || m.ID != r.id {
			return Event{}, ErrOutcomeUnknown
		}
		r.terminal = true
		switch {
		case m.Kind == "result" && m.Code == "" && m.Detail == "" && json.Valid(m.Result):
			e.Kind, e.Data = "result", m.Result
		case m.Kind == "error" && m.Code == "device_error" && m.Detail != "" && len(m.Result) == 0:
			e.Kind, e.Data = "error", []byte(m.Detail)
		case m.Kind == "error" && m.Code == ErrOutcomeUnknown.Error():
			return Event{}, ErrOutcomeUnknown
		case m.Kind == "error" && m.Code != "" && m.Detail == "" && len(m.Result) == 0:
			e.Kind, e.Data = "error", []byte(remoteError(m.Code).Error())
		default:
			return Event{}, ErrOutcomeUnknown
		}
	}
	return e, nil
}
