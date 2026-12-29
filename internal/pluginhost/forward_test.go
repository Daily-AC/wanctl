package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func tcpFixture(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	peer, err := net.DialTCP("tcp4", nil, l.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	socket, err := l.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.Close() })
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	return peer, socket
}

func TestForwardTCPPumpsBothHalves(t *testing.T) {
	a, b := muxPair(t)
	local, remote := openPair(t, t.Context(), a, b)
	peer, socket := tcpFixture(t)
	done := make(chan error, 1)
	go func() { done <- ForwardTCP(t.Context(), socket, local) }()
	if _, err := peer.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := peer.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(remote); err != nil || string(got) != "request" {
		t.Fatalf("request bytes=%d err=%v", len(got), err)
	}
	want := bytes.Repeat([]byte("reply"), windowSize)
	go func() {
		_, _ = remote.Write(want)
		_ = remote.CloseWrite()
		_ = remote.Close()
	}()
	got, err := io.ReadAll(peer)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("truncated final response: got=%d want=%d err=%v", len(got), len(want), err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestForwardTCPLimitsAndRevocation(t *testing.T) {
	for _, mode := range []string{"idle", "bytes", "revoked", "disconnect", "reset", "blocked-writer"} {
		t.Run(mode, func(t *testing.T) {
			a, b := muxPair(t)
			local, remote := openPair(t, t.Context(), a, b)
			peer, socket := tcpFixture(t)
			var allowed atomic.Bool
			allowed.Store(true)
			idle := 4 * time.Second
			if mode == "idle" {
				idle = 25 * time.Millisecond
			}
			limit := int64(8)
			if mode == "blocked-writer" {
				limit = 4 * windowSize
			}
			done := make(chan error, 1)
			go func() { done <- forwardTCP(t.Context(), socket, local, limit, idle, allowed.Load) }()
			switch mode {
			case "bytes":
				if _, err := remote.Write([]byte("12345678")); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(peer, make([]byte, 8)); err != nil {
					t.Fatal(err)
				}
				_, _ = peer.Write([]byte("x"))
			case "revoked":
				allowed.Store(false)
			case "disconnect":
				_ = b.Close()
			case "reset":
				_ = remote.Reset(Cancelled)
			case "blocked-writer":
				go func() { _, _ = peer.Write(make([]byte, 2*windowSize)) }()
				b.mu.Lock()
				for remote.buf.Len() < windowSize && remote.err == nil {
					remote.waitLocked()
				}
				b.mu.Unlock()
				allowed.Store(false)
			}
			select {
			case err := <-done:
				if err == nil || (mode == "bytes" || mode == "idle") && !errors.Is(err, errTunnelLimit) {
					t.Fatalf("unexpected completion: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("forward stuck")
			}
			var data [1]byte
			if _, err := peer.Read(data[:]); err == nil {
				t.Fatal("local socket survived revocation")
			}
		})
	}
}

func TestPendingTunnelWithholdsConnectUntilDeviceDecision(t *testing.T) {
	a, b := muxPair(t)
	req := OpenRequest{
		RequestID: "pending", Plugin: "tunnel", Method: "connect", Resource: "127.0.0.1:443",
		Forward:  Forward{Mode: "-L", Network: "tcp", Bind: netip.MustParseAddrPort("127.0.0.1:8080")},
		Deadline: time.Now().Add(4 * time.Second),
	}
	done := make(chan error, 1)
	go func() { _, err := a.Open(t.Context(), req); done <- err }()
	got, s, err := b.Pending(t.Context())
	if err != nil || got.Forward != req.Forward || got.Resource != req.Resource {
		t.Fatalf("pending forward: %v", err)
	}
	select {
	case <-done:
		t.Fatal("controller received success before a device decision")
	case <-time.After(10 * time.Millisecond):
	}
	s.Reset(Denied)
	if err := <-done; !errors.Is(err, ErrDenied) || !errors.Is(err, ErrReset) {
		t.Fatalf("no explicit policy failure: %v", err)
	}
	_, _ = openPair(t, t.Context(), a, b)
}

func TestUnresponsiveLegacyAgentHasBoundedHandshake(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := NewMux(ctx, a, true); !errors.Is(err, ErrUnsupported) || ctx.Err() != nil {
		t.Fatalf("unresponsive legacy agent: %v", err)
	}
}
