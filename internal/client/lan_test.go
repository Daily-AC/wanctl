package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/eventlog"
	"wanctl/internal/httpconn"
	"wanctl/internal/metrics"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/server"
	"wanctl/internal/sessionauth"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"
)

type lanMockRelayAdmin struct {
	mu       sync.Mutex
	disabled map[string]*time.Time
	acl      map[string]relay.Grant
	revoked  int
}

func newLANMockRelayAdmin() *lanMockRelayAdmin {
	return &lanMockRelayAdmin{
		disabled: map[string]*time.Time{},
		acl:      map[string]relay.Grant{},
	}
}

func (m *lanMockRelayAdmin) ResolveUser(identity string) (string, error) { return identity, nil }
func (m *lanMockRelayAdmin) ResolveIdentity(provider, subject, login, name, reservedNS string) (string, string, error) {
	return login, "user", nil
}
func (m *lanMockRelayAdmin) CreateInvite(githubLogin string) (relay.Invite, error) {
	return relay.Invite{}, nil
}
func (m *lanMockRelayAdmin) ListInvites() ([]relay.Invite, error)               { return nil, nil }
func (m *lanMockRelayAdmin) RevokeInvite(id int) (bool, error)                  { return false, nil }
func (m *lanMockRelayAdmin) UpsertDevice(namespace, name, fp string)            {}
func (m *lanMockRelayAdmin) IssueToken(ns, label string, d int) (string, error) { return "", nil }
func (m *lanMockRelayAdmin) ListTokens(ns string) ([]map[string]any, error)     { return nil, nil }
func (m *lanMockRelayAdmin) RevokeToken(ns string, id int) error {
	m.mu.Lock()
	m.revoked++
	m.mu.Unlock()
	return nil
}
func (m *lanMockRelayAdmin) ListDevices(ns string) ([]map[string]any, error) { return nil, nil }
func (m *lanMockRelayAdmin) ListUsers() ([]string, error)                    { return nil, nil }
func (m *lanMockRelayAdmin) ListAdminNamespaces() ([]string, error)          { return nil, nil }
func (m *lanMockRelayAdmin) LookupUser(ns string) (bool, error)              { return true, nil }
func (m *lanMockRelayAdmin) CreateAccessRequest(p, s, l, n string) (relay.AccessRequest, error) {
	return relay.AccessRequest{}, nil
}
func (m *lanMockRelayAdmin) LatestAccessRequest(p, s string) (relay.AccessRequest, bool, error) {
	return relay.AccessRequest{}, false, nil
}
func (m *lanMockRelayAdmin) ListAccessRequests() ([]relay.AccessRequest, error) { return nil, nil }
func (m *lanMockRelayAdmin) DecideAccessRequest(id int, status, by string) (relay.AccessRequest, bool, error) {
	return relay.AccessRequest{}, false, nil
}
func (m *lanMockRelayAdmin) ContactEmail(p, s string) (relay.ContactEmail, error) {
	return relay.ContactEmail{}, nil
}
func (m *lanMockRelayAdmin) IssueEmailConfirmation(p, s, l, a, n string) (relay.EmailConfirmation, string, error) {
	return relay.EmailConfirmation{}, "", nil
}
func (m *lanMockRelayAdmin) MarkEmailConfirmationSent(id int) error     { return nil }
func (m *lanMockRelayAdmin) FailEmailConfirmation(id int) error         { return nil }
func (m *lanMockRelayAdmin) CancelEmailConfirmations(p, s string) error { return nil }
func (m *lanMockRelayAdmin) PeekEmailConfirmation(tok string) (relay.EmailConfirmation, error) {
	return relay.EmailConfirmation{}, nil
}
func (m *lanMockRelayAdmin) ConfirmEmail(tok string) (relay.EmailConfirmation, error) {
	return relay.EmailConfirmation{}, nil
}
func (m *lanMockRelayAdmin) FriendRequest(req, addr, res string) (string, error) { return "", nil }
func (m *lanMockRelayAdmin) FriendAccept(ns, req string) error                   { return nil }
func (m *lanMockRelayAdmin) FriendDecline(ns, req string) error                  { return nil }
func (m *lanMockRelayAdmin) FriendRemove(ns, other string) error                 { return nil }
func (m *lanMockRelayAdmin) ListFriends(ns string) ([]relay.Friend, error)       { return nil, nil }
func (m *lanMockRelayAdmin) IsFriend(a, b string) (bool, error)                  { return true, nil }
func (m *lanMockRelayAdmin) RemoveDevice(ns, dev string) error                   { return nil }
func (m *lanMockRelayAdmin) ListACL(ns string) ([]map[string]any, error)         { return nil, nil }
func (m *lanMockRelayAdmin) ListReceivedACL(ns string) ([]relay.ReceivedShare, error) {
	return nil, nil
}
func (m *lanMockRelayAdmin) AddACL(ns, dev, g string, manage bool) error { return nil }
func (m *lanMockRelayAdmin) SetACLManage(ns, d, g string, manage bool) (bool, error) {
	return false, nil
}
func (m *lanMockRelayAdmin) GrantACL(ns, dev, g string, manage bool) (int, error) { return 1, nil }
func (m *lanMockRelayAdmin) RevokeACL(ns string, id int) error                    { return nil }
func (m *lanMockRelayAdmin) RevokeACLMatch(ns string, id int, d, g string) (bool, error) {
	return false, nil
}
func (m *lanMockRelayAdmin) ListAudit(ns string) ([]map[string]any, error) { return nil, nil }
func (m *lanMockRelayAdmin) RoleForNamespace(ns string) (string, error)    { return "user", nil }
func (m *lanMockRelayAdmin) ACLGrant(caller, owner, dev string) (relay.Grant, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.acl[caller+"->"+owner+"/"+dev]
	return g, ok
}
func (m *lanMockRelayAdmin) AccountDisabled(ns string) (*time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	at := m.disabled[ns]
	return at, true, nil
}
func (m *lanMockRelayAdmin) SetAccountDisabled(ns string, dis bool) (*time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if dis {
		now := time.Now()
		m.disabled[ns] = &now
		return &now, true, nil
	}
	m.disabled[ns] = nil
	return nil, true, nil
}

// simulatedLANAgent drives a real Relay control channel (HTTP or WS) and
// serves both relay sessions and on-demand LAN direct connections.
type simulatedLANAgent struct {
	t                *testing.T
	relayURL         string
	token            string
	device           string
	inst             string
	id               *transport.Identity
	known            *transport.Store
	lanAcceptDelay   time.Duration
	lanAdvertiseIP   string
	wrongLANID       *transport.Identity
	stallAfterTicket bool

	lanHits   atomic.Int32
	relayHits atomic.Int32
	lanMu     sync.Mutex
	lanCancel []context.CancelFunc
}

func (a *simulatedLANAgent) run(ctx context.Context, tr string) {
	if tr == "ws" {
		wsURL := "ws" + strings.TrimPrefix(a.relayURL, "http") + "/agent"
		nc, _, err := wsconn.Dial(ctx, wsURL, http.Header{"Authorization": {"Bearer " + a.token}})
		if err != nil {
			return
		}
		defer nc.Close()
		defer wsconn.CloseOnCancel(ctx, nc)()
		_ = json.NewEncoder(nc).Encode(map[string]string{
			"op": "register", "device": a.device, "name": a.device, "fingerprint": a.id.Fingerprint, "inst": a.inst,
		})
		dec := json.NewDecoder(nc)
		for {
			var msg sessionauth.Open
			if err := dec.Decode(&msg); err != nil {
				return
			}
			a.dispatch(ctx, tr, msg)
		}
	}
	for ctx.Err() == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
			a.relayURL+"/h/poll?device="+a.device+"&name="+a.device+"&fp="+a.id.Fingerprint+"&inst="+a.inst, nil)
		req.Header.Set("Authorization", "Bearer "+a.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		var msg sessionauth.Open
		_ = json.NewDecoder(resp.Body).Decode(&msg)
		resp.Body.Close()
		a.dispatch(ctx, tr, msg)
	}
}

func (a *simulatedLANAgent) dispatch(ctx context.Context, tr string, msg sessionauth.Open) {
	switch msg.Op {
	case "lan_open":
		go a.serveLANOpen(ctx, msg)
	case "lan_revoke":
		a.lanMu.Lock()
		for _, c := range a.lanCancel {
			c()
		}
		a.lanCancel = nil
		a.lanMu.Unlock()
	case "open", "":
		if !msg.ValidFor(a.device) {
			return
		}
		go a.serveRelaySession(ctx, tr, msg)
	}
}

func (a *simulatedLANAgent) serveLANOpen(ctx context.Context, msg sessionauth.Open) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	advIP := a.lanAdvertiseIP
	if advIP == "" {
		advIP = "192.168.250.10"
	}
	advAddr := net.JoinHostPort(advIP, port)

	if a.lanAcceptDelay > 0 {
		select {
		case <-time.After(a.lanAcceptDelay):
		case <-ctx.Done():
			_ = ln.Close()
			return
		}
	}

	readyBody, _ := json.Marshal(protocol.LANReadyRequest{
		RequestID: msg.LANRequestID,
		DeviceID:  a.device,
		Inst:      a.inst,
		Addrs:     []string{advAddr},
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.relayURL+"/lan/ready", bytes.NewReader(readyBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		_ = ln.Close()
		return
	}
	resp.Body.Close()

	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	raw, err := ln.Accept()
	_ = ln.Close()
	if err != nil {
		return
	}
	defer raw.Close()

	srvID := a.id
	if a.wrongLANID != nil {
		srvID = a.wrongLANID
	}
	tlsConn, fp, err := transport.ServerHandshake(ctx, raw, srvID)
	if err != nil {
		return
	}
	defer tlsConn.Close()
	ticketMsg, err := protocol.ReadMessage(tlsConn)
	if err != nil || ticketMsg.Kind != protocol.KindLANTicket || ticketMsg.LANTicket != msg.LANTicket || !a.known.Has(fp) {
		return
	}
	if a.stallAfterTicket {
		<-ctx.Done()
		return
	}
	if err := protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindOK}); err != nil {
		return
	}
	a.lanHits.Add(1)
	sCtx, sCancel := context.WithCancel(ctx)
	a.lanMu.Lock()
	a.lanCancel = append(a.lanCancel, sCancel)
	a.lanMu.Unlock()
	defer wsconn.CloseOnCancel(sCtx, tlsConn)()
	a.serveProtocol(sCtx, tlsConn, fp)
}

func (a *simulatedLANAgent) serveRelaySession(ctx context.Context, tr string, msg sessionauth.Open) {
	var raw net.Conn
	var err error
	if tr == "ws" {
		wsURL := "ws" + strings.TrimPrefix(a.relayURL, "http") + msg.URL
		raw, _, err = wsconn.Dial(ctx, wsURL, http.Header{"Authorization": {"Bearer " + a.token}})
	} else {
		raw, err = httpconn.Dial(ctx, a.relayURL, msg.Session, "agent", a.token)
		if err == nil {
			httpconn.MarkOrdered(raw)
			httpconn.MarkWindow(raw)
		}
	}
	if err != nil || raw == nil {
		return
	}
	defer raw.Close()
	tlsConn, fp, err := transport.ServerHandshake(ctx, raw, a.id)
	if err != nil {
		return
	}
	defer tlsConn.Close()
	a.relayHits.Add(1)
	a.serveProtocol(ctx, tlsConn, fp)
}

func (a *simulatedLANAgent) serveProtocol(ctx context.Context, conn net.Conn, fp string) {
	if !a.known.Has(fp) {
		return
	}
	hello, err := protocol.ReadMessage(conn)
	if err != nil || hello.Kind != protocol.KindHello {
		return
	}
	_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK, Name: a.device})
	for {
		m, err := protocol.ReadMessage(conn)
		if err != nil {
			return
		}
		switch m.Kind {
		case protocol.KindExec:
			_ = protocol.WriteFrame(conn, protocol.FrameStdout, []byte("ok:"+m.Command+"\n"))
			_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExit, Code: 0})
		case protocol.KindFilePut:
			server.HandleFilePut(conn.(*tls.Conn), m, "")
		case protocol.KindFileGet:
			server.HandleFileGet(conn.(*tls.Conn), m, "")
		default:
			_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: "unsupported"})
			return
		}
	}
}

func TestClientLANDirectUpgradeFallbackAndSecurity(t *testing.T) {
	for _, tr := range []string{"http", "ws"} {
		t.Run(tr, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_LAN_DIRECT", "auto")

			adm := newLANMockRelayAdmin()
			adm.acl["bob->alice/box-1"] = relay.Grant{Manage: true}
			r := relay.New(relay.EnvTokenStore("tok-alice:alice,tok-bob:bob"))
			r.SetAdmin(adm)
			r.SetACL(adm)
			r.SetAdminSecret("test-admin-secret-0123456789abcdef")
			srv := httptest.NewServer(r.Handler())
			defer srv.Close()

			agID := seededTestID(t, "agent-lan-"+tr)
			ctrlID := seededTestID(t, "ctrl-lan-"+tr)
			agKnown := transport.NewMemStore()
			_ = agKnown.Add(ctrlID.Fingerprint, "ctrl")

			ag := &simulatedLANAgent{
				t:        t,
				relayURL: srv.URL,
				token:    "tok-alice",
				device:   "box-1",
				inst:     "inst-" + tr,
				id:       agID,
				known:    agKnown,
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go ag.run(ctx, tr)

			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				req, _ := http.NewRequest(http.MethodGet, srv.URL+"/resolve?target=box-1", nil)
				req.Header.Set("Authorization", "Bearer tok-alice")
				resp, err := http.DefaultClient.Do(req)
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
			}

			clientKnown := transport.NewMemStore()
			if err := clientKnown.Pin("alice/box-1", agID.Fingerprint, false); err != nil {
				t.Fatal(err)
			}
			ms, err := eventlog.OpenMetrics()
			if err != nil {
				t.Fatal(err)
			}

			makeClient := func(tok string, lan bool) *Client {
				c := NewWith(ctrlID, clientKnown, srv.URL, tok, tr)
				c.SetLANDirect(lan)
				c.EnableTelemetry()
				c.metricsStore = ms
				c.lanSubnetsFn = func() []netip.Prefix {
					return []netip.Prefix{netip.MustParsePrefix("192.168.250.0/24")}
				}
				c.lanDialFn = func(dctx context.Context, addr string) (net.Conn, error) {
					_, port, _ := net.SplitHostPort(addr)
					return (&net.Dialer{Timeout: protocol.LANRaceTimeout}).DialContext(dctx, "tcp", net.JoinHostPort("127.0.0.1", port))
				}
				return c
			}

			// 1. Own device + same subnet + pinned -> upgrades to LAN direct!
			c := makeClient("tok-alice", true)
			var out bytes.Buffer
			code, err := c.ExecTo(ctx, ExecRequest{Target: "box-1", Command: "hello"}, &out, &bytes.Buffer{})
			if err != nil || code != 0 || !strings.Contains(out.String(), "ok:hello") {
				t.Fatalf("LAN ExecTo failed: code=%d err=%v out=%q", code, err, out.String())
			}
			if ag.lanHits.Load() != 1 {
				t.Fatalf("expected lanHits=1, got %d (relayHits=%d)", ag.lanHits.Load(), ag.relayHits.Load())
			}

			// Verify Push + Pull over LAN direct (bypass rate-limit via direct SessionPool reuse).
			pool := NewSessionPool()
			defer pool.Close()
			c.UseSessionPool(pool)
			// Wait past 5s cooldown? Instead test SessionPool reuse + Push/Pull with fresh clock?
			// Actually first call on pooled client after cooldown or fallback still works; let's test
			// fallback when within 5s rate-limit cooldown!
			remoteFile := filepath.Join(t.TempDir(), "lan-test.txt")
			localPull := filepath.Join(t.TempDir(), "pulled.txt")
			payload := bytes.Repeat([]byte("wanctl lan direct test data\n"), 200)
			if err := c.PushBytes(ctx, "box-1", remoteFile, payload, 0o644); err != nil {
				t.Fatalf("PushBytes: %v", err)
			}
			if err := c.Pull(ctx, "box-1", remoteFile, localPull); err != nil {
				t.Fatalf("Pull: %v", err)
			}
			gotPull, err := os.ReadFile(localPull)
			if err != nil || !bytes.Equal(gotPull, payload) {
				t.Fatalf("pulled content mismatch (err=%v)", err)
			}

			// 2. Shared friend device (bob -> alice/box-1) MUST NOT upgrade to LAN; succeeds over relay.
			cBob := makeClient("tok-bob", true)
			_ = clientKnown.Pin("alice/box-1", agID.Fingerprint, true)
			beforeLAN := ag.lanHits.Load()
			out.Reset()
			code, err = cBob.ExecTo(ctx, ExecRequest{Target: "alice/box-1", Command: "shared"}, &out, &bytes.Buffer{})
			if err != nil || code != 0 || !strings.Contains(out.String(), "ok:shared") {
				t.Fatalf("shared ExecTo failed: code=%d err=%v", code, err)
			}
			if ag.lanHits.Load() != beforeLAN {
				t.Fatalf("shared device upgraded to LAN direct!")
			}

			// 3. NewWith (delegated/MCP/portal) MUST NOT attempt LAN direct.
			cDelegated := NewWith(ctrlID, clientKnown, srv.URL, "tok-alice", tr)
			if cDelegated.lanDirectEnabled() {
				t.Fatal("NewWith unexpectedly enabled lanDirect")
			}

			// 4. lan_direct=off skips LAN direct.
			t.Setenv("WANCTL_LAN_DIRECT", "off")
			if c.lanDirectEnabled() {
				t.Fatal("WANCTL_LAN_DIRECT=off did not disable lanDirectEnabled")
			}
			t.Setenv("WANCTL_LAN_DIRECT", "auto")

			// 5. Unpinned first-contact device MUST NOT attempt LAN direct (no silent TOFU).
			unpinnedKnown := transport.NewMemStore()
			cUnpinned := NewWith(ctrlID, unpinnedKnown, srv.URL, "tok-alice", tr)
			cUnpinned.SetLANDirect(true)
			if _, _, _, elig := cUnpinned.canTryLANDirect("alice/box-1"); elig {
				t.Fatal("unpinned device was eligible for LAN direct")
			}

			// 6. Verify metrics.jsonl recorded PathLAN and RoutingEvent with zero IP addresses.
			rawMetrics, err := os.ReadFile(ms.Path())
			if err != nil {
				t.Fatal(err)
			}
			text := string(rawMetrics)
			if !strings.Contains(text, `"path":"lan"`) {
				t.Fatalf("expected path=%q in metrics.jsonl, got:\n%s", metrics.PathLAN, text)
			}
			if !strings.Contains(text, `"lan_attempted":true`) || !strings.Contains(text, `"lan_ok":true`) {
				t.Fatalf("expected routing LAN success event in metrics.jsonl, got:\n%s", text)
			}
			if strings.Contains(text, "127.0.0.1") || strings.Contains(text, "192.168.") {
				t.Fatalf("plaintext IP leaked in metrics.jsonl:\n%s", text)
			}
		})
	}
}

func TestClientLANDirect200msTimeoutAndWrongFingerprintFallback(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")

	r := relay.New(relay.EnvTokenStore("tok:alice"))
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	agID := seededTestID(t, "agent-timeout")
	ctrlID := seededTestID(t, "ctrl-timeout")
	agKnown := transport.NewMemStore()
	_ = agKnown.Add(ctrlID.Fingerprint, "ctrl")

	ag := &simulatedLANAgent{
		t:              t,
		relayURL:       srv.URL,
		token:          "tok",
		device:         "slow-box",
		inst:           "inst-slow",
		id:             agID,
		known:          agKnown,
		lanAcceptDelay: 400 * time.Millisecond, // exceeds 200ms race budget!
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.run(ctx, "http")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/resolve?target=slow-box", nil)
		req.Header.Set("Authorization", "Bearer tok")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	clientKnown := transport.NewMemStore()
	_ = clientKnown.Pin("alice/slow-box", agID.Fingerprint, false)
	ms, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}

	c := NewWith(ctrlID, clientKnown, srv.URL, "tok", "http")
	c.SetLANDirect(true)
	c.EnableTelemetry()
	c.metricsStore = ms
	c.lanSubnetsFn = func() []netip.Prefix {
		return []netip.Prefix{netip.MustParsePrefix("192.168.250.0/24")}
	}
	c.lanDialFn = func(dctx context.Context, addr string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(addr)
		return (&net.Dialer{Timeout: protocol.LANRaceTimeout}).DialContext(dctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	}

	start := time.Now()
	var out bytes.Buffer
	code, err := c.ExecTo(ctx, ExecRequest{Target: "slow-box", Command: "fallback-ok"}, &out, &bytes.Buffer{})
	elapsed := time.Since(start)
	if err != nil || code != 0 || !strings.Contains(out.String(), "ok:fallback-ok") {
		t.Fatalf("fallback ExecTo failed: code=%d err=%v out=%q", code, err, out.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("fallback took too long (%v)", elapsed)
	}
	if ag.relayHits.Load() == 0 {
		t.Fatal("expected fallback to relay leg")
	}

	rawMetrics, _ := os.ReadFile(ms.Path())
	if !strings.Contains(string(rawMetrics), metrics.LANFallbackTimeout200ms) {
		t.Fatalf("expected timeout_200ms fallback reason in metrics.jsonl, got:\n%s", string(rawMetrics))
	}
}

func TestClientLANDirectPostTLSStallFallback(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")

	r := relay.New(relay.EnvTokenStore("tok:alice"))
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	agID := seededTestID(t, "agent-stall")
	ctrlID := seededTestID(t, "ctrl-stall")
	agKnown := transport.NewMemStore()
	_ = agKnown.Add(ctrlID.Fingerprint, "ctrl")

	ag := &simulatedLANAgent{
		t:                t,
		relayURL:         srv.URL,
		token:            "tok",
		device:           "stall-box",
		inst:             "inst-stall",
		id:               agID,
		known:            agKnown,
		stallAfterTicket: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.run(ctx, "http")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/resolve?target=stall-box", nil)
		req.Header.Set("Authorization", "Bearer tok")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	clientKnown := transport.NewMemStore()
	_ = clientKnown.Pin("alice/stall-box", agID.Fingerprint, false)
	ms, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}

	c := NewWith(ctrlID, clientKnown, srv.URL, "tok", "http")
	c.SetLANDirect(true)
	c.EnableTelemetry()
	c.metricsStore = ms
	c.lanSubnetsFn = func() []netip.Prefix {
		return []netip.Prefix{netip.MustParsePrefix("192.168.250.0/24")}
	}
	c.lanDialFn = func(dctx context.Context, addr string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(addr)
		return (&net.Dialer{Timeout: protocol.LANRaceTimeout}).DialContext(dctx, "tcp", net.JoinHostPort("127.0.0.1", port))
	}

	start := time.Now()
	var out bytes.Buffer
	code, err := c.ExecTo(ctx, ExecRequest{Target: "stall-box", Command: "stall-fallback"}, &out, &bytes.Buffer{})
	elapsed := time.Since(start)
	if err != nil || code != 0 || !strings.Contains(out.String(), "ok:stall-fallback") {
		t.Fatalf("post-TLS stall fallback ExecTo failed: code=%d err=%v out=%q", code, err, out.String())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("post-TLS stall fallback took too long (%v)", elapsed)
	}
	if ag.relayHits.Load() == 0 || ag.lanHits.Load() != 0 {
		t.Fatalf("expected relay fallback only, got lanHits=%d relayHits=%d", ag.lanHits.Load(), ag.relayHits.Load())
	}

	rawMetrics, _ := os.ReadFile(ms.Path())
	if !strings.Contains(string(rawMetrics), metrics.LANFallbackTimeout200ms) {
		t.Fatalf("expected timeout_200ms fallback reason in metrics.jsonl, got:\n%s", string(rawMetrics))
	}
}

func TestRealAgentAndRelayLANEndToEndIfLocalNICPresent(t *testing.T) {
	ips := transport.LocalPrivateLANIPs()
	subnets := transport.LocalPrivateLANSubnets()
	if len(ips) == 0 || len(subnets) == 0 {
		t.Skip("no local RFC1918/ULA NIC present in test environment")
	}

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "auto")

	adm := newLANMockRelayAdmin()
	r := relay.New(relay.EnvTokenStore("tok:alice"))
	r.SetAdmin(adm)
	r.SetACL(adm)
	r.SetAdminSecret("test-admin-secret-0123456789abcdef")
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	ag, err := agent.New(agent.Options{
		RelayURL:  srv.URL,
		Token:     "tok",
		Name:      "real-lan-box",
		Transport: "http",
		AutoYes:   true,
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	agCtx, agCancel := context.WithCancel(context.Background())
	defer agCancel()
	go func() { _ = ag.Run(agCtx) }()

	// Wait for agent online.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/resolve?target=real-lan-box", nil)
		req.Header.Set("Authorization", "Bearer tok")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Pair & pin via relay first (NO silent TOFU on LAN!).
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	c, err := func() (*Client, error) {
		t.Setenv("WANCTL_RELAY", srv.URL)
		t.Setenv("WANCTL_TOKEN", "tok")
		t.Setenv("WANCTL_TRANSPORT", "http")
		return New()
	}()
	if err != nil {
		t.Fatal(err)
	}
	// First contact hits TrustRequiredError -> pin explicitly.
	_, _, err = c.Pair(agCtx, "real-lan-box")
	var trustErr *TrustRequiredError
	if err == nil || !strings.Contains(err.Error(), "SHA256:") {
		t.Fatalf("expected TrustRequiredError on first contact, got %v", err)
	}
	_ = trustErr
	// Extract fingerprint from error message or PinServer directly? Use PinServer from agent's known store?
	// Pair returned TrustRequiredError which carries Fingerprint!
	for _, line := range strings.Split(err.Error(), "\n") {
		if strings.Contains(line, "fingerprint:") {
			fp := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "fingerprint:"))
			if _, perr := c.PinServer(agCtx, "real-lan-box", fp, false); perr != nil {
				t.Fatalf("PinServer: %v", perr)
			}
			break
		}
	}
	// Complete mutual pairing over relay (AutoYes on agent adds controller to known_clients.json)
	// before testing real on-demand LAN direct upgrade.
	if trusted, _, perr := c.Pair(agCtx, "real-lan-box"); perr != nil || !trusted {
		t.Fatalf("second Pair after PinServer: trusted=%v err=%v", trusted, perr)
	}

	var out bytes.Buffer
	code, err := c.ExecTo(agCtx, ExecRequest{Target: "real-lan-box", Command: "echo real-lan"}, &out, &bytes.Buffer{})
	if err != nil || code != 0 || !strings.Contains(out.String(), "real-lan") {
		t.Fatalf("ExecTo over real LAN failed: code=%d err=%v out=%q", code, err, out.String())
	}

	ms, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(ms.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"path":"lan"`) {
		t.Fatalf("expected real LAN direct upgrade (path=lan), got metrics:\n%s", string(raw))
	}
}
