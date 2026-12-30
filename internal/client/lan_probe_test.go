package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/httpconn"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
	"wanctl/internal/transport"
)

const (
	testLANDevice = "owner/box"
	testLANOffer  = `{"ticket":"synthetic-ticket","addrs":["192.168.250.3:54321"]}`
)

func newProbeClient(t *testing.T, base string) *Client {
	t.Helper()
	known := transport.NewMemStore()
	if err := known.Pin(testLANDevice, seededTestID(t, "probe-agent").Fingerprint, false); err != nil {
		t.Fatal(err)
	}
	c := NewWith(seededTestID(t, "probe-client"), known, base, "synthetic-credential", "http")
	c.SetLANDirect(true)
	c.EnableTelemetry()
	c.lanSubnetsFn = func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("192.168.250.0/24")} }
	ms, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	c.metricsStore = ms
	return c
}

func runLANProbe(t *testing.T, c *Client) lanAttemptResult {
	t.Helper()
	pin, ok := c.Pinned(testLANDevice)
	if !ok {
		t.Fatal("missing test pin")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	return c.tryLANDirect(ctx, c.relayURL, testLANDevice, pin, c.localLANSubnets())
}

func TestLANTicketFailureBeforeDial(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"rate_limit", 429, "", "ticket_429"},
		{"offline", 404, "", "ticket_404"},
		{"busy", 503, "", "ticket_503"},
		{"send_failed", 502, "", "ticket_502"},
		{"unauthorized", 401, "", "ticket_401"},
		{"forbidden", 403, "forbidden", "ticket_403"},
		{"not_own", 403, "restricted to own devices", "not_own_device"},
		{"other_status", 500, "", "ticket_http"},
		{"invalid_json", 200, "{", "ticket_invalid"},
		{"oversize", 200, testLANOffer + strings.Repeat(" ", 16<<10), "ticket_invalid"},
		{"unknown_reason", 200, `{"reason":"unexpected-private-text"}`, "ticket_invalid"},
		{"agent_denied", 200, `{"reason":"ticket_rejected"}`, "agent_open_denied"},
		{"empty_offer", 200, `{}`, "empty_offer"},
		{"no_overlap", 200, `{"ticket":"synthetic-ticket","addrs":["10.9.9.2:1234"]}`, "no_overlap"},
		{"truncated_body", 200, testLANOffer, "ticket_io"},
		{"io", 0, "", "ticket_io"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "truncated_body" {
					w.Header().Set("Content-Length", "4096")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			c := newProbeClient(t, srv.URL)
			if tc.status == 0 {
				c.httpc = &http.Client{Transport: peerRoundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, io.ErrUnexpectedEOF
				})}
			}
			var dials atomic.Int32
			c.lanDialFn = func(context.Context, string) (net.Conn, error) {
				dials.Add(1)
				return nil, syscall.ECONNREFUSED
			}
			res := runLANProbe(t, c)
			if res.reason != tc.want || dials.Load() != 0 || res.detail.DialAttempts != 0 || res.detail.DirectMS != 0 {
				t.Fatalf("reason=%q dials=%d; want %q and no TCP dials", res.reason, dials.Load(), tc.want)
			}
		})
	}
}

func TestLANDialFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		err        error
	}{
		{"refused", "tcp_refused", nil},
		{"bind", "bind_failed", syscall.EADDRNOTAVAIL},
		{"bind_syscall", "bind_failed", os.NewSyscallError("bind", syscall.EACCES)},
		{"interface_bind", "bind_failed", &net.OpError{Op: "dial", Err: transport.ErrLANBind}},
		{"other", "tcp_error", errors.New("synthetic private interface")},
		{"deadline", "timeout_200ms", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, testLANOffer)
			}))
			defer srv.Close()
			c := newProbeClient(t, srv.URL)
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			ln.Close()
			c.lanDialFn = func(ctx context.Context, _ string) (net.Conn, error) {
				switch tc.err {
				case nil:
					return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
				case context.DeadlineExceeded:
					<-ctx.Done()
					return nil, ctx.Err()
				default:
					return nil, tc.err
				}
			}
			start := time.Now()
			res := runLANProbe(t, c)
			elapsed := time.Since(start)
			if res.reason != tc.want || res.detail.DialAttempts != 1 || res.detail.TCPFailures != 1 {
				t.Fatalf("reason %q, want %q and one failed TCP dial", res.reason, tc.want)
			}
			if tc.err == context.DeadlineExceeded && (elapsed < 190*time.Millisecond || elapsed > 600*time.Millisecond) {
				t.Fatalf("direct deadline took %v", elapsed)
			}
		})
	}
}

func TestLANRateLimitAcrossProcesses(t *testing.T) {
	const childBase = "WANCTL_TEST_LAN_COOLDOWN_LOOPBACK"
	if port := os.Getenv(childBase); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			t.Fatal("invalid test port")
		}
		if res := runLANProbe(t, newProbeClient(t, "http://127.0.0.1:"+port)); res.reason != metrics.LANCooldown {
			t.Fatal("child missed the stored cooldown")
		}
		return
	}
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	if got := runLANProbe(t, newProbeClient(t, srv.URL)); got.conn != nil {
		t.Fatal("unexpected connection")
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLANRateLimitAcrossProcesses$")
	cmd.Env = append(os.Environ(), childBase+"="+strings.TrimPrefix(srv.URL, "http://127.0.0.1:"), "GORACE=atexit_sleep_ms=0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("ticket requests=%d, want one", hits.Load())
	}
}

func TestLANRoutingDoesNotIncludeRelayWait(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{true: "failed", false: "ok"}[fail], func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_LAN_DIRECT", "auto")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer srv.Close()
			c := newProbeClient(t, srv.URL)
			left, right := net.Pipe()
			defer left.Close()
			defer right.Close()
			nc, err := c.raceRelayAndLAN(t.Context(), srv.URL, testLANDevice, "satellite", 0, func() (net.Conn, int64, error) {
				time.Sleep(240 * time.Millisecond)
				if fail {
					return nil, 240, io.EOF
				}
				return left, 240, nil
			})
			if fail != errors.Is(err, io.EOF) || (nc == nil) != fail {
				t.Fatal("unexpected relay outcome")
			}
			evs, err := c.metricsStore.ReadMetrics(time.Time{})
			if err != nil || len(evs) != 1 || evs[0].Group != metrics.GroupRouting {
				t.Fatalf("routing events=%d, err=%v", len(evs), err)
			}
			r := evs[0].Routing
			if r.RelayID != "satellite" || r.LANDetail == nil || r.LANDetail.RelayFailed != fail || r.LANDetail.DialAttempts != 0 || r.LANDetail.Failure != metrics.LANTicketRateLimited {
				t.Fatal("lost ticket result, relay outcome or target node")
			}
			if !r.LANAttempted || r.LANOK || r.LANProbeMS >= 200 || r.LANFallbackReason == metrics.LANFallbackTicketRejected {
				t.Fatalf("attempted=%t ok=%t probe=%d reason=%q", r.LANAttempted, r.LANOK, r.LANProbeMS, r.LANFallbackReason)
			}
		})
	}
}

func TestLANRetryAfter(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	for _, tc := range []struct {
		value string
		wait  time.Duration
	}{
		{"12", 12 * time.Second},
		{now.Add(20 * time.Second).Format(http.TimeFormat), 20 * time.Second},
		{"18446744073709551615", time.Minute},
		{"18446744073709551616", time.Minute},
		{strings.Repeat("9", 4096), time.Minute},
		{strings.Repeat("9", 4096) + "x", protocol.LANTicketDeviceCooldown},
		{now.Add(24 * time.Hour).Format(http.TimeFormat), time.Minute},
		{"60", time.Minute},
		{"61", time.Minute},
		{"\t 9 \t", 9 * time.Second},
		{"00000000000000000000001", time.Second},
		{"-20", protocol.LANTicketDeviceCooldown},
		{"+20", protocol.LANTicketDeviceCooldown},
		{"3.14", protocol.LANTicketDeviceCooldown},
		{"1e3", protocol.LANTicketDeviceCooldown},
		{"10, 30", protocol.LANTicketDeviceCooldown},
		{"30\r\n", protocol.LANTicketDeviceCooldown},
		{"12\r\nX-Extra: value", protocol.LANTicketDeviceCooldown},
		{"", protocol.LANTicketDeviceCooldown},
		{"0", protocol.LANTicketDeviceCooldown},
		{"invalid", protocol.LANTicketDeviceCooldown},
		{now.Add(-time.Second).Format(http.TimeFormat), protocol.LANTicketDeviceCooldown},
	} {
		if got := lanRetryAfter(tc.value, now); got != tc.wait {
			t.Fatalf("retry wait=%v, want %v", got, tc.wait)
		}
	}
}

func TestLANRateLimitScope(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set(protocol.LANRateScopeHeader, "namespace")
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := newProbeClient(t, srv.URL)
	if got := runLANProbe(t, c); got.reason != metrics.LANTicketRateLimited {
		t.Fatal("first request missed 429")
	}
	if _, reason := c.requestLANTicket(t.Context(), srv.URL, "owner/other"); reason != metrics.LANCooldown {
		t.Fatal("namespace limit did not cover other target")
	}
	c.token = "another-credential"
	if got := runLANProbe(t, c); got.reason != metrics.LANTicketRateLimited || hits.Load() != 2 {
		t.Fatal("cooldown crossed credential scope")
	}
}

func TestLANFailedCandidateStages(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ticket":"synthetic-ticket","addrs":["192.168.250.2:1","192.168.250.2:2","192.168.250.2:3"]}`)
	}))
	defer srv.Close()
	c := newProbeClient(t, srv.URL)
	id := seededTestID(t, "probe-agent")
	c.lanDialFn = func(ctx context.Context, addr string) (net.Conn, error) {
		switch {
		case strings.HasSuffix(addr, ":1"):
			return nil, syscall.ECONNREFUSED
		case strings.HasSuffix(addr, ":2"):
			left, right := net.Pipe()
			right.Close()
			return left, nil
		}
		left, right := net.Pipe()
		go func() {
			defer right.Close()
			conn, _, err := transport.ServerHandshake(ctx, right, id)
			if err != nil {
				t.Error("test peer TLS failed")
				return
			}
			if msg, err := protocol.ReadMessage(conn); err != nil || msg.Kind != protocol.KindLANTicket {
				t.Error("expected ticket before silent close")
			}
		}()
		return left, nil
	}
	res := runLANProbe(t, c)
	if res.reason != metrics.LANTicketAckLost || res.detail.DialAttempts != 3 || res.detail.TCPFailures != 1 || res.detail.TLSFailures != 1 || res.detail.AckFailures != 1 {
		t.Fatalf("unexpected candidate accounting: %q, %+v", res.reason, res.detail)
	}
}

func TestLANReadyRelayCapsSlowNegotiation(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := newProbeClient(t, srv.URL)
	c.lanDialFn = func(context.Context, string) (net.Conn, error) {
		t.Error("unexpected dial without a complete ticket")
		return nil, io.EOF
	}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	start := time.Now()
	nc, err := c.raceRelayAndLAN(t.Context(), srv.URL, testLANDevice, "node", 0, func() (net.Conn, int64, error) { return left, 0, nil })
	if d := time.Since(start); d < 190*time.Millisecond || d >= 450*time.Millisecond || err != nil || nc == nil {
		t.Fatalf("ready relay waited %v; err=%v", d, err)
	}
	evs, err := c.metricsStore.ReadMetrics(time.Time{})
	if err != nil || len(evs) != 1 || evs[0].Routing.LANFallbackReason != metrics.LANFallbackTimeout200ms || evs[0].Routing.LANDetail.DialAttempts != 0 {
		t.Fatal("wrong race timeout accounting")
	}
}

func TestLANNegotiationAndRelayAdmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refused bool
	}{{"allowed", false}, {"denied", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_LAN_DIRECT", "auto")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(protocol.LANNegotiationHeader) != "1" {
					t.Error("missing negotiation capability")
				}
				w.(http.Flusher).Flush()
				time.Sleep(225 * time.Millisecond)
				_, _ = io.WriteString(w, testLANOffer)
			}))
			defer srv.Close()
			c := newProbeClient(t, srv.URL)
			c.selectedNodeID = "entry"
			peer := seededTestID(t, "probe-agent")
			ack := make(chan struct{})
			closed := make(chan bool, 1)
			c.lanDialFn = func(ctx context.Context, _ string) (net.Conn, error) {
				dl, ok := ctx.Deadline()
				if !ok || time.Until(dl) < 100*time.Millisecond {
					t.Error("ticket negotiation consumed the direct dial budget")
				}
				left, right := net.Pipe()
				go func() {
					defer right.Close()
					conn, _, err := transport.ServerHandshake(ctx, right, peer)
					if err != nil {
						return
					}
					msg, err := protocol.ReadMessage(conn)
					if err != nil || msg.Kind != protocol.KindLANTicket || msg.LANTicket != "synthetic-ticket" {
						return
					}
					if protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK}) != nil {
						return
					}
					close(ack)
					_ = right.SetReadDeadline(time.Now().Add(3 * time.Second))
					var b [1]byte
					_, err = conn.Read(b[:])
					closed <- errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
				}()
				return left, nil
			}
			closeStarted := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			start := time.Now()
			nc, err := c.raceRelayAndLAN(t.Context(), srv.URL, testLANDevice, "satellite", 10, func() (net.Conn, int64, error) {
				select {
				case <-ack:
				case <-time.After(2 * time.Second):
					return nil, 0, errors.New("no direct ACK")
				}
				// The relay is slower than both the delayed ticket and the direct dial.
				time.Sleep(100 * time.Millisecond)
				if tc.refused {
					return nil, 0, io.EOF
				}
				relay, err := httpconn.DialWith(t.Context(), srv.URL, "test-session", "client", "synthetic", &http.Client{Transport: peerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					if _, ok := req.Context().Deadline(); !ok {
						t.Error("unused HTTP pre-dial cleanup has no deadline")
					}
					close(closeStarted)
					select {
					case <-release:
					case <-req.Context().Done():
					}
					return nil, io.EOF
				})})
				return relay, time.Since(start).Milliseconds(), err
			})
			if tc.refused {
				if !errors.Is(err, io.EOF) || nc != nil {
					t.Fatal("LAN bypassed failed relay admission or ACK never completed")
				}
			} else {
				if err != nil || nc == nil || extractDialTiming(nc, c).path != metrics.PathLAN {
					t.Fatal("slow negotiation starved the authorized LAN path")
				}
				_ = nc.Close()
				select {
				case <-closeStarted:
				case <-time.After(time.Second):
					t.Fatal("unused relay pre-dial was not closed")
				}
			}
			select {
			case clean := <-closed:
				if !clean {
					t.Fatal("application data sent before admission or LAN socket left open")
				}
			case <-time.After(time.Second):
				t.Fatal("LAN socket was not released")
			}
			events, err := c.metricsStore.ReadMetrics(time.Time{})
			if err != nil || len(events) != 1 || events[0].Routing == nil {
				t.Fatal("expected one routing event")
			}
			r := events[0].Routing
			d := r.LANDetail
			if r.RelayID != "satellite" || !r.LANAttempted || r.LANOK == tc.refused || d == nil || !d.AckOK || d.RelayFailed != tc.refused || d.DialAttempts != 1 {
				t.Fatal("lost true LAN outcome or relay admission decision")
			}
			if d.TicketMS < 200 || r.LANProbeMS < d.TicketMS || r.LANProbeMS > d.TicketMS+d.DirectMS+10 || time.Since(start) > time.Second {
				t.Fatalf("unexpected timing: ticket=%d direct=%d probe=%d", d.TicketMS, d.DirectMS, r.LANProbeMS)
			}
		})
	}
}

func TestLANRoutingRedactsUntrustedInputs(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, testLANOffer)
	}))
	defer srv.Close()
	c := newProbeClient(t, srv.URL)
	c.lanDialFn = func(context.Context, string) (net.Conn, error) {
		return nil, errors.New("failure on en0: 192.168.250.3 synthetic-command")
	}
	for range 2 {
		left, right := net.Pipe()
		nc, err := c.raceRelayAndLAN(t.Context(), srv.URL, testLANDevice, "192.168.250.3", 0, func() (net.Conn, int64, error) { return left, 0, nil })
		if err != nil {
			t.Fatal(err)
		}
		nc.Close()
		right.Close()
	}
	events, err := c.metricsStore.ReadMetrics(time.Time{})
	if err != nil || len(events) != 2 || events[0].Routing.LANDetail.Failure != metrics.LANTCPError || events[1].Routing.LANAttempted || events[1].Routing.LANDetail.Failure != metrics.LANCooldown {
		t.Fatal("wrong failure or skipped probe accounting")
	}
	raw, err := os.ReadFile(c.metricsStore.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"192.168.", "127.0.0.1", "en0", "synthetic-ticket", "synthetic-command", "synthetic-credential", testLANDevice} {
		if strings.Contains(string(raw), text) {
			t.Fatal("raw input leaked to local routing telemetry")
		}
	}
}

func TestLANWrongPinNeverReceivesTicket(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	c := newProbeClient(t, "https://relay.invalid")
	other := seededTestID(t, "different-agent")
	peerClosed := make(chan bool, 1)
	c.lanDialFn = func(ctx context.Context, _ string) (net.Conn, error) {
		left, right := net.Pipe()
		go func() {
			defer right.Close()
			conn, _, err := transport.ServerHandshake(ctx, right, other)
			if err != nil {
				peerClosed <- false
				return
			}
			_ = right.SetReadDeadline(time.Now().Add(time.Second))
			var b [1]byte
			n, err := conn.Read(b[:])
			peerClosed <- n == 0 && errors.Is(err, io.EOF)
		}()
		return left, nil
	}
	pin, _ := c.Pinned(testLANDevice)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got := c.dialLANCandidate(ctx, "unused", testLANDevice, "synthetic-ticket", pin)
	if got.conn != nil || got.reason != metrics.LANFallbackHandshakeErr || got.stage != lanTLS || !<-peerClosed {
		t.Fatal("peer with a different certificate was not rejected before the ticket")
	}
}

func TestLANResolvedNodeAndCooldownSurviveFreshClient(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")
	var ticketHits atomic.Int32
	satellite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/h/dial":
			_, _ = io.WriteString(w, `{"session":"synthetic-session"}`)
		case "/h/close":
			w.WriteHeader(http.StatusOK)
		case "/lan/ticket":
			ticketHits.Add(1)
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			t.Error("unexpected satellite endpoint")
			http.NotFound(w, r)
		}
	}))
	defer satellite.Close()
	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resolve":
			_ = json.NewEncoder(w).Encode(protocol.NodeResolveResponse{Target: testLANDevice, NodeID: "satellite", NodeURL: satellite.URL})
		case "/h/dial":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Error("unexpected entry endpoint")
			http.NotFound(w, r)
		}
	}))
	defer entry.Close()

	for range 2 {
		c := newProbeClient(t, entry.URL)
		c.selectedNodeID = "entry"
		nc, target, url, err := c.dialTargetWithRelay(t.Context(), "box")
		if err != nil || target != testLANDevice || url != satellite.URL {
			t.Fatal("resolved dial did not use the satellite")
		}
		_ = nc.Close()
	}
	c := newProbeClient(t, entry.URL)
	evs, err := c.metricsStore.ReadMetrics(time.Time{})
	if err != nil || len(evs) != 2 || ticketHits.Load() != 1 {
		t.Fatalf("events=%d ticket requests=%d", len(evs), ticketHits.Load())
	}
	for i, ev := range evs {
		if ev.Routing == nil || ev.Routing.RelayID != "satellite" || ev.Routing.LANAttempted != (i == 0) {
			t.Fatalf("wrong resolved node or attempt count at event %d", i)
		}
	}
	ok, err := config.NewLANCooldown(satellite.URL, testLANDevice, c.tokenDigest()).Reserve(time.Now().Add(15 * time.Second))
	if ok || err != nil {
		t.Fatal("Retry-After did not extend the five-second reservation")
	}
}

func TestLANTicketNegotiationDeadline(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	c := newProbeClient(t, "https://relay.invalid")
	c.httpc = &http.Client{Transport: peerRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	r := runLANProbe(t, c)
	if r.reason != metrics.LANTicketTimeout || r.detail.TicketMS < 490 || r.detail.DirectMS != 0 || r.detail.DialAttempts != 0 {
		t.Fatalf("wrong negotiation deadline or unexpected direct dial: %q, %+v", r.reason, r.detail)
	}
}
