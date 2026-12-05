// Package wsconn adapts a coder/websocket connection into a net.Conn so the
// existing TLS handshake and framed protocol can run unchanged over a relayed
// WebSocket instead of a raw TCP socket.
package wsconn

import (
	"context"
	"net"
	"net/http"
	"sync"

	"wanctl/internal/protocol"

	"github.com/coder/websocket"
)

// MaxMessageBytes bounds one WebSocket message (protocol.MaxFrame + TLS record overhead).
const MaxMessageBytes = protocol.MaxFrame + 64<<10

// Dial opens a ws:// or wss:// connection as a binary net.Conn; resp exposes
// handshake headers/status. The conn intentionally outlives ctx (see CloseOnCancel).
func Dial(ctx context.Context, url string, header http.Header) (net.Conn, *http.Response, error) {
	return DialWith(ctx, url, header, nil)
}

// DialWith is Dial with an explicit *http.Client (nil uses http.DefaultClient).
func DialWith(ctx context.Context, url string, header http.Header, hc *http.Client) (net.Conn, *http.Response, error) {
	c, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header, HTTPClient: hc})
	if err != nil {
		return nil, resp, err
	}
	return netConn(c), resp, nil
}

// FromAccepted wraps a server-side accepted websocket into a net.Conn.
func FromAccepted(ctx context.Context, c *websocket.Conn) net.Conn { return netConn(c) }

// netConn wraps c with context.Background() so caller dial deadlines do not kill
// the established conn; SetReadLimit must run after websocket.NetConn lifts it.
func netConn(c *websocket.Conn) net.Conn {
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	c.SetReadLimit(MaxMessageBytes)
	return nc
}

// CloseOnCancel closes nc when ctx is canceled (since netConn uses Background).
// Always call stop when done with nc to release the watcher goroutine.
func CloseOnCancel(ctx context.Context, nc net.Conn) (stop func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = nc.Close()
		case <-done:
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}
