package clientd

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
)

const maxDesktopCandidates = 64

type desktopArgs struct {
	Intent string `json:"intent"`
}

func (s Start) desktopRequest() (pluginhost.OpenRequest, error) {
	var a desktopArgs
	owner, id, ok := strings.Cut(s.Target, "/")
	if !ok || owner == "" || id == "" || strings.Contains(id, "/") || !pluginhost.DesktopNonce(s.ID) ||
		s.BudgetMS == 0 || time.Duration(s.BudgetMS)*time.Millisecond > pluginhost.DesktopTTL ||
		protocol.DecodeStrict(s.Args, &a) != nil {
		return pluginhost.OpenRequest{}, ErrProtocol
	}
	r := pluginhost.OpenRequest{RequestID: s.ID, Plugin: "remote-desktop", Resource: "synthetic"}
	if intent, ok := strings.CutPrefix(a.Intent, "display_"); ok {
		r.Resource = "display"
		a.Intent = intent
	}
	switch a.Intent {
	case "view":
		r.Method = "view"
	case "human", "ai":
		r.Method = "control"
		r.Resource += "/" + a.Intent
	default:
		return pluginhost.OpenRequest{}, ErrProtocol
	}
	return r, nil
}

// Authenticate the exact canonical selection before sending IPC accepted.
// A new client is intentional: neither peer cache nor pooled RPC sessions
// may satisfy a live authorization check. No operation has been dialed yet.
func (ep endpoint) prepareDesktop(ctx context.Context, key PoolKey, s Start) (handler, error) {
	r, err := s.desktopRequest()
	if err != nil {
		return nil, err
	}
	c, devices, err := ep.desktopClient(ctx, nil)
	if err != nil {
		return nil, pluginhost.ErrDenied
	}
	var selection client.DesktopDevice
	for _, device := range devices {
		if device.Target == s.Target {
			selection = device
			break
		}
	}
	if selection.Target == "" || r.IsDisplay() && !selection.Display || !r.IsDisplay() && !selection.Synthetic {
		return nil, pluginhost.ErrDenied
	}
	current := func() bool {
		now, err := ep.snapshot()
		return err == nil && now == key
	}
	if !current() {
		return nil, ErrStale
	}
	return func(ctx context.Context, _ *client.SessionPool, s Start, in <-chan []byte, emit func(Event) error) (json.RawMessage, error) {
		conn, err := c.DialExtension(ctx, selection.Target, selection)
		if err != nil {
			return nil, pluginhost.ErrDenied
		}
		mux, err := pluginhost.NewMux(ctx, conn, true)
		if err != nil {
			return nil, err
		}
		defer mux.Close()
		if !current() {
			return nil, ErrStale
		}
		r.Deadline = s.deadline(ctx)
		stream, err := mux.Open(ctx, r)
		if err != nil {
			if errors.Is(err, pluginhost.ErrCooldown) {
				return nil, pluginhost.ErrCooldown
			}
			if errors.Is(err, pluginhost.ErrDenied) {
				return nil, pluginhost.ErrDenied
			}
			return nil, ErrOutcomeUnknown
		}
		defer stream.Close()
		if err := relaySignals(ctx, stream, s.ID, in, emit); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"ok":true}`), nil
	}, nil
}

// Only the flat signaling vocabulary crosses an extension. Never interpret
// an input event, a video packet or a controller-supplied resource here.
type desktopSignal struct {
	Op         string `json:"op"`
	Session    string `json:"session"`
	Generation uint32 `json:"generation"`
	SDP        string `json:"sdp,omitempty"`
	Candidate  string `json:"candidate,omitempty"`
	Mid        string `json:"sdpMid,omitempty"`
	Line       uint16 `json:"sdpMLineIndex,omitempty"`
}

type signalFrames struct {
	id                      string
	toDevice                bool
	started, ended, stopped bool
	candidates              int
	pending                 bytes.Buffer
}

func (f *signalFrames) accept(b []byte) bool {
	var s desktopSignal
	if f.stopped || protocol.DecodeStrict(b, &s) != nil || s.Session != f.id || s.Generation != 1 {
		return false
	}
	bare := s.Candidate == "" && s.Mid == "" && s.Line == 0
	if f.toDevice && s.Op == "stop" && bare && s.SDP == "" {
		f.stopped = true
		return true
	}
	if !f.started {
		want := "answer"
		if f.toDevice {
			want = "offer"
		}
		f.started = s.Op == want && bare && strings.HasPrefix(s.SDP, "v=0")
		return f.started
	}
	if f.ended || s.SDP != "" {
		return false
	}
	switch s.Op {
	case "end":
		f.ended = true
		return bare
	case "trickle-ice":
		f.candidates++
		return f.candidates <= maxDesktopCandidates && strings.HasPrefix(s.Candidate, "candidate:") && len(s.Candidate) <= 4096 &&
			len(s.Mid) <= 64 && !strings.ContainsAny(s.Candidate+s.Mid, "\x00\r\n")
	}
	return false
}

// A type-5 chunk can split a header, split a body or contain many frames.
// Validate whole signals, then forward the original bytes without rewriting.
func (f *signalFrames) feed(data []byte, send func([]byte) error) error {
	if len(data) == 0 || len(data) > protocol.MaxChunk || f.stopped {
		return ErrProtocol
	}
	f.pending.Write(data)
	for f.pending.Len() >= 5 {
		h := f.pending.Bytes()
		n := binary.BigEndian.Uint32(h[1:])
		if h[0] != byte(protocol.FrameJSON) || n == 0 || n > protocol.MaxControl {
			return ErrProtocol
		}
		if f.pending.Len() < 5+int(n) {
			break
		}
		frame := f.pending.Next(5 + int(n))
		if !f.accept(frame[5:]) || f.stopped && f.pending.Len() != 0 {
			return ErrProtocol
		}
		if err := send(frame); err != nil {
			return err
		}
	}
	return nil
}

func relaySignals(ctx context.Context, s pluginhost.Stream, id string, in <-chan []byte, emit func(Event) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sent := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				sent <- ctx.Err()
				return
			case data, ok := <-in:
				if !ok {
					// readInput closes only on a validated stop plus FIN.
					sent <- s.CloseWrite()
					return
				}
				if _, err := s.Write(data); err != nil {
					sent <- err
					return
				}
			}
		}
	}()
	received := make(chan error, 1)
	go func() {
		f := signalFrames{id: id}
		buf := make([]byte, 32<<10)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				if e := f.feed(buf[:n], func(frame []byte) error { return emit(Event{Kind: "data", Data: frame}) }); e != nil {
					received <- e
					return
				}
			}
			if err != nil {
				if err == io.EOF && f.pending.Len() == 0 {
					err = pluginhost.WaitClosed(ctx, s)
				}
				received <- err
				return
			}
		}
	}()
	for sent != nil || received != nil {
		var err error
		select {
		case err = <-sent:
			sent = nil
		case err = <-received:
			received = nil
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err != nil {
			cancel()
			_ = s.Reset(pluginhost.Cancelled)
			if sent != nil {
				<-sent
			}
			if received != nil {
				<-received
			}
			return ErrOutcomeUnknown
		}
	}
	return nil
}
