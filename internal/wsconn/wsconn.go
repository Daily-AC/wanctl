// Package wsconn adapts a coder/websocket connection into a net.Conn so the
// existing TLS handshake and framed protocol can run unchanged over a relayed
// WebSocket instead of a raw TCP socket.
package wsconn

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"sync"

	"wanctl/internal/protocol"

	"github.com/coder/websocket"
)

// MaxMessageBytes bounds one WebSocket message (protocol.MaxFrame + TLS record overhead).
const MaxMessageBytes = protocol.MaxFrame + 64<<10

var (
	proxyMu        sync.Mutex
	defaultProxyFn func(*http.Request) (*url.URL, error)
	proxyGen       uint64
	cachedBase     http.RoundTripper
	cachedGen      uint64
	cachedClient   *http.Client
)

// SetDefaultProxyFunc sets the proxy resolver used by Dial/DialWith when no
// explicit *http.Client is provided. Passing nil reverts to http.DefaultTransport's
// proxy behavior (http.ProxyFromEnvironment).
func SetDefaultProxyFunc(fn func(*http.Request) (*url.URL, error)) {
	proxyMu.Lock()
	defaultProxyFn = fn
	proxyGen++
	old := cachedClient
	cachedClient = nil
	proxyMu.Unlock()
	if old != nil {
		if tr, ok := old.Transport.(interface{ CloseIdleConnections() }); ok {
			tr.CloseIdleConnections()
		}
	}
}

func defaultHTTPClient() *http.Client {
	proxyMu.Lock()
	defer proxyMu.Unlock()

	baseRT := http.DefaultTransport
	if cachedClient != nil && cachedBase == baseRT && cachedGen == proxyGen {
		return cachedClient
	}
	if cachedClient != nil {
		if tr, ok := cachedClient.Transport.(interface{ CloseIdleConnections() }); ok {
			tr.CloseIdleConnections()
		}
	}

	var tr *http.Transport
	if base, ok := baseRT.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		if defaultProxyFn == nil && baseRT != nil {
			cachedBase = baseRT
			cachedGen = proxyGen
			cachedClient = &http.Client{Transport: baseRT}
			return cachedClient
		}
		tr = &http.Transport{}
	}
	// WebSocket upgrades require HTTP/1.1 101 Switching Protocols; disable HTTP/2
	// ALPN/attempt so TLS tunnels (including HTTP CONNECT & SOCKS5) negotiate HTTP/1.1.
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	if defaultProxyFn != nil {
		tr.Proxy = defaultProxyFn
	}

	cachedBase = baseRT
	cachedGen = proxyGen
	cachedClient = &http.Client{Transport: tr}
	return cachedClient
}

// Dial opens a ws:// or wss:// connection as a binary net.Conn; resp exposes
// handshake headers/status. The conn intentionally outlives ctx (see CloseOnCancel).
func Dial(ctx context.Context, url string, header http.Header) (net.Conn, *http.Response, error) {
	return DialWith(ctx, url, header, nil)
}

// DialWith is Dial with an explicit *http.Client (nil uses a dedicated HTTP/1.1 client).
func DialWith(ctx context.Context, url string, header http.Header, hc *http.Client) (net.Conn, *http.Response, error) {
	if hc == nil {
		hc = defaultHTTPClient()
	}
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
