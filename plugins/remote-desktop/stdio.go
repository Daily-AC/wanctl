package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"wanctl/plugins/remote-desktop/capture"
)

const (
	pluginID           = "remote-desktop"
	pluginVersion      = "1.0.0"
	jsonFrame     byte = 1
	dataFrame     byte = 5
	maxChunk           = 256 << 10
	dataHeader         = 12
)

// The host starts a fresh verified process for each grant. Accept exactly
// its first odd stream, with no extension listener, multiplexed RPC or HTTP.
type hello struct {
	Display    string `json:"display,omitempty"`
	Capture    string `json:"display_capture,omitempty"`
	Monitor    string `json:"physical_monitor,omitempty"`
	Error      string `json:"error,omitempty"`
	Op         string `json:"op"`
	SID        uint32 `json:"sid"`
	Versions   []int  `json:"versions,omitempty"`
	ExtVersion int    `json:"ext_version,omitempty"`
	ID         string `json:"id"`
	Version    string `json:"version"`
	API        int    `json:"host_api"`
}

type openRequest struct {
	V          int    `json:"v"`
	SID        uint32 `json:"sid"`
	Op         string `json:"op"`
	RequestID  string `json:"request_id"`
	Plugin     string `json:"plugin"`
	Method     string `json:"method"`
	Resource   string `json:"resource"`
	DeadlineMS uint32 `json:"deadline_ms"`
	Credit     uint32 `json:"credit"`
}

type envelope struct {
	V      int    `json:"v"`
	SID    uint32 `json:"sid"`
	Op     string `json:"op"`
	Credit uint32 `json:"credit,omitempty"`
	Code   string `json:"code,omitempty"`
}

func (e envelope) validAbort() bool {
	if e.Credit != 0 {
		return false
	}
	switch e.Op {
	case "cancel":
		return e.Code == ""
	case "reset":
		switch e.Code {
		case "denied", "revoked", "cancelled", "failed":
			return true
		}
	}
	return false
}

type stopNotice struct {
	V      int    `json:"v"`
	SID    uint32 `json:"sid"`
	Op     string `json:"op"`
	Reason Cause  `json:"reason,omitempty"`
}

func (w *wire) notifyStop(ctx context.Context, cause Cause) error {
	if cause != PhysicalInput {
		cause = ""
	}
	return w.write(ctx, jsonPacket(stopNotice{1, 1, "input_stopped", cause}))
}

type frame struct {
	kind byte
	data []byte
}

func validSize(kind byte, n uint32) bool {
	return n > 0 && (kind == jsonFrame && n <= maxSignal || kind == dataFrame && n <= maxChunk)
}

func readFrame(r io.Reader) (frame, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return frame{}, err
	}
	n := binary.BigEndian.Uint32(header[1:])
	if !validSize(header[0], n) {
		return frame{}, errProtocol
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		// Even zero payload bytes mean truncation once a header was read.
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return frame{}, err
	}
	return frame{header[0], b}, nil
}

func (f frame) encode() []byte {
	out := binary.BigEndian.AppendUint32([]byte{f.kind}, uint32(len(f.data)))
	return append(out, f.data...)
}

func jsonPacket(value any) frame {
	data, err := json.Marshal(value)
	if err != nil || len(data) > maxSignal {
		return frame{}
	}
	return frame{jsonFrame, data}
}

type wire struct {
	packets chan frame
	// The reader publishes its terminal error before closing packets.
	// Consumers read this only after receiving the channel close.
	readErr error
	writes  chan frame
	result  chan error
}

// The I/O pumps have no authority. The deadline also tears down a peer
// when its host stops reading, even if an OS stdio operation is blocked.
func newWire(ctx context.Context, p stdio) *wire {
	w := &wire{packets: make(chan frame), writes: make(chan frame), result: make(chan error)}
	go func() {
		defer close(w.packets)
		for {
			packet, err := readFrame(p.Reader)
			if err != nil {
				w.readErr = err
				return
			}
			select {
			case w.packets <- packet:
			case <-ctx.Done():
				w.readErr = ctx.Err()
				return
			}
		}
	}()
	go func() {
		for {
			select {
			case f := <-w.writes:
				buf := f.encode()
				n, err := p.Write(buf)
				if err == nil && n != len(buf) {
					err = io.ErrShortWrite
				}
				select {
				case w.result <- err:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return w
}

func (w *wire) write(ctx context.Context, f frame) error {
	if !validSize(f.kind, uint32(len(f.data))) {
		return errProtocol
	}
	select {
	case w.writes <- f:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-w.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *wire) receive(ctx context.Context, dst any) error {
	select {
	case f, ok := <-w.packets:
		if !ok {
			return w.readErr
		}
		if f.kind != jsonFrame {
			return errProtocol
		}
		return strict(f.data, dst)
	case <-ctx.Done():
		return ctx.Err()
	}
}

var noncePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func serve(parent context.Context, p stdio) (result error) {
	lifetime, finish := context.WithCancel(parent)
	defer finish()
	w := newWire(lifetime, p)
	ctx, cancel := context.WithTimeout(lifetime, 5*time.Second)
	defer cancel()
	var h hello
	if err := w.receive(ctx, &h); err != nil {
		return err
	}
	if h.Op != "ext_hello" || h.SID != 0 || h.ExtVersion != 0 ||
		h.ID != pluginID || h.Version != pluginVersion || h.API != 1 || len(h.Versions) != 1 || h.Versions[0] != 1 {
		return errProtocol
	}
	if h.Capture != "" || h.Monitor != "" || h.Error != "" {
		return errProtocol
	}
	reply := hello{Op: "ext_ok", ID: pluginID, Version: pluginVersion, API: 1, ExtVersion: 1}
	d, prepareErr := platformBackend().prepare(h.Display, &reply)
	if prepareErr != nil {
		reply.Error = capabilityCode(prepareErr)
	}
	// The stream takes ownership only after acceptance.
	defer func() {
		if err := d.close(); err != nil {
			result = errors.Join(result, errCleanup, err)
		}
	}()
	if err := w.write(ctx, jsonPacket(reply)); err != nil {
		return err
	}
	if prepareErr != nil || h.Display == "probe" {
		return prepareErr
	}
	var req openRequest
	if err := w.receive(ctx, &req); err != nil {
		return err
	}
	if req.V != 1 || req.SID != 1 || req.Op != "open" || !noncePattern.MatchString(req.RequestID) ||
		req.Plugin != pluginID || req.Credit == 0 || req.Credit > maxChunk || req.DeadlineMS == 0 || req.DeadlineMS > 60000 {
		return errProtocol
	}
	sessionCtx, end := context.WithTimeout(lifetime, time.Duration(req.DeadlineMS)*time.Millisecond)
	defer end()
	var s *session
	var err error
	if d != nil {
		s, err = d.session(sessionCtx, req)
	} else {
		s, err = openSession(sessionCtx, req)
	}
	if err != nil {
		_ = w.write(sessionCtx, jsonPacket(envelope{V: 1, SID: 1, Op: "reset", Code: "denied"}))
		return err
	}
	if err := w.write(sessionCtx, jsonPacket(envelope{V: 1, SID: 1, Op: "accepted", Credit: maxChunk})); err != nil {
		s.source.Close()
		return err
	}
	d = nil
	err = w.stream(sessionCtx, s, req.Credit)
	if err != nil && s.monitor != nil && !errors.Is(err, errCleanup) {
		// Preserve the session error, but distinguish a positively drained
		// writer from an unconfirmed child exit when stdio has already gone.
		return errors.Join(err, errReleased)
	}
	return err
}

func openSession(ctx context.Context, r openRequest) (*session, error) {
	// Without local display negotiation only synthetic grants are valid.
	sink := &syntheticInput{}
	a := newControl(sink.quiesce)
	s := &session{id: r.RequestID, control: a, api: loopbackAPI()}
	if r.Resource == "display" {
		return nil, capture.ErrUnavailable
	}
	s.source = &capture.Synthetic{}
	s.apply = sink.apply
	if r.Method == "view" && r.Resource == "synthetic" {
		return s, nil
	}
	if r.Method != "control" {
		return nil, errDenied
	}
	return approveControl(ctx, r, s, "synthetic/")
}
func approveControl(ctx context.Context, r openRequest, s *session, prefix string) (*session, error) {
	a := s.control
	// pluginhost launches one process per grant. Only the trusted helper
	// knows the monotonic device-wide epoch across these processes. Bind
	// that value to its approved resource, never to an SDP or input field.
	modeName, epochText, ok := strings.Cut(strings.TrimPrefix(r.Resource, prefix), "/")
	mode := Mode(modeName)
	epoch, parseErr := strconv.ParseUint(epochText, 10, 53)
	if !strings.HasPrefix(r.Resource, prefix) || !ok || parseErr != nil || epoch == 0 ||
		epochText != strconv.FormatUint(epoch, 10) || mode != AI && mode != Human {
		return nil, errDenied
	}
	a.epoch = epoch - 1
	expires, ok := ctx.Deadline()
	if !ok {
		return nil, errDenied
	}
	approved, err := a.approve(s.id, mode, a.epoch, expires)
	if err != nil {
		return nil, err
	}
	s.approved = approved
	return s, nil
}

// No OS injection. The synthetic sink is reset synchronously on revocation.
type syntheticInput struct {
	mu   sync.Mutex
	last Input
}

func (s *syntheticInput) apply(ctx context.Context, _ *Lease, e Input) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return errStopped
	}
	s.last = e
	return nil
}

func (s *syntheticInput) quiesce(context.Context, *Lease, Cause) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = Input{}
	return nil
}

// Each nested JSON signal has its own frame header. Extension data may
// split that header, split its body, or coalesce several signals arbitrarily.
type receiver struct {
	seq      uint64
	pending  bytes.Buffer
	consumed uint32
}

func (r *receiver) accept(ctx context.Context, packet []byte, dst chan<- Signal) error {
	if len(packet) <= dataHeader || binary.BigEndian.Uint32(packet) != 1 ||
		binary.BigEndian.Uint64(packet[4:]) != r.seq+1 {
		return errProtocol
	}
	r.seq++
	b := packet[dataHeader:]
	if len(b) > maxChunk-int(r.consumed) {
		return errProtocol
	}
	r.pending.Write(b)
	r.consumed += uint32(len(b))
	for r.pending.Len() >= 5 {
		h := r.pending.Bytes()
		size := binary.BigEndian.Uint32(h[1:])
		if h[0] != jsonFrame || !validSize(h[0], size) {
			return errProtocol
		}
		if r.pending.Len() < 5+int(size) {
			break
		}
		r.pending.Next(5)
		var s Signal
		if strict(r.pending.Next(int(size)), &s) != nil {
			return errProtocol
		}
		select {
		case dst <- s:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (w *wire) stream(parent context.Context, s *session, credit uint32) (result error) {
	ctx, cancel := context.WithCancel(parent)
	in := make(chan Signal, 8)
	out := make(chan Signal, maxCandidates+2)
	var stopped chan Cause
	if s.approved != nil {
		stopped = make(chan Cause, 1)
		var once sync.Once
		s.inputStopped = func(reason Cause, releaseErr error) {
			once.Do(func() { stopped <- reason })
			if releaseErr != nil {
				cancel()
			}
		}
	}
	done := make(chan struct{})
	var sessionErr error
	go func() {
		defer close(done)
		sessionErr = s.run(ctx, in, out)
		cancel()
	}()
	// Every terminal path, including EOF or an interrupted write, joins
	// the lease drain and the final release retry before reporting cleanup.
	finishInput := sync.OnceValue(func() error {
		cancel()
		<-done
		if err := s.display.close(); err != nil {
			return errors.Join(errCleanup, sessionErr, err)
		}
		if sessionErr == context.Canceled {
			return nil
		}
		return sessionErr
	})
	defer func() {
		if err := finishInput(); errors.Is(err, errCleanup) {
			// The host can also detect failure from process exit if this
			// pipe is already closed. Never acknowledge a failed release.
			notify, end := context.WithTimeout(parent, 200*time.Millisecond)
			defer end()
			writeErr := w.write(notify, jsonPacket(envelope{V: 1, SID: 1, Op: "reset", Code: "failed"}))
			if !errors.Is(result, errCleanup) {
				result = errors.Join(result, err)
			}
			if writeErr != nil {
				result = errors.Join(result, writeErr)
			}
		}
	}()
	flushStop := func() error {
		select {
		case cause := <-stopped:
			return w.notifyStop(parent, cause)
		default:
			return nil
		}
	}
	var rx receiver
	var seq uint64
	var pending []byte
	for {
		var ready <-chan Signal
		if len(pending) == 0 {
			ready = out
		}
		if len(pending) > 0 && credit > 0 {
			n := min(len(pending), int(credit), maxChunk-dataHeader)
			seq++
			buf := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(nil, 1), seq)
			f := frame{dataFrame, append(buf, pending[:n]...)}
			if err := w.write(ctx, f); err != nil {
				return err
			}
			credit -= uint32(n)
			pending = pending[n:]
			continue
		}
		select {
		case cause := <-stopped:
			// Notify only the local host. No input data, epoch or new
			// permission is carried by this irrevocable downgrade.
			if err := w.notifyStop(parent, cause); err != nil {
				return err
			}
		case <-done:
			if err := finishInput(); err != nil {
				return err
			}
			if err := flushStop(); err != nil {
				return err
			}
			if sessionErr == nil {
				if rx.pending.Len() != 0 {
					return io.ErrUnexpectedEOF
				}
				return w.finish(parent, false)
			}
			return sessionErr
		case <-parent.Done():
			return parent.Err()
		case signal := <-ready:
			f := jsonPacket(signal)
			if f.kind != jsonFrame {
				return errProtocol
			}
			pending = f.encode()
		case f, ok := <-w.packets:
			if !ok {
				if w.readErr == io.EOF && rx.pending.Len() != 0 {
					return io.ErrUnexpectedEOF
				}
				return w.readErr
			}
			if f.kind == dataFrame {
				if err := rx.accept(ctx, f.data, in); err != nil {
					return err
				}
				if rx.consumed >= maxChunk/2 {
					if err := w.write(ctx, jsonPacket(envelope{V: 1, SID: 1, Op: "window", Credit: rx.consumed})); err != nil {
						return err
					}
					rx.consumed = 0
				}
				continue
			}
			var e envelope
			if strict(f.data, &e) != nil || e.V != 1 {
				return errProtocol
			}
			if e == (envelope{V: 1, Op: "ping"}) {
				if err := w.write(ctx, jsonPacket(envelope{V: 1, Op: "pong"})); err != nil {
					return err
				}
				continue
			}
			if e.SID != 1 {
				return errProtocol
			}
			switch e.Op {
			case "window":
				if e.Code != "" || e.Credit == 0 || e.Credit > maxChunk-credit {
					return errProtocol
				}
				credit += e.Credit
			case "fin":
				if e.Credit != 0 || e.Code != "" {
					return errProtocol
				}
				if rx.pending.Len() != 0 {
					return io.ErrUnexpectedEOF
				}
				if err := finishInput(); err != nil {
					return err
				}
				if err := flushStop(); err != nil {
					return err
				}
				return w.finish(parent, true)
			case "reset", "cancel":
				if !e.validAbort() {
					return errProtocol
				}
				if err := finishInput(); err != nil {
					return err
				}
				return w.write(parent, jsonPacket(envelope{V: 1, SID: 1, Op: "close"}))
			default:
				return errProtocol
			}
		}
	}
}

// A successful half-close must reach the host before the child exits.
// Otherwise the host's sole reader can observe EOF, reset its mux, and
// discard the final response before the bridge has consumed it.
func (w *wire) finish(ctx context.Context, remoteFin bool) error {
	if err := w.write(ctx, jsonPacket(envelope{V: 1, SID: 1, Op: "fin"})); err != nil {
		return err
	}
	for {
		var e envelope
		if err := w.receive(ctx, &e); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if e.V != 1 || e.SID != 1 || e.Credit != 0 {
			return errProtocol
		}
		switch e.Op {
		case "fin":
			if remoteFin || e.Code != "" {
				return errProtocol
			}
			remoteFin = true
			continue
		case "close":
			if !remoteFin || e.Code != "" {
				return errProtocol
			}
		case "reset", "cancel":
			if !e.validAbort() {
				return errProtocol
			}
		default:
			return errProtocol
		}
		return w.write(ctx, jsonPacket(envelope{V: 1, SID: 1, Op: "close"}))
	}
}
