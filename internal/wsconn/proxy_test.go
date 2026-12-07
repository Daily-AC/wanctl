package wsconn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type wsTestProxy struct {
	url          string
	connectCount atomic.Int64
}

func startWSTestProxy(t *testing.T) *wsTestProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	p := &wsTestProxy{url: "http://" + ln.Addr().String()}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
				return
			}
			p.connectCount.Add(1)
			dst, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				dst.Close()
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			src, rw, err := hj.Hijack()
			if err != nil {
				dst.Close()
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
			_ = rw.Flush()
			go func() {
				defer dst.Close()
				defer src.Close()
				_, _ = io.Copy(dst, rw)
			}()
			go func() {
				defer dst.Close()
				defer src.Close()
				_, _ = io.Copy(src, dst)
			}()
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return p
}

func startTLSWebSocketEcho(t *testing.T, sawProto *atomic.Value) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawProto.Store(r.Proto)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		nc := FromAccepted(r.Context(), c)
		defer nc.Close()
		_, _ = io.Copy(nc, nc)
	}))
	// Enable HTTP/2 on the server so this test proves wsconn forces HTTP/1.1
	// (TLSNextProto disabled) for 101 Switching Protocols through CONNECT proxies.
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func installTestDefaultTransportCA(t *testing.T, srv *httptest.Server) {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	old := http.DefaultTransport
	tr := old.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	http.DefaultTransport = tr
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		http.DefaultTransport = old
	})
}

func TestDialRoutesThroughConnectProxyWithHTTP11(t *testing.T) {
	var sawProto atomic.Value
	srv := startTLSWebSocketEcho(t, &sawProto)
	installTestDefaultTransportCA(t, srv)

	proxyA := startWSTestProxy(t)
	proxyB := startWSTestProxy(t)
	urlA, _ := url.Parse(proxyA.url)
	urlB, _ := url.Parse(proxyB.url)

	t.Cleanup(func() { SetDefaultProxyFunc(nil) })
	SetDefaultProxyFunc(func(*http.Request) (*url.URL, error) { return urlA, nil })

	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/agent"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	nc, resp, err := Dial(ctx, wsURL, http.Header{"X-Test": {"proxy-a"}})
	if err != nil {
		t.Fatalf("Dial through CONNECT proxy A: %v", err)
	}
	if resp == nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake status = %v, want 101", resp)
	}
	if gotProto, _ := sawProto.Load().(string); gotProto != "HTTP/1.1" {
		nc.Close()
		t.Fatalf("server saw proto %q, want HTTP/1.1", gotProto)
	}
	if proxyA.connectCount.Load() != 1 {
		nc.Close()
		t.Fatalf("proxyA connectCount = %d, want 1", proxyA.connectCount.Load())
	}

	const msg = "hello-over-ws-proxy"
	if _, err := nc.Write([]byte(msg)); err != nil {
		nc.Close()
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(nc, buf); err != nil {
		nc.Close()
		t.Fatalf("read: %v", err)
	}
	nc.Close()
	if string(buf) != msg {
		t.Fatalf("echoed %q, want %q", string(buf), msg)
	}

	// Updating SetDefaultProxyFunc switches subsequent Dial calls to proxy B.
	SetDefaultProxyFunc(func(*http.Request) (*url.URL, error) { return urlB, nil })
	nc2, resp2, err := Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial through CONNECT proxy B: %v", err)
	}
	nc2.Close()
	if resp2 == nil || resp2.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("second handshake status = %v, want 101", resp2)
	}
	if proxyB.connectCount.Load() != 1 {
		t.Fatalf("proxyB connectCount = %d, want 1", proxyB.connectCount.Load())
	}
}
