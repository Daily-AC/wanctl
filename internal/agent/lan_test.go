package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/sessionauth"
	"wanctl/internal/transport"
)

func newTestControllerIdentity(t *testing.T, seedByte byte) *transport.Identity {
	t.Helper()
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = seedByte
	}
	id, err := transport.IdentityFromSeed(seed, "test-controller")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func assertSilentClose(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err == nil || n > 0 {
		t.Fatalf("expected immediate silent close (0 bytes + EOF), got n=%d data=%q err=%v", n, buf[:n], err)
	}
}

func setupLoopbackLANAgent(t *testing.T, autoYes bool) (*Agent, chan string, func()) {
	t.Helper()
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")

	readyAddrs := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/lan/ready":
			var body protocol.LANReadyRequest
			_ = json.NewDecoder(req.Body).Decode(&body)
			if len(body.Addrs) > 0 {
				readyAddrs <- body.Addrs[0]
			}
			w.WriteHeader(http.StatusOK)
		case "/h/deregister":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))

	a, err := New(Options{
		RelayURL:  srv.URL,
		Token:     "tok-test",
		Name:      "lan-agent",
		AutoYes:   autoYes,
		Transport: "http",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	ms, err := eventlog.OpenMetrics()
	if err != nil {
		a.Close()
		srv.Close()
		t.Fatal(err)
	}
	a.metricsStore = ms

	// Bind on 127.0.0.1:0 in unit test while exercising the exact ephemeral
	// listener/single-accept/ticket/mTLS/revocation logic.
	a.lanLocalIPsFn = func() []netip.Addr {
		return []netip.Addr{netip.MustParseAddr("192.168.250.10")}
	}
	a.lanListenFn = func(_ []netip.Addr) ([]net.Listener, []string, error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		return []net.Listener{ln}, []string{ln.Addr().String()}, nil
	}
	return a, readyAddrs, func() {
		a.Close()
		srv.Close()
	}
}

func dialTLS(t *testing.T, addr string, id *transport.Identity) *tls.Conn {
	t.Helper()
	raw, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	conn := tls.Client(raw, &tls.Config{
		Certificates:       []tls.Certificate{id.Cert},
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		ServerName:         "wanctl",
	})
	if err := conn.Handshake(); err != nil {
		_ = raw.Close()
		t.Fatalf("TLS handshake: %v", err)
	}
	return conn
}

func TestAgentLANSecuritySilentRejectsAndSingleAccept(t *testing.T) {
	a, readyAddrs, cleanup := setupLoopbackLANAgent(t, true) // AutoYes=true MUST still reject unknown controllers on LAN!
	defer cleanup()

	trustedID := newTestControllerIdentity(t, 0x11)
	untrustedID := newTestControllerIdentity(t, 0x22)
	if err := a.known.Add(trustedID.Fingerprint, "trusted-ctrl"); err != nil {
		t.Fatal(err)
	}

	// At rest, zero listeners exist.
	a.lanMu.Lock()
	if len(a.lanActive) != 0 {
		a.lanMu.Unlock()
		t.Fatalf("expected 0 active LAN states at rest, got %d", len(a.lanActive))
	}
	a.lanMu.Unlock()

	runOpen := func(reqID, ticket string, exp time.Time) string {
		a.lanMu.Lock()
		a.lanRateLast = time.Time{}
		a.lanRateMin = nil
		a.lanMu.Unlock()
		go a.handleLANOpen(context.Background(), a.opts.RelayURL, sessionauth.Open{
			Op:              "lan_open",
			CallerNamespace: "alice",
			OwnerNamespace:  "alice",
			Device:          a.DeviceID(),
			Capabilities:    sessionauth.FullCapabilities,
			LANRequestID:    reqID,
			LANTicket:       ticket,
			ExpiresAt:       exp,
		})
		return <-readyAddrs
	}

	// 1. Unknown controller fingerprint (even with AutoYes=true AND valid ticket) -> silent close, NOT added to known_clients.
	addr := runOpen("req-1", "ticket-1", time.Now().Add(10*time.Second))
	c1 := dialTLS(t, addr, untrustedID)
	_ = protocol.WriteMessage(c1, protocol.Message{Kind: protocol.KindLANTicket, LANTicket: "ticket-1"})
	assertSilentClose(t, c1)
	_ = c1.Close()
	if a.known.Has(untrustedID.Fingerprint) {
		t.Fatal("AutoYes paired untrusted controller over LAN direct")
	}

	// Verify listener closed immediately after accepting 1st connection: 2nd dial must fail.
	if cExtra, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = cExtra.Close()
		t.Fatal("ephemeral LAN listener accepted more than 1 connection")
	}

	// 2. Wrong ticket from trusted controller -> silent close.
	addr = runOpen("req-2", "ticket-2", time.Now().Add(10*time.Second))
	c2 := dialTLS(t, addr, trustedID)
	_ = protocol.WriteMessage(c2, protocol.Message{Kind: protocol.KindLANTicket, LANTicket: "wrong-ticket"})
	assertSilentClose(t, c2)
	_ = c2.Close()

	// 3. Unexpected framing (KindHello before KindLANTicket) -> silent close.
	addr = runOpen("req-3", "ticket-3", time.Now().Add(10*time.Second))
	c3 := dialTLS(t, addr, trustedID)
	_ = protocol.WriteMessage(c3, protocol.Message{Kind: protocol.KindHello, Role: "client", Name: "evil"})
	assertSilentClose(t, c3)
	_ = c3.Close()

	// 4. Expired ticket -> silent close (never even opens listener!).
	a.lanMu.Lock()
	a.lanRateLast = time.Time{}
	a.lanRateMin = nil
	a.lanMu.Unlock()
	a.handleLANOpen(context.Background(), a.opts.RelayURL, sessionauth.Open{
		Op:              "lan_open",
		CallerNamespace: "alice",
		OwnerNamespace:  "alice",
		Device:          a.DeviceID(),
		Capabilities:    sessionauth.FullCapabilities,
		LANRequestID:    "req-expired",
		LANTicket:       "ticket-exp",
		ExpiresAt:       time.Now().Add(-time.Second),
	})
	select {
	case unexpected := <-readyAddrs:
		t.Fatalf("expired lan_open bound listener %s", unexpected)
	default:
	}

	// 5. Valid ticket succeeds, and replay after consumption fails.
	addr = runOpen("req-5", "ticket-5", time.Now().Add(10*time.Second))
	c5 := dialTLS(t, addr, trustedID)
	if err := protocol.WriteMessage(c5, protocol.Message{Kind: protocol.KindLANTicket, LANTicket: "ticket-5"}); err != nil {
		t.Fatal(err)
	}
	okMsg, err := protocol.ReadMessage(c5)
	if err != nil || okMsg.Kind != protocol.KindOK {
		t.Fatalf("expected KindOK after ticket, got %+v err=%v", okMsg, err)
	}
	if err := protocol.WriteMessage(c5, protocol.Message{Kind: protocol.KindHello, Role: "client", Name: "trusted"}); err != nil {
		t.Fatal(err)
	}
	helloOK, err := protocol.ReadMessage(c5)
	if err != nil || helloOK.Kind != protocol.KindOK {
		t.Fatalf("expected KindOK after hello, got %+v err=%v", helloOK, err)
	}

	// Revocation immediately closes active LAN direct connection!
	a.revokeLANDirect(sessionauth.Open{Op: "lan_revoke", LANRequestID: "*"})
	_ = c5.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := protocol.ReadMessage(c5); err == nil {
		t.Fatal("expected active LAN session to close immediately on lan_revoke")
	}
	_ = c5.Close()

	// 6. Client that completes TLS and stalls before sending KindLANTicket MUST be closed
	// immediately on lan_revoke rather than waiting 2s LANAcceptTimeout.
	a.lanMu.Lock()
	a.lanRateLast = time.Time{}
	a.lanRateMin = nil
	a.lanMu.Unlock()
	addr = runOpen("req-6", "ticket-6", time.Now().Add(10*time.Second))
	c6 := dialTLS(t, addr, trustedID)
	defer c6.Close()
	// Give agent goroutine a brief moment to enter ReadMessage(tlsConn).
	time.Sleep(15 * time.Millisecond)
	revokeStart := time.Now()
	a.revokeLANDirect(sessionauth.Open{Op: "lan_revoke", LANRequestID: "req-6"})
	_ = c6.SetReadDeadline(time.Now().Add(time.Second))
	var probe [1]byte
	if _, rerr := c6.Read(probe[:]); rerr == nil || os.IsTimeout(rerr) {
		t.Fatalf("expected stalled pre-ticket conn to close immediately on lan_revoke, err=%v", rerr)
	}
	if time.Since(revokeStart) >= 500*time.Millisecond {
		t.Fatalf("pre-ticket conn revoke took %v, expected immediate close", time.Since(revokeStart))
	}

	// Verify telemetry privacy: PathLAN recorded with zero plaintext IP addresses.
	var rawMetrics []byte
	deadline := time.Now().Add(time.Second)
	for {
		rawMetrics, err = os.ReadFile(a.metricsStore.Path())
		if err == nil && strings.Contains(string(rawMetrics), `"path":"lan"`) {
			break
		}
		if time.Now().After(deadline) {
			if err != nil {
				t.Fatalf("read metrics.jsonl: %v", err)
			}
			t.Fatalf("expected path=%q in metrics.jsonl, got:\n%s", metrics.PathLAN, string(rawMetrics))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if strings.Contains(string(rawMetrics), "127.0.0.1") || strings.Contains(string(rawMetrics), "192.168.") {
		t.Fatalf("plaintext IP leaked into metrics.jsonl:\n%s", string(rawMetrics))
	}
}

func TestAgentLANRateLimitAndHTTP403Teardown(t *testing.T) {
	var (
		mu       sync.Mutex
		pollCall int
		pollGate = make(chan struct{})
	)
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")

	readyAddrs := make(chan string, 4)
	var a *Agent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/lan/ready":
			var body protocol.LANReadyRequest
			_ = json.NewDecoder(req.Body).Decode(&body)
			if len(body.Addrs) > 0 {
				readyAddrs <- body.Addrs[0]
			}
			w.WriteHeader(http.StatusOK)
		case "/h/poll":
			mu.Lock()
			pollCall++
			n := pollCall
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(sessionauth.Open{
					Op:              "lan_open",
					CallerNamespace: "alice",
					OwnerNamespace:  "alice",
					Device:          a.DeviceID(),
					Capabilities:    sessionauth.FullCapabilities,
					LANRequestID:    "req-http-1",
					LANTicket:       "ticket-http-1",
					ExpiresAt:       time.Now().Add(10 * time.Second),
				})
				return
			}
			if n == 2 {
				<-pollGate
				http.Error(w, "account-disabled", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/h/deregister":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	var err error
	a, err = New(Options{
		RelayURL:  srv.URL,
		Token:     "tok-test",
		Name:      "lan-http-agent",
		Transport: "http",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	a.httpPollBackoff = 10 * time.Millisecond
	a.lanLocalIPsFn = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.168.250.10")} }
	a.lanListenFn = func(_ []netip.Addr) ([]net.Listener, []string, error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		return []net.Listener{ln}, []string{ln.Addr().String()}, nil
	}

	trustedID := newTestControllerIdentity(t, 0x33)
	if err := a.known.Add(trustedID.Fingerprint, "trusted-ctrl"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		a.Close()
	}()
	go func() { _ = a.Run(ctx) }()

	addr := <-readyAddrs
	c := dialTLS(t, addr, trustedID)
	defer c.Close()
	if err := protocol.WriteMessage(c, protocol.Message{Kind: protocol.KindLANTicket, LANTicket: "ticket-http-1"}); err != nil {
		t.Fatal(err)
	}
	if m, err := protocol.ReadMessage(c); err != nil || m.Kind != protocol.KindOK {
		t.Fatalf("ticket reply = (%+v, %v)", m, err)
	}
	if err := protocol.WriteMessage(c, protocol.Message{Kind: protocol.KindHello, Role: "client", Name: "trusted"}); err != nil {
		t.Fatal(err)
	}
	if m, err := protocol.ReadMessage(c); err != nil || m.Kind != protocol.KindOK {
		t.Fatalf("hello reply = (%+v, %v)", m, err)
	}

	// Agent rate limit: second lan_open within 5s must be rejected immediately.
	if a.allowLANOpen(time.Now()) {
		t.Fatal("agent allowLANOpen allowed second request within 5s cooldown")
	}

	// Trigger HTTP 403 account-disabled on /h/poll -> active LAN conn MUST close immediately!
	close(pollGate)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var probe [1]byte
	if _, err := c.Read(probe[:]); err == nil || os.IsTimeout(err) {
		t.Fatalf("expected active LAN conn to tear down on HTTP 403 account-disabled, got err=%v", err)
	}
}
