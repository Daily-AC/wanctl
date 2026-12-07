package relayhttp

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

type testConnectProxy struct {
	url          string
	connectCount atomic.Int64
	forwardCount atomic.Int64
}

func startTestConnectProxy(t *testing.T) *testConnectProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	p := &testConnectProxy{url: "http://" + ln.Addr().String()}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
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
				return
			}
			p.forwardCount.Add(1)
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			resp, err := http.DefaultTransport.RoundTrip(outReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for k, vv := range resp.Header {
				for _, v := range vv {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return p
}

func TestSetDefaultProxyFuncRoutesNewAndSharedThroughConnectProxy(t *testing.T) {
	proxy := startTestConnectProxy(t)
	proxyURL, err := url.Parse(proxy.url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetDefaultProxyFunc(nil) })
	SetDefaultProxyFunc(func(*http.Request) (*url.URL, error) { return proxyURL, nil })

	// 1. HTTPS relay with HTTP/3 enabled must bypass H3 and tunnel via HTTP CONNECT over HTTP/2.
	r := newRelay(t, true)
	tr := New(r.tlsConf)
	tr.disabled = false
	defer tr.CloseIdleConnections()

	req, err := http.NewRequest(http.MethodGet, "https://"+r.host+"/h/down", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr.eligible(req) {
		t.Fatal("eligible() = true despite SetDefaultProxyFunc returning a proxy")
	}
	for i := 0; i < 3; i++ {
		if got := get(t, tr, r.host); got != "HTTP/2.0" {
			t.Fatalf("request %d went over %q, want HTTP/2.0 via CONNECT proxy", i, got)
		}
	}
	if proxy.connectCount.Load() == 0 {
		t.Fatal("CONNECT proxy received 0 tunnel connections")
	}

	// 2. Both New(nil) (used by httpconn bulk lanes) and Shared() honor SetDefaultProxyFunc.
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer plainSrv.Close()

	for name, rt := range map[string]*Transport{
		"New(nil)": New(nil),
		"Shared()": Shared(),
	} {
		before := proxy.forwardCount.Load()
		preq, err := http.NewRequest(http.MethodGet, plainSrv.URL+"/ping", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rt.RoundTrip(preq)
		if err != nil {
			t.Fatalf("%s RoundTrip: %v", name, err)
		}
		body, _ := io.ReadAll(bufio.NewReader(resp.Body))
		resp.Body.Close()
		if string(body) != "proxied-ok" {
			t.Fatalf("%s body = %q, want proxied-ok", name, string(body))
		}
		if proxy.forwardCount.Load() <= before {
			t.Fatalf("%s bypassed SetDefaultProxyFunc", name)
		}
		if rt != Shared() {
			rt.CloseIdleConnections()
		}
	}

	// 3. Per-transport SetProxyFunc overrides SetDefaultProxyFunc and re-enables H3 when nil.
	tr.SetProxyFunc(func(*http.Request) (*url.URL, error) { return nil, nil })
	waitH3(t, tr, r)
}
