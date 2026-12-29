// Package relayhttp transports node-to-relay HTTP traffic over HTTP/2 with
// off-critical-path background probing and promotion to HTTP/3 (avoiding
// per-connection TCP/TLS shaping), demoting back to HTTP/2 on QUIC errors.
package relayhttp

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

const (
	probePath    = "/healthz"
	probeTimeout = 5 * time.Second
	retryAfter   = 5 * time.Minute
	// Bound header wait only; blanket request timeouts cut slow download bodies (issue #57).
	responseHeaderTimeout = 45 * time.Second
)

// HTTP/2 liveness probe intervals (vars for tests). pingAfter exceeds the 25 s
// long-poll park so healthy idle polls trigger no extra radio pings.
var (
	pingAfter   = 30 * time.Second
	pingTimeout = 15 * time.Second
)

// Transport is an http.RoundTripper that sends each request over HTTP/3 when
// the relay is known to be reachable that way and over HTTP/2 otherwise.
type Transport struct {
	h2 *http.Transport
	h3 *http3.Transport

	// disabled turns HTTP/3 off entirely (WANCTL_HTTP3=0). Fallback covers a
	// network that blocks UDP; this covers one that passes it but shapes it
	// worse than TCP, which no probe can tell apart from a working path.
	disabled bool
	proxy    func(*http.Request) (*url.URL, error)
	now      func() time.Time

	mu    sync.Mutex
	hosts map[string]*hostState
}

type hostState struct {
	h3      bool
	probing bool
	retryAt time.Time
}

var (
	defaultProxyMu    sync.RWMutex
	defaultProxyFn    func(*http.Request) (*url.URL, error) = http.ProxyFromEnvironment
	sharedInitialized atomic.Bool
)

// SetDefaultProxyFunc sets the package-wide proxy resolver used by Shared() and
// New(nil) transports unless overridden per-transport with SetProxyFunc.
// Passing nil restores http.ProxyFromEnvironment.
func SetDefaultProxyFunc(fn func(*http.Request) (*url.URL, error)) {
	defaultProxyMu.Lock()
	if fn == nil {
		defaultProxyFn = http.ProxyFromEnvironment
	} else {
		defaultProxyFn = fn
	}
	defaultProxyMu.Unlock()
	if sharedInitialized.Load() {
		shared().CloseIdleConnections()
	}
}

func getDefaultProxyFunc() func(*http.Request) (*url.URL, error) {
	defaultProxyMu.RLock()
	fn := defaultProxyFn
	defaultProxyMu.RUnlock()
	return fn
}

var shared = sync.OnceValue(func() *Transport {
	sharedInitialized.Store(true)
	return New(nil)
})

// Shared returns the process-wide transport. Sharing it is what lets a CLI
// command's session reuse the connection its /resolve and /h/dial opened, and
// an agent's sessions reuse the one its /h/poll loop keeps warm.
func Shared() *Transport { return shared() }

// New builds a transport. tlsConf is nil in production; tests pass one that
// trusts their own certificate.
func New(tlsConf *tls.Config) *Transport {
	h2 := http.DefaultTransport.(*http.Transport).Clone()
	h2.ResponseHeaderTimeout = responseHeaderTimeout
	h2.HTTP2 = &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingTimeout}
	if tlsConf != nil {
		h2.TLSClientConfig = tlsConf.Clone()
	}
	h3 := &http3.Transport{
		QUICConfig: &quic.Config{
			// Long polls sit idle on the connection for up to 25 s; keep-alives
			// hold the NAT mapping open underneath them.
			KeepAlivePeriod:      10 * time.Second,
			MaxIdleTimeout:       60 * time.Second,
			HandshakeIdleTimeout: probeTimeout,
		},
	}
	if tlsConf != nil {
		h3.TLSClientConfig = tlsConf.Clone()
	}
	t := &Transport{
		h2:       h2,
		h3:       h3,
		disabled: os.Getenv("WANCTL_HTTP3") == "0",
		now:      time.Now,
		hosts:    map[string]*hostState{},
	}
	h2.Proxy = t.resolveProxy
	return t
}

// SetProxyFunc overrides the proxy resolver for this transport instance.
// Passing nil reverts to the package default configured by SetDefaultProxyFunc.
func (t *Transport) SetProxyFunc(fn func(*http.Request) (*url.URL, error)) {
	t.mu.Lock()
	t.proxy = fn
	t.mu.Unlock()
	t.h2.CloseIdleConnections()
}

func (t *Transport) resolveProxy(req *http.Request) (*url.URL, error) {
	t.mu.Lock()
	fn := t.proxy
	t.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return getDefaultProxyFunc()(req)
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.eligible(req) || !t.useH3(req.URL.Host) {
		return t.h2.RoundTrip(req)
	}
	resp, err := t.h3.RoundTrip(req)
	if err == nil {
		return resp, nil
	}
	if req.Context().Err() != nil {
		return nil, err
	}
	t.demote(req.URL.Host)
	if safeToReplay(req) {
		return t.h2.RoundTrip(req)
	}
	return nil, err
}

// GET alone is insufficient: /h/dial allocates a session and /h/poll
// dequeues a control message. Only httpconn knows whether /h/down and /h/up
// have negotiated the ACK and sequence guarantees needed to retry safely.
// Demote the host on failure, but replay only known read-only endpoints.
func safeToReplay(req *http.Request) bool {
	if (req.Method != http.MethodGet && req.Method != http.MethodHead) || req.Body != nil {
		return false
	}
	switch req.URL.Path {
	case probePath, "/resolve", "/nodes", "/h/nodes", "/peers", "/h/peers", "/u/telemetry-pref":
		return true
	}
	return false
}

// eligible reports whether HTTP/3 may be tried at all. A configured proxy is
// the user routing relay traffic somewhere on purpose; QUIC would go around it.
func (t *Transport) eligible(req *http.Request) bool {
	if t.disabled || req.URL.Scheme != "https" {
		return false
	}
	if proxy, err := t.resolveProxy(req); err != nil || proxy != nil {
		return false
	}
	return true
}

// useH3 reports whether host is currently served over HTTP/3, starting a probe
// when the answer is unknown or due to be re-checked.
func (t *Transport) useH3(host string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.hosts[host]
	if st == nil {
		st = &hostState{}
		t.hosts[host] = st
	}
	if !st.h3 && !st.probing && !t.now().Before(st.retryAt) {
		st.probing = true
		go t.probe(host)
	}
	return st.h3
}

func (t *Transport) probe(host string) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	ok := false
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+probePath, nil)
	if err == nil {
		if resp, err := t.h3.RoundTrip(req); err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			ok = true
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.hosts[host]
	st.probing = false
	st.h3 = ok
	if !ok {
		st.retryAt = t.now().Add(retryAfter)
	}
}

func (t *Transport) demote(host string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st := t.hosts[host]; st != nil {
		st.h3 = false
		st.retryAt = t.now().Add(retryAfter)
	}
}

// CloseIdleConnections releases pooled connections on both protocols.
func (t *Transport) CloseIdleConnections() {
	t.h2.CloseIdleConnections()
	t.h3.CloseIdleConnections()
}
