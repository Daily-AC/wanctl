package client

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"sync"

	"wanctl/internal/protocol"
)

// WorkspaceLink belongs to one conversation. It serializes framed requests
// on one authenticated connection; it never retries a possibly delivered
// mutation. Reconnects keep the explicit remote workspace reference.
type WorkspaceLink struct {
	gate       chan struct{}
	mu         sync.Mutex
	conn       *tls.Conn
	key        [32]byte
	closed     bool
	generation uint64
}

func NewWorkspaceLink() *WorkspaceLink                 { return &WorkspaceLink{gate: make(chan struct{}, 1)} }
func (c *Client) UseWorkspaceLink(link *WorkspaceLink) { c.workspaceLink = link }

func (l *WorkspaceLink) Drop() {
	l.mu.Lock()
	l.generation++
	conn := l.conn
	l.conn = nil
	l.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
}

func (l *WorkspaceLink) Close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.Drop()
}

type workspaceExchangeError struct{ cause error }

func (e *workspaceExchangeError) Error() string { return e.cause.Error() }
func (e *workspaceExchangeError) Unwrap() error { return e.cause }

func (l *WorkspaceLink) clearConn(conn *tls.Conn) {
	l.mu.Lock()
	if l.conn == conn {
		l.conn = nil
	}
	l.mu.Unlock()
	conn.Close()
}

func (l *WorkspaceLink) acquireGate(ctx context.Context) (func(), error) {
	select {
	case l.gate <- struct{}{}:
		return func() { <-l.gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *WorkspaceLink) exchange(ctx context.Context, c *Client, ref WorkspaceRef, req protocol.Message) (protocol.Message, error) {
	release, err := l.acquireGate(ctx)
	if err != nil {
		return protocol.Message{}, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return protocol.Message{}, err
	}
	conn, err := l.connFor(ctx, c, ref)
	if err != nil {
		return protocol.Message{}, err
	}
	// Join a firing cancellation before another request can reuse this conn,
	// closing NetConn so TLS close_notify cannot stall on an unresponsive peer.
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { conn.NetConn().Close(); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	if err := protocol.WriteMessage(conn, req); err != nil {
		l.clearConn(conn)
		return protocol.Message{}, &workspaceExchangeError{err}
	}
	res, err := protocol.ReadMessage(conn)
	if err != nil {
		l.clearConn(conn)
		return protocol.Message{}, &workspaceExchangeError{err}
	}
	if res.Kind == protocol.KindReject || ctx.Err() != nil {
		l.clearConn(conn)
	}
	return res, nil
}

func (l *WorkspaceLink) connFor(ctx context.Context, c *Client, ref WorkspaceRef) (*tls.Conn, error) {
	pin, _ := c.known.GetByName(ref.Target)
	b, _ := json.Marshal([]string{c.relayURL, c.transport, c.token, c.id.Fingerprint, c.label, pin.Fingerprint, ref.String()})
	key := sha256.Sum256(b)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, fmt.Errorf("workspace connection is closed")
	}
	conn, generation := l.conn, l.generation
	if conn != nil && l.key != key {
		l.conn = nil
		l.mu.Unlock()
		conn.Close()
		conn = nil
		l.mu.Lock()
	}
	if l.closed || generation != l.generation {
		l.mu.Unlock()
		return nil, fmt.Errorf("workspace connection scope changed")
	}
	l.mu.Unlock()
	if conn == nil {
		var err error
		conn, err = c.connectKind(ctx, ref.Target, protocol.KindWorkspaceHello)
		if err != nil {
			return nil, fmt.Errorf("reusable workspace connection: %w", err)
		}
		l.mu.Lock()
		if l.closed || generation != l.generation {
			l.mu.Unlock()
			conn.Close()
			return nil, fmt.Errorf("workspace connection is closed")
		}
		l.conn, l.key = conn, key
		l.mu.Unlock()
	}
	return conn, nil
}

// Warm pre-dials the link's connection for ref (hello + trust check only).
func (l *WorkspaceLink) Warm(ctx context.Context, c *Client, ref WorkspaceRef) error {
	release, err := l.acquireGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = l.connFor(ctx, c, ref)
	return err
}
