package pluginhost

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"sync"

	"wanctl/internal/protocol"
)

// All stream state except writer serialization is protected by mux.mu.
// Bounded bytes.Buffer coalesces tiny packets without a per-packet queue.
type muxStream struct {
	ctx                        context.Context
	mux                        *Mux
	id                         uint32
	request                    OpenRequest
	writeMu                    sync.Mutex
	buf                        bytes.Buffer
	sendCredit, recvCredit     uint32
	sendSeq, recvSeq           uint64
	ready, localFin, remoteFin bool
	peerClosed                 bool
	changed, done              chan struct{}
	stop                       func() bool
	cancel                     context.CancelFunc
	err                        error
}

func (s *muxStream) Context() context.Context { return s.ctx }

func (m *Mux) streamLocked(ctx context.Context, id uint32, r OpenRequest) *muxStream {
	ctx, cancel := context.WithDeadline(ctx, r.Deadline)
	s := &muxStream{ctx: ctx, mux: m, id: id, request: r, recvCredit: windowSize,
		changed: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	s.stop = context.AfterFunc(ctx, func() { s.end("cancel", "", ctx.Err()) })
	m.streams[id] = s
	return s
}

func (s *muxStream) signalLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *muxStream) waitLocked() {
	ch := s.changed
	s.mux.mu.Unlock()
	<-ch
	s.mux.mu.Lock()
}

func (s *muxStream) finishLocked(err error) {
	if s.err != nil {
		return
	}
	s.err = err
	s.stop()
	s.cancel()
	close(s.done)
	s.signalLocked()
}

func (s *muxStream) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	m := s.mux
	m.mu.Lock()
	for s.err == nil && s.buf.Len() == 0 && !s.remoteFin {
		s.waitLocked()
	}
	if s.err != nil && s.err != io.EOF {
		m.mu.Unlock()
		return 0, s.err
	}
	n, err := s.buf.Read(b)
	// Account only bytes actually consumed, batching small reads. At most
	// maxStreams*windowSize bytes of unread payload can be held by this mux.
	consumed := windowSize - s.recvCredit - uint32(s.buf.Len())
	if !s.remoteFin && consumed >= windowSize/2 {
		s.recvCredit += consumed
		err = m.controlLocked(envelope{SID: s.id, Op: "window", Credit: consumed})
		if err != nil {
			m.mu.Unlock()
			m.shutdown(err)
			return n, err
		}
	}
	m.mu.Unlock()
	return n, err
}

func (s *muxStream) Write(b []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	m := s.mux
	written := 0
	for len(b) > 0 {
		m.mu.Lock()
		for s.err == nil && !s.localFin && s.sendCredit == 0 {
			s.waitLocked()
		}
		if s.err != nil || s.localFin {
			err := s.err
			if err == nil || err == io.EOF {
				err = io.ErrClosedPipe
			}
			m.mu.Unlock()
			return written, err
		}
		n := min(len(b), int(s.sendCredit), protocol.MaxChunk-dataHeader)
		s.sendCredit -= uint32(n)
		s.sendSeq++
		body := make([]byte, dataHeader+n)
		binary.BigEndian.PutUint32(body, s.id)
		binary.BigEndian.PutUint64(body[4:], s.sendSeq)
		copy(body[dataHeader:], b[:n])
		m.mu.Unlock()
		p := packet{kind: protocol.FrameData, payload: body, stream: s, sent: make(chan error, 1)}
		select {
		case m.data <- p:
		case <-s.done:
			return written, s.err
		}
		select {
		case err := <-p.sent:
			if err != nil {
				return written, ErrUnknown
			}
		case <-s.done:
			return written, s.err
		}
		written += n
		b = b[n:]
	}
	return written, nil
}

func (s *muxStream) CloseWrite() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	m := s.mux
	m.mu.Lock()
	if s.localFin {
		m.mu.Unlock()
		return nil
	}
	if s.err != nil {
		m.mu.Unlock()
		return s.err
	}
	s.localFin = true
	err := m.controlLocked(envelope{SID: s.id, Op: "fin"})
	m.mu.Unlock()
	if err != nil {
		m.shutdown(err)
	}
	return err
}

func (s *muxStream) end(op string, code Code, cause error) error {
	m := s.mux
	m.mu.Lock()
	if s.err != nil {
		m.mu.Unlock()
		return nil
	}
	if op == "close" && (!s.localFin || !s.remoteFin || s.buf.Len() != 0) {
		op = "cancel"
		cause = ErrReset
	}
	s.finishLocked(cause)
	err := m.controlLocked(envelope{SID: s.id, Op: op, Code: code})
	m.mu.Unlock()
	if err != nil {
		m.shutdown(err)
	}
	return err
}

func (s *muxStream) Close() error { return s.end("close", "", io.EOF) }

func (s *muxStream) Reset(code Code) error {
	if !validCode(code) {
		return ErrProtocol
	}
	return s.end("reset", code, ErrReset)
}

// WaitClosed distinguishes the peer's terminal close from a directional
// FIN or a broken carrier. The caller must first half-close and drain. A
// local Close is not evidence of remote cleanup.
func WaitClosed(ctx context.Context, stream Stream) error {
	s, ok := stream.(*muxStream)
	if !ok {
		return ErrDenied
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
	}
	s.mux.mu.Lock()
	defer s.mux.mu.Unlock()
	if s.err == io.EOF && s.peerClosed && s.buf.Len() == 0 {
		return nil
	}
	return ErrUnknown
}
