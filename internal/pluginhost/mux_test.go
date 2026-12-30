package pluginhost

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"wanctl/internal/protocol"
)

func openRequest() OpenRequest {
	return OpenRequest{RequestID: "test", Plugin: "remote-desktop", Method: "view", Resource: "display", Deadline: time.Now().Add(10 * time.Second)}
}

func muxPair(t *testing.T) (*Mux, *Mux) {
	return muxPairWithPeer(t, Peer{})
}

func muxPairWithPeer(t *testing.T, peer Peer) (*Mux, *Mux) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	a, b := net.Pipe()
	ch := make(chan *Mux, 1)
	go func() { m, _ := newMux(ctx, b, false, identity{}, nil, peer); ch <- m }()
	first, err := NewMux(ctx, a, true)
	if err != nil {
		t.Fatal(err)
	}
	second := <-ch
	if second == nil {
		t.Fatal("responder negotiation failed")
	}
	t.Cleanup(func() { first.Close(); second.Close() })
	return first, second
}

func openPair(t *testing.T, ctx context.Context, a, b *Mux) (*muxStream, *muxStream) {
	t.Helper()
	opened := make(chan Stream, 1)
	go func() { s, _ := a.Open(ctx, openRequest()); opened <- s }()
	req, other, err := b.Accept(ctx)
	if err != nil || req.RequestID != "test" || req.Resource != "display" {
		t.Fatalf("accept: %v", err)
	}
	s := <-opened
	if s == nil {
		t.Fatal("open failed")
	}
	return s.(*muxStream), other.(*muxStream)
}

func TestExtensionRoundTripFlowAndHalfClose(t *testing.T) {
	a, b := muxPair(t)
	sender, receiver := openPair(t, t.Context(), a, b)
	if sender.id != 1 || receiver.id != sender.id {
		t.Fatal("first SID")
	}
	payload := bytes.Repeat([]byte("test"), windowSize+5)
	completed := make(chan error, 1)
	go func() {
		n, err := sender.Write(payload)
		if err == nil && n != len(payload) {
			err = io.ErrShortWrite
		}
		if err == nil {
			err = sender.CloseWrite()
		}
		completed <- err
	}()
	// Wait for exactly one window to arrive without reading a single byte.
	b.mu.Lock()
	for receiver.buf.Len() < windowSize && receiver.err == nil {
		receiver.waitLocked()
	}
	n := receiver.buf.Len()
	b.mu.Unlock()
	if n != windowSize {
		t.Fatalf("buffered %d, want %d", n, windowSize)
	}
	select {
	case <-completed:
		t.Fatal("writer exceeded credit")
	default:
	}
	// A credit-starved stream must not block a new stream in either direction.
	p, q := openPair(t, t.Context(), b, a)
	if p.id != 2 {
		t.Fatal("responder must use even SIDs")
	}
	if _, err := p.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err := p.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(q); err != nil || string(got) != "ok" {
		t.Fatalf("other stream: %v", err)
	}
	if err := q.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Read(make([]byte, 1)); err != io.EOF {
		t.Fatal(err)
	}
	p.Close()
	q.Close()
	got, err := io.ReadAll(receiver)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("transfer: %d bytes %v", len(got), err)
	}
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Write([]byte("after fin")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal("write after fin")
	}
	if _, err := receiver.Write([]byte("reply")); err != nil {
		t.Fatal(err)
	}
	if err := receiver.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(sender); err != nil || string(got) != "reply" {
		t.Fatalf("reply %q %v", got, err)
	}
	sender.Close()
	receiver.Close()
	again, _ := openPair(t, t.Context(), a, b)
	if again.id != 3 {
		t.Fatal("reused SID")
	}
}

func TestExtensionResetAndDisconnect(t *testing.T) {
	a, b := muxPair(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, peer := openPair(t, ctx, a, b)
	second, other := openPair(t, t.Context(), a, b)
	cancel()
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, ErrReset) {
		t.Fatalf("peer not reset: %v", err)
	}
	if _, err := first.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := other.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	third, last := openPair(t, t.Context(), b, a)
	if err := third.Reset(Revoked); err != nil {
		t.Fatal(err)
	}
	if _, err := last.Read(make([]byte, 1)); !errors.Is(err, ErrReset) {
		t.Fatal(err)
	}
	b.Close()
	if _, err := second.Read(make([]byte, 1)); !errors.Is(err, ErrUnknown) {
		t.Fatalf("disconnect: %v", err)
	}
}

func TestConcurrentExtensionOpenAndLimit(t *testing.T) {
	a, b := muxPair(t)
	var wg sync.WaitGroup
	for i := range maxStreams {
		wg.Go(func() {
			req := openRequest()
			req.RequestID = fmt.Sprint(i)
			p, err := a.Open(t.Context(), req)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := p.Write([]byte(req.RequestID)); err != nil {
				t.Error(err)
			}
			if err := p.CloseWrite(); err != nil {
				t.Error(err)
			}
		})
	}
	for i := range maxStreams {
		r, s, err := b.Accept(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if s.(*muxStream).id != uint32(2*i+1) {
			t.Fatal("out of order")
		}
		got, err := io.ReadAll(s)
		if err != nil || string(got) != r.RequestID {
			t.Fatalf("stream mixup: %q %v", got, err)
		}
	}
	wg.Wait()
	if _, err := a.Open(t.Context(), openRequest()); !errors.Is(err, ErrBusy) {
		t.Fatal("stream limit ignored")
	}
}

func TestExtensionLegacyAndWrongChildRejected(t *testing.T) {
	for _, response := range []string{
		`{"kind":"ok"}`,
		`{"op":"ext_ok","ext_version":2}`,
		`{"op":"ext_ok","sid":1,"ext_version":1}`,
		`{"op":"ext_ok","ext_version":1,"ext_version":1}`,
		`{"op":"ext_ok","ext_version":1,"id":"foreign","version":"1.0.0","host_api":1}`,
	} {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			_, _, _ = protocol.ReadBoundedFrame(b)
			_ = protocol.WriteBoundedFrame(b, protocol.FrameJSON, []byte(response))
		}()
		if _, err := NewMux(t.Context(), a, true); !errors.Is(err, ErrUnsupported) {
			t.Errorf("response %q: %v", response, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	a, b := net.Pipe()
	defer b.Close()
	if _, err := NewMux(ctx, a, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unresponsive handshake: %v", err)
	}
}

func rawMux(t *testing.T) (*Mux, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { b.Close() })
	_ = b.SetDeadline(time.Now().Add(3 * time.Second))
	go func() { _ = exchange(b, true, identity{}, nil) }()
	m, err := NewMux(t.Context(), a, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m, b
}

func rawControl(t *testing.T, c net.Conn, e envelope) {
	t.Helper()
	e.V = extVersion
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteBoundedFrame(c, protocol.FrameJSON, data); err != nil {
		t.Fatal(err)
	}
}

func expectProtocolFailure(t *testing.T, m *Mux) {
	t.Helper()
	select {
	case <-m.done:
		if !errors.Is(m.err, ErrProtocol) {
			t.Fatalf("unexpected failure: %v", m.err)
		}
	case <-time.After(time.Second):
		t.Fatal("malformed frame accepted")
	}
}

func TestExtensionInvalidFrames(t *testing.T) {
	for _, test := range []string{"sid0", "wrong-parity", "unknown", "sequence", "over-credit", "window", "early-data", "empty", "reuse", "after-fin"} {
		t.Run(test, func(t *testing.T) {
			m, c := rawMux(t)
			open := envelope{SID: 1, Op: "open", Credit: windowSize, DeadlineMS: 6000, Plugin: "tunnel", Method: "connect", Resource: "127.0.0.1:80", RequestID: "id"}
			switch test {
			case "sid0":
				open.SID = 0
			case "wrong-parity":
				open.SID = 2
			case "unknown":
				open.Op = "fin"
			}
			rawControl(t, c, open)
			switch test {
			case "sid0", "wrong-parity", "unknown":
				expectProtocolFailure(t, m)
				return
			}
			if test != "early-data" {
				if _, _, err := m.Accept(t.Context()); err != nil {
					t.Fatal(err)
				}
				if _, _, err := protocol.ReadBoundedFrame(c); err != nil {
					t.Fatal(err)
				}
			}
			payload := make([]byte, dataHeader+1)
			binary.BigEndian.PutUint32(payload, 1)
			binary.BigEndian.PutUint64(payload[4:], 1)
			switch test {
			case "window":
				rawControl(t, c, envelope{SID: 1, Op: "window", Credit: 1})
			case "reuse":
				rawControl(t, c, open)
			default:
				switch test {
				case "empty":
					payload = payload[:dataHeader]
				case "sequence":
					payload[11] = 2
				case "after-fin":
					rawControl(t, c, envelope{SID: 1, Op: "fin"})
				case "over-credit":
					if err := protocol.WriteBoundedFrame(c, protocol.FrameData, append(payload, make([]byte, protocol.MaxChunk-len(payload))...)); err != nil {
						t.Fatal(err)
					}
					payload[11] = 2
					payload = append(payload, make([]byte, dataHeader)...)
				}
				if err := protocol.WriteBoundedFrame(c, protocol.FrameData, payload); err != nil {
					t.Fatal(err)
				}
			}
			expectProtocolFailure(t, m)
		})
	}
}

type delayedCarrierClose struct {
	net.Conn
	entered, release chan struct{}
}

func (c *delayedCarrierClose) Close() error {
	close(c.entered)
	<-c.release
	return c.Conn.Close()
}

func TestMuxCloseWaitsForCarrierAfterDisconnect(t *testing.T) {
	a, b := net.Pipe()
	c := &delayedCarrierClose{a, make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(c.release) })
	defer release()
	go func() {
		_ = exchange(b, false, identity{}, nil)
		b.Close()
	}()
	m, err := NewMux(t.Context(), c, true)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.entered:
	case <-time.After(time.Second):
		t.Fatal("carrier did not start closing")
	}
	select {
	case <-m.Done():
	default:
		t.Fatal("stream cancellation waited for carrier shutdown")
	}
	joined := make(chan struct{})
	go func() { m.Close(); close(joined) }()
	select {
	case <-joined:
		t.Fatal("Close returned before pending carrier close finished")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("Close did not return after carrier shutdown")
	}
}
