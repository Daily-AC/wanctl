package pluginhost

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"wanctl/internal/protocol"
)

const (
	extVersion = 1
	maxStreams = 16
	windowSize = 256 << 10
	dataHeader = 12
)

var (
	ErrUnsupported = errors.New("extension_unsupported")
	ErrProtocol    = errors.New("invalid_extension_frame")
	ErrUnknown     = errors.New("outcome_unknown")
	ErrReset       = errors.New("extension_reset")
	ErrBusy        = errors.New("busy")
)

type identity struct {
	id, version string
	api         int
	display     string
}

type greeting struct {
	Display    string `json:"display,omitempty"`
	Capture    string `json:"display_capture,omitempty"`
	Monitor    string `json:"physical_monitor,omitempty"`
	Error      string `json:"error,omitempty"`
	SID        uint32 `json:"sid"`
	Op         string `json:"op"`
	Versions   []int  `json:"versions,omitempty"`
	ExtVersion int    `json:"ext_version,omitempty"`
	ID         string `json:"id,omitempty"`
	Version    string `json:"version,omitempty"`
	HostAPI    int    `json:"host_api,omitempty"`
}

func exchange(rw io.ReadWriteCloser, initiator bool, id identity, first []byte) error {
	send := func(hello bool) error {
		g := greeting{ID: id.id, Version: id.version, HostAPI: id.api}
		if hello {
			g.Display = id.display
			g.Op = "ext_hello"
			g.Versions = []int{extVersion}
		} else {
			g.Op = "ext_ok"
			g.ExtVersion = extVersion
		}
		b, err := json.Marshal(g)
		if err != nil {
			return err
		}
		return protocol.WriteBoundedFrame(rw, protocol.FrameJSON, b)
	}
	if initiator {
		if err := send(true); err != nil {
			return err
		}
	}
	b := first
	if b == nil {
		t, body, err := protocol.ReadBoundedFrame(rw)
		if err != nil {
			return err
		}
		if t != protocol.FrameJSON {
			return ErrUnsupported
		}
		b = body
	}
	var g greeting
	if protocol.DecodeStrict(b, &g) != nil || g.SID != 0 ||
		g.ID != id.id || g.Version != id.version || g.HostAPI != id.api {
		if initiator && id.id == "" {
			var reply protocol.Message
			if protocol.DecodeStrict(b, &reply) == nil && reply.Kind == protocol.KindReject {
				switch reply.Reason {
				case ErrPrivilegedHostDisabled.Error():
					return ErrPrivilegedHostDisabled
				case ErrDenied.Error():
					return ErrDenied
				}
			}
		}
		return ErrUnsupported
	}
	if g.Display != "" || g.Error != "" {
		return ErrDenied
	}
	if id.display != "" {
		if !initiator || id.id != "remote-desktop" || g.Capture != "h264" ||
			id.display == "control" && g.Monitor != "active" || id.display != "control" && g.Monitor != "" {
			return ErrDenied
		}
	} else if g.Capture != "" || g.Monitor != "" {
		return ErrUnsupported
	}
	if initiator {
		if g.Op != "ext_ok" || g.ExtVersion != extVersion || len(g.Versions) != 0 {
			return ErrUnsupported
		}
		return nil
	}
	if g.Op != "ext_hello" || !slices.Contains(g.Versions, extVersion) || g.ExtVersion != 0 {
		return ErrUnsupported
	}
	return send(false)
}

type envelope struct {
	Reason     Cause  `json:"reason,omitempty"`
	V          int    `json:"v"`
	SID        uint32 `json:"sid"`
	Op         string `json:"op"`
	RequestID  string `json:"request_id,omitempty"`
	Plugin     string `json:"plugin,omitempty"`
	Method     string `json:"method,omitempty"`
	Resource   string `json:"resource,omitempty"`
	Bind       string `json:"bind,omitempty"`
	DeadlineMS uint32 `json:"deadline_ms,omitempty"`
	Credit     uint32 `json:"credit,omitempty"`
	Code       Code   `json:"code,omitempty"`
}

type packet struct {
	kind    protocol.FrameType
	payload []byte
	stream  *muxStream
	sent    chan error
}

// Mux takes exclusive ownership of a dedicated connection. Never hand a
// negotiated connection back to the ordinary sequential RPC pool.
type Mux struct {
	rw             io.ReadWriteCloser
	peer           Peer
	mu             sync.Mutex
	lastFrame      time.Time
	streams        map[uint32]*muxStream
	next, remote   uint32
	hostSide       bool
	incoming       chan *muxStream
	controls, data chan packet
	done, closed   chan struct{}
	stop           func() bool
	err            error
}

// NewMux negotiates v1 on an already authenticated channel. ctx governs the
// entire connection. Failure closes it, including an ordinary legacy OK.
func NewMux(ctx context.Context, rw io.ReadWriteCloser, initiator bool) (*Mux, error) {
	return newMux(ctx, rw, initiator, identity{}, nil, Peer{})
}

// AcceptMux completes the negotiation when the agent's TLS dispatcher has
// already consumed the first bounded JSON frame. No second reader or legacy
// request loop ever runs on this connection.
func AcceptMux(ctx context.Context, rw io.ReadWriteCloser, first []byte, peer Peer) (*Mux, error) {
	if len(first) == 0 || len(first) > protocol.MaxControl || peer.fingerprint == "" {
		rw.Close()
		return nil, ErrDenied
	}
	return newMux(ctx, rw, false, identity{}, first, peer)
}

func newMux(ctx context.Context, rw io.ReadWriteCloser, initiator bool, id identity, first []byte, peer Peer) (*Mux, error) {
	timeout := 3 * time.Second
	if id.id != "" {
		// A child also pays cold native image loading and initialization.
		timeout = 5 * time.Second
	}
	hs, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := context.AfterFunc(hs, func() { rw.Close() })
	err := exchange(rw, initiator, id, first)
	if !stop() || err != nil || hs.Err() != nil {
		rw.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if initiator && id.id == "" && err != ErrDenied && err != ErrPrivilegedHostDisabled {
			// Legacy agents can silently close on an unknown first greeting.
			// No operation has been submitted and there is no downgrade.
			return nil, ErrUnsupported
		}
		if hs.Err() != nil {
			return nil, hs.Err()
		}
		return nil, err
	}
	m := &Mux{
		rw: rw, peer: peer, lastFrame: time.Now(), streams: make(map[uint32]*muxStream), next: 2, remote: 1, hostSide: initiator && id.id != "",
		incoming: make(chan *muxStream, maxStreams), controls: make(chan packet, 8*maxStreams),
		data: make(chan packet, maxStreams), done: make(chan struct{}), closed: make(chan struct{}),
	}
	if initiator {
		m.next, m.remote = 1, 2
	}
	m.mu.Lock()
	m.stop = context.AfterFunc(ctx, func() { m.shutdown(ctx.Err()) })
	m.mu.Unlock()
	go m.readLoop()
	go m.writeLoop()
	if id.id == "" && (initiator || peer.session != "") {
		go m.watchPeer()
	}
	return m, nil
}

// A long-poll carrier can remain open after a process dies without sending
// /h/close. Probe an otherwise silent mTLS peer using SID zero. Neither
// probes nor replies refresh a forwarded socket's idle budget.
func (m *Mux) watchPeer() {
	const interval = time.Second
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-timer.C:
		}
		m.mu.Lock()
		idle := time.Since(m.lastFrame)
		next := interval
		var err error
		switch {
		case idle >= 3*interval:
			err = ErrUnknown
		case idle >= interval:
			err = m.controlLocked(envelope{Op: "ping"})
		default:
			next = interval - idle
		}
		m.mu.Unlock()
		if err != nil {
			m.shutdown(err)
			return
		}
		timer.Reset(next)
	}
}

// A desktop's media transport is independent of signaling. In particular,
// a crashed HTTP controller cannot send /h/close. Probe only live desktop
// sessions at the policy check cadence. The probe never carries input or
// media and a missed deadline cannot extend an input lease.
func (s *muxStream) desktopAlive(accepted time.Time) bool {
	m := s.mux
	m.mu.Lock()
	defer m.mu.Unlock()
	last := m.lastFrame
	if last.Before(accepted) {
		last = accepted
	}
	silent := time.Since(last)
	if s.err != nil || silent >= 5*ruleCheckPeriod {
		return false
	}
	return silent < ruleCheckPeriod || m.controlLocked(envelope{Op: "ping"}) == nil
}

// Done is the immediate cancellation signal. Close also joins the underlying
// carrier close, so a short-lived CLI cannot exit before the relay sees EOF.
func (m *Mux) Close() error {
	m.shutdown(io.ErrClosedPipe)
	<-m.closed
	return nil
}

func (m *Mux) Done() <-chan struct{} { return m.done }

func (m *Mux) shutdown(err error) {
	m.mu.Lock()
	if m.err != nil {
		m.mu.Unlock()
		return
	}
	m.err = err
	m.stop()
	close(m.done)
	for _, s := range m.streams {
		s.finishLocked(err)
	}
	clear(m.streams)
	m.mu.Unlock()
	m.rw.Close()
	close(m.closed)
}

// Controls preempt the next data packet. Each stream has at most one data
// packet in flight, so the FIFO cannot be monopolized by one large write.
func (m *Mux) writeLoop() {
	for {
		var p packet
		select {
		case <-m.done:
			return
		case p = <-m.controls:
		default:
			select {
			case <-m.done:
				return
			case p = <-m.controls:
			case p = <-m.data:
			}
		}
		if p.stream != nil {
			select {
			case <-p.stream.done:
				continue
			default:
			}
		}
		err := protocol.WriteBoundedFrame(m.rw, p.kind, p.payload)
		if p.sent != nil {
			p.sent <- err
		}
		if err != nil {
			m.shutdown(ErrUnknown)
			return
		}
	}
}

// Never block the sole read loop behind a wedged writer. The bounded queue
// covers every live stream's lifecycle and outstanding window notifications.
func (m *Mux) controlLocked(e envelope) error {
	if m.err != nil {
		return m.err
	}
	e.V = extVersion
	body, err := json.Marshal(e)
	if err != nil || len(body) > protocol.MaxControl {
		return ErrProtocol
	}
	select {
	case m.controls <- packet{kind: protocol.FrameJSON, payload: body}:
		return nil
	default:
		return ErrProtocol
	}
}

func (m *Mux) readLoop() {
	for {
		t, b, err := protocol.ReadBoundedFrame(m.rw)
		if err != nil {
			if errors.Is(err, protocol.ErrBadFrame) {
				m.shutdown(ErrProtocol)
			} else {
				m.shutdown(ErrUnknown)
			}
			return
		}
		m.mu.Lock()
		if m.err != nil {
			m.mu.Unlock()
			return
		}
		m.lastFrame = time.Now()
		switch t {
		case protocol.FrameJSON:
			var e envelope
			if protocol.DecodeStrict(b, &e) != nil || e.V != extVersion {
				err = ErrProtocol
			} else {
				err = m.receiveLocked(e)
			}
		case protocol.FrameData:
			err = m.dataLocked(b)
		default:
			err = ErrProtocol
		}
		m.mu.Unlock()
		if err != nil {
			m.shutdown(err)
			return
		}
	}
}

func (m *Mux) dataLocked(b []byte) error {
	if len(b) <= dataHeader {
		return ErrProtocol
	}
	sid, seq := binary.BigEndian.Uint32(b), binary.BigEndian.Uint64(b[4:])
	s := m.streams[sid]
	data := b[dataHeader:]
	if s == nil || !s.ready || s.remoteFin || seq != s.recvSeq+1 || uint32(len(data)) > s.recvCredit {
		return ErrProtocol
	}
	s.recvSeq = seq
	s.recvCredit -= uint32(len(data))
	if s.err == nil {
		s.buf.Write(data)
		s.signalLocked()
	}
	return nil
}

func (m *Mux) receiveLocked(e envelope) error {
	shape := envelope{V: extVersion, Op: e.Op, SID: e.SID}
	if e.SID == 0 {
		if e != shape {
			return ErrProtocol
		}
		switch e.Op {
		case "ping":
			return m.controlLocked(envelope{Op: "pong"})
		case "pong":
			return nil
		default:
			return ErrProtocol
		}
	}
	if e.Op == "open" {
		if e.Reason != "" || m.hostSide || m.remote > ^uint32(0)-2 || e.SID != m.remote || e.Code != "" || e.DeadlineMS == 0 || time.Duration(e.DeadlineMS)*time.Millisecond > maxGrant ||
			e.Credit == 0 || e.Credit > windowSize || len(m.streams) >= maxStreams || len(m.incoming) >= maxStreams ||
			!validOpen(e.RequestID, e.Plugin, e.Method, e.Resource) {
			return ErrProtocol
		}
		m.remote += 2
		r := OpenRequest{streamID: e.SID, RequestID: e.RequestID, Plugin: e.Plugin, Method: e.Method, Resource: e.Resource,
			Deadline: time.Now().Add(time.Duration(e.DeadlineMS) * time.Millisecond)}
		if e.Bind != "" {
			bind, err := netip.ParseAddrPort(e.Bind)
			if err != nil || bind.String() != e.Bind || r.Capability() != NetworkConnect {
				return ErrProtocol
			}
			r.Forward = Forward{Mode: "-L", Network: "tcp", Bind: bind}
		}
		s := m.streamLocked(context.Background(), e.SID, r)
		s.sendCredit = e.Credit
		m.incoming <- s
		return nil
	}
	s := m.streams[e.SID]
	if s == nil {
		return ErrProtocol
	}
	// Only a local, negotiated writer can report a release result. Keep
	// that result even when cancel/reset already ended the local stream.
	var writer *process
	if b := s.request.desktop; m.hostSide && b != nil && b.done != nil && b.child != nil && b.child.mux == m {
		writer = b.child
	}
	switch e.Op {
	case "accepted":
		shape.Credit = e.Credit
		if e != shape || s.ready || s.sendCredit != 0 || e.Credit == 0 || e.Credit > windowSize {
			return ErrProtocol
		}
		if writer != nil {
			writer.inputStarted = true
		}
		s.ready = true
		s.sendCredit = e.Credit
	case "input_stopped":
		shape.Reason = e.Reason
		if !m.hostSide || e != shape || !s.ready || s.remoteFin || !s.request.desktop.stopInput(e.Reason) {
			return ErrProtocol
		}
	case "window":
		shape.Credit = e.Credit
		if e != shape || !s.ready || e.Credit == 0 || e.Credit > windowSize-s.sendCredit {
			return ErrProtocol
		}
		s.sendCredit += e.Credit
	case "fin":
		if e != shape || !s.ready || s.remoteFin {
			return ErrProtocol
		}
		s.remoteFin = true
	case "cancel", "reset", "close":
		terminal := ErrReset
		if e.Op == "close" {
			if s.err == nil && (!s.localFin || !s.remoteFin) {
				return ErrProtocol
			}
			terminal = io.EOF
		} else if e.Op == "reset" {
			if !validCode(e.Code) {
				return ErrProtocol
			}
			shape.Code = e.Code
			if e.Code == PhysicalCooldown {
				terminal = errors.Join(ErrReset, ErrCooldown)
			} else if e.Code == Denied {
				terminal = errors.Join(ErrReset, ErrDenied)
			}
		}
		if e != shape {
			return ErrProtocol
		}
		if writer != nil && s.ready && e.Op == "reset" && e.Code == Failed {
			writer.releaseFailed = true
		}
		// A terminal packet is acknowledged once. Retaining the SID until
		// then permits only already-in-flight data, within the original grant.
		delete(m.streams, e.SID)
		if s.err == nil {
			s.peerClosed = e.Op == "close"
			s.finishLocked(terminal)
			return m.controlLocked(envelope{SID: e.SID, Op: "close"})
		}
		return nil
	default:
		return ErrProtocol
	}
	s.signalLocked()
	return nil
}

func validOpen(id, plugin, method, resource string) bool {
	return id != "" && len(id) <= 128 && capability(plugin, method) != "" && resource != "" && len(resource) <= 512 &&
		utf8.ValidString(id) && utf8.ValidString(resource) && strings.IndexFunc(id, unicode.IsControl) < 0 && strings.IndexFunc(resource, unicode.IsControl) < 0
}

func validCode(code Code) bool {
	return code == PhysicalCooldown || code == Denied || code == Cancelled || code == Revoked || code == Failed
}

// Open binds a request to a fresh, monotonically increasing SID of our
// parity. Cancellation or deadline expiry resets only that stream.
func (m *Mux) Open(ctx context.Context, r OpenRequest) (Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if until, ok := ctx.Deadline(); ok && until.Before(r.Deadline) {
		r.Deadline = until
	}
	left := time.Until(r.Deadline)
	if !validOpen(r.RequestID, r.Plugin, r.Method, r.Resource) || left < time.Millisecond || left > maxGrant {
		return nil, ErrDenied
	}
	if r.Forward != (Forward{}) && (r.Capability() != NetworkConnect || !r.Forward.LocalTCP()) {
		return nil, ErrDenied
	}
	m.mu.Lock()
	if m.err != nil {
		m.mu.Unlock()
		return nil, m.err
	}
	if len(m.streams) >= maxStreams || m.next > ^uint32(0)-2 {
		m.mu.Unlock()
		return nil, ErrBusy
	}
	sid := m.next
	m.next += 2
	s := m.streamLocked(ctx, sid, r)
	bind := ""
	if r.Forward.Bind.IsValid() {
		bind = r.Forward.Bind.String()
	}
	err := m.controlLocked(envelope{Op: "open", SID: sid, Plugin: r.Plugin, Method: r.Method, RequestID: r.RequestID, Resource: r.Resource, Bind: bind,
		DeadlineMS: uint32(left / time.Millisecond), Credit: windowSize})
	if err != nil {
		m.mu.Unlock()
		m.shutdown(err)
		return nil, err
	}
	for !s.ready && s.err == nil {
		s.waitLocked()
	}
	err = s.err
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Accept releases the first byte of receive credit. The request still needs
// a Gate grant before attaching a plugin or using any device capability.
func (m *Mux) Accept(ctx context.Context) (OpenRequest, Stream, error) {
	r, stream, err := m.Pending(ctx)
	if err != nil {
		return OpenRequest{}, nil, err
	}
	if err := stream.(*muxStream).accept(); err != nil {
		return OpenRequest{}, nil, err
	}
	return r, stream, nil
}

// Pending withholds all receive credit. A tunnel must authorize and dial its
// numeric destination before the controller can report a successful CONNECT.
func (m *Mux) Pending(ctx context.Context) (OpenRequest, Stream, error) {
	for {
		select {
		case <-ctx.Done():
			return OpenRequest{}, nil, ctx.Err()
		case <-m.done:
			return OpenRequest{}, nil, m.err
		case s := <-m.incoming:
			m.mu.Lock()
			if s.err != nil {
				m.mu.Unlock()
				continue
			}
			m.mu.Unlock()
			return s.request, s, nil
		}
	}
}

func (s *muxStream) accept() error {
	m := s.mux
	m.mu.Lock()
	if s.err != nil || s.ready || s.ctx.Err() != nil {
		m.mu.Unlock()
		return ErrReset
	}
	s.ready = true
	err := m.controlLocked(envelope{SID: s.id, Op: "accepted", Credit: windowSize})
	m.mu.Unlock()
	if err != nil {
		m.shutdown(err)
	}
	return err
}
