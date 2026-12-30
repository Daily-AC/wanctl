package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/httpstream"
	"wanctl/internal/protocol"
	"wanctl/internal/sessionauth"
	"wanctl/internal/wsconn"
)

type lanTestStore struct {
	tokens    map[string]string
	delegated map[string]delegation.Access
}

func (s *lanTestStore) Resolve(token string) (string, bool) {
	ns, ok := s.tokens[token]
	return ns, ok
}

func (s *lanTestStore) ResolveAccess(token string) (delegation.Access, bool) {
	if a, ok := s.delegated[token]; ok {
		return a, true
	}
	if ns, ok := s.tokens[token]; ok {
		return delegation.Access{Namespace: ns}, true
	}
	return delegation.Access{}, false
}

func postJSONReq(t *testing.T, url, token string, body any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestRelayLANTicketOwnDeviceOnlyACL(t *testing.T) {
	store := &lanTestStore{
		tokens: map[string]string{
			"tok-alice":  "alice",
			"tok-bob":    "bob",
			"tok-portal": "portal",
		},
		delegated: map[string]delegation.Access{
			"tok-delegated": {
				Namespace:             "alice",
				Delegated:             true,
				GrantID:               "g1",
				CredentialID:          "c1",
				ControllerFingerprint: "SHA256:ctrl",
				ExpiresAt:             time.Now().Add(time.Hour),
				Devices:               []delegation.Device{{Namespace: "alice", ID: "dev1"}},
			},
		},
	}
	adm := newFakeNodeAdmin()
	adm.acl["bob->alice/dev1"] = Grant{Manage: true}

	r := New(store)
	r.SetAdmin(adm)
	r.SetACL(adm)
	r.SetPortalNS("portal")
	r.SetAdminSecret("test-admin-secret-0123456789abcdef")

	r.hmu.Lock()
	r.hagents["alice/dev1"] = &httpAgent{
		ns:       "alice",
		device:   "dev1",
		inst:     "inst-1",
		lastSeen: time.Now(),
		open:     make(chan sessionauth.Open, 8),
		changed:  make(chan struct{}),
	}
	r.hmu.Unlock()

	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	// 1. Shared friend device (bob dialing alice/dev1): strictly 403.
	resp := postJSONReq(t, srv.URL+"/lan/ticket", "tok-bob", protocol.LANTicketRequest{Target: "alice/dev1"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("shared friend /lan/ticket = %d, want 403", resp.StatusCode)
	}

	// 2. Delegated token: strictly 403.
	resp = postJSONReq(t, srv.URL+"/lan/ticket", "tok-delegated", protocol.LANTicketRequest{Target: "alice/dev1"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("delegated /lan/ticket = %d, want 403", resp.StatusCode)
	}

	// 3. Portal namespace: strictly 403.
	resp = postJSONReq(t, srv.URL+"/lan/ticket", "tok-portal", protocol.LANTicketRequest{Target: "alice/dev1"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("portal /lan/ticket = %d, want 403", resp.StatusCode)
	}

	// 4. Disabled account: strictly 403.
	now := time.Now()
	adm.mu.Lock()
	adm.disabled["alice"] = &now
	adm.mu.Unlock()
	resp = postJSONReq(t, srv.URL+"/lan/ticket", "tok-alice", protocol.LANTicketRequest{Target: "alice/dev1"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disabled account /lan/ticket = %d, want 403", resp.StatusCode)
	}
}

func TestRelayLANSignalingHTTPAndWSAndCandidateValidation(t *testing.T) {
	store := &lanTestStore{
		tokens: map[string]string{
			"tok-alice": "alice",
			"tok-bob":   "bob",
		},
	}
	r := New(store)
	clk := httpstream.NewSimClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	r.SetClock(clk)

	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	// Test HTTP /h/poll delivery + /lan/ready candidate validation.
	pollDone := make(chan sessionauth.Open, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/h/poll?device=dev-http&inst=inst-h", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		var msg sessionauth.Open
		_ = json.NewDecoder(resp.Body).Decode(&msg)
		pollDone <- msg
	}()

	// Wait for httpAgent registration.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.deviceLiveLocal("alice", "dev-http") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	ticketCh := make(chan *http.Response, 1)
	go func() {
		ticketCh <- postJSONReq(t, srv.URL+"/lan/ticket", "tok-alice", protocol.LANTicketRequest{Target: "dev-http"})
	}()

	openMsg := <-pollDone
	if openMsg.Op != "lan_open" || openMsg.LANRequestID == "" || openMsg.LANTicket == "" {
		t.Fatalf("unexpected HTTP lan_open payload: %+v", openMsg)
	}

	// Reject invalid candidate addresses in /lan/ready.
	badAddrs := []string{
		"127.0.0.1:4000",
		"169.254.1.5:4000",
		"100.64.0.5:4000",
		"8.8.8.8:4000",
		"224.0.0.1:4000",
		"[::1]:4000",
		"localhost:4000",
	}
	for i, bad := range badAddrs {
		resp := postJSONReq(t, srv.URL+"/lan/ready", "tok-alice", protocol.LANReadyRequest{
			RequestID: openMsg.LANRequestID,
			DeviceID:  "dev-http",
			Inst:      "inst-h",
			Addrs:     []string{bad},
		})
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("case %d (%s): /lan/ready = %d, want 400", i, bad, resp.StatusCode)
		}
		// Since bad /lan/ready cancels the ticket, finish reading ticketCh and mint a new one after cooldown.
		tr := <-ticketCh
		tr.Body.Close()
		clk.Advance(time.Minute + time.Second)

		go func() {
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/h/poll?device=dev-http&inst=inst-h", nil)
			req.Header.Set("Authorization", "Bearer tok-alice")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var msg sessionauth.Open
			_ = json.NewDecoder(resp.Body).Decode(&msg)
			pollDone <- msg
		}()
		time.Sleep(15 * time.Millisecond)
		go func() {
			ticketCh <- postJSONReq(t, srv.URL+"/lan/ticket", "tok-alice", protocol.LANTicketRequest{Target: "dev-http"})
		}()
		openMsg = <-pollDone
	}

	// Wrong inst / empty device_id / wrong namespace must fail with 403.
	resp := postJSONReq(t, srv.URL+"/lan/ready", "tok-alice", protocol.LANReadyRequest{
		RequestID: openMsg.LANRequestID,
		DeviceID:  "",
		Inst:      "inst-h",
		Addrs:     []string{"192.168.1.50:4444"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("empty device_id /lan/ready = %d, want 403", resp.StatusCode)
	}

	resp = postJSONReq(t, srv.URL+"/lan/ready", "tok-bob", protocol.LANReadyRequest{
		RequestID: openMsg.LANRequestID,
		DeviceID:  "dev-http",
		Inst:      "inst-h",
		Addrs:     []string{"192.168.1.50:4444"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong namespace /lan/ready = %d, want 403", resp.StatusCode)
	}

	// Valid /lan/ready delivers ticket + addrs.
	resp = postJSONReq(t, srv.URL+"/lan/ready", "tok-alice", protocol.LANReadyRequest{
		RequestID: openMsg.LANRequestID,
		DeviceID:  "dev-http",
		Inst:      "inst-h",
		Addrs:     []string{"192.168.1.50:4444"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid /lan/ready = %d, want 200", resp.StatusCode)
	}
	tResp := <-ticketCh
	defer tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK {
		t.Fatalf("/lan/ticket = %d, want 200", tResp.StatusCode)
	}
	var tr protocol.LANTicketResponse
	if err := json.NewDecoder(tResp.Body).Decode(&tr); err != nil {
		t.Fatal(err)
	}
	if tr.Ticket != openMsg.LANTicket || len(tr.Addrs) != 1 || tr.Addrs[0] != "192.168.1.50:4444" {
		t.Fatalf("unexpected LANTicketResponse: %+v", tr)
	}

	// Test WS /agent delivery + /lan/ticket rate limits.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/agent"
	hdr := http.Header{"Authorization": {"Bearer tok-alice"}}
	wsConn, _, err := wsconn.Dial(context.Background(), wsURL, hdr)
	if err != nil {
		t.Fatalf("wsconn.Dial: %v", err)
	}
	defer wsConn.Close()
	if err := json.NewEncoder(wsConn).Encode(map[string]string{
		"op": "register", "device": "dev-ws", "inst": "inst-w",
	}); err != nil {
		t.Fatal(err)
	}
	for time.Now().Before(time.Now().Add(time.Second)) {
		if r.deviceLiveLocal("alice", "dev-ws") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	clk.Advance(protocol.LANTicketDeviceCooldown + time.Second)
	wsTicketCh := make(chan *http.Response, 1)
	go func() {
		wsTicketCh <- postJSONReq(t, srv.URL+"/lan/ticket", "tok-alice", protocol.LANTicketRequest{Target: "dev-ws"})
	}()
	var wsOpen sessionauth.Open
	if err := json.NewDecoder(wsConn).Decode(&wsOpen); err != nil {
		t.Fatalf("decode WS lan_open: %v", err)
	}
	if wsOpen.Op != "lan_open" || wsOpen.Device != "dev-ws" {
		t.Fatalf("unexpected WS open: %+v", wsOpen)
	}
	r2 := postJSONReq(t, srv.URL+"/lan/ready", "tok-alice", protocol.LANReadyRequest{
		RequestID: wsOpen.LANRequestID,
		DeviceID:  "dev-ws",
		Inst:      "inst-w",
		Addrs:     []string{"10.0.0.20:5555"},
	})
	r2.Body.Close()
	wsResp := <-wsTicketCh
	wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusOK {
		t.Fatalf("WS /lan/ticket = %d, want 200", wsResp.StatusCode)
	}

	// Rate limit: immediate second request for dev-ws within 5s must be 429.
	rlResp := postJSONReq(t, srv.URL+"/lan/ticket", "tok-alice", protocol.LANTicketRequest{Target: "dev-ws"})
	rlResp.Body.Close()
	if rlResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("cooldown /lan/ticket = %d, want 429", rlResp.StatusCode)
	}
}

func TestRelayLANRevokeOnTokenRevokeAndAccountDisable(t *testing.T) {
	store := &lanTestStore{tokens: map[string]string{"tok-alice": "alice"}}
	adm := newFakeNodeAdmin()
	r := New(store)
	r.SetAdmin(adm)
	r.SetAdminSecret("test-admin-secret-0123456789abcdef")

	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	// Connect one WS agent and one HTTP agent in alice.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/agent"
	wsConn, _, err := wsconn.Dial(context.Background(), wsURL, http.Header{"Authorization": {"Bearer tok-alice"}})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()
	_ = json.NewEncoder(wsConn).Encode(map[string]string{"op": "register", "device": "dev-ws", "inst": "i1"})

	httpOpen := make(chan sessionauth.Open, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/h/poll?device=dev-http&inst=i2", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		var msg sessionauth.Open
		_ = json.NewDecoder(resp.Body).Decode(&msg)
		httpOpen <- msg
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.deviceLiveLocal("alice", "dev-ws") && r.deviceLiveLocal("alice", "dev-http") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/tokens/revoke", bytes.NewReader([]byte(`{"namespace":"alice","id":1}`)))
	req.Header.Set("X-Admin-Secret", "test-admin-secret-0123456789abcdef")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/admin/tokens/revoke = %d, want 200", resp.StatusCode)
	}

	var wsRevoke sessionauth.Open
	if err := json.NewDecoder(wsConn).Decode(&wsRevoke); err != nil {
		t.Fatalf("read WS revoke: %v", err)
	}
	if wsRevoke.Op != "lan_revoke" {
		t.Fatalf("WS msg = %+v, want lan_revoke", wsRevoke)
	}
	hRevoke := <-httpOpen
	if hRevoke.Op != "lan_revoke" {
		t.Fatalf("HTTP msg = %+v, want lan_revoke", hRevoke)
	}
}

func TestRelayLANDeviceRemovePropagatesToSatellite(t *testing.T) {
	const adminSecret = "test-admin-secret-0123456789abcdef"
	store := &lanTestStore{tokens: map[string]string{"tok-alice": "alice"}}
	adm := newFakeNodeAdmin()

	primary := New(store)
	primary.SetAdmin(adm)
	primary.SetAdminSecret(adminSecret)
	primary.SetNodeInfo("primary", "us-east", "")
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()

	sat := New(store)
	sat.SetAdminSecret(adminSecret)
	sat.SetNodeInfo("sat-1", "eu-west", "")
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()

	regReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/nodes/register",
		bytes.NewReader([]byte(`{"id":"sat-1","url":"`+satSrv.URL+`","region":"eu-west"}`)))
	regReq.Header.Set("X-Admin-Secret", adminSecret)
	regReq.Header.Set("Content-Type", "application/json")
	regResp, err := http.DefaultClient.Do(regReq)
	if err != nil {
		t.Fatal(err)
	}
	regResp.Body.Close()
	if regResp.StatusCode != http.StatusOK {
		t.Fatalf("register satellite = %d, want 200", regResp.StatusCode)
	}

	// Connect agent to the satellite relay.
	wsURL := "ws" + strings.TrimPrefix(satSrv.URL, "http") + "/agent"
	wsConn, _, err := wsconn.Dial(context.Background(), wsURL, http.Header{"Authorization": {"Bearer tok-alice"}})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()
	_ = json.NewEncoder(wsConn).Encode(map[string]string{"op": "register", "device": "dev-sat", "inst": "i-sat"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sat.deviceLiveLocal("alice", "dev-sat") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sat.deviceLiveLocal("alice", "dev-sat") {
		t.Fatal("satellite agent did not register in time")
	}

	// Trigger adminDeviceRemove on primary -> satellite-connected agent must receive lan_revoke!
	rmReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/devices/remove",
		bytes.NewReader([]byte(`{"namespace":"alice","device":"dev-sat"}`)))
	rmReq.Header.Set("X-Admin-Secret", adminSecret)
	rmReq.Header.Set("Content-Type", "application/json")
	rmResp, err := http.DefaultClient.Do(rmReq)
	if err != nil {
		t.Fatal(err)
	}
	rmResp.Body.Close()
	if rmResp.StatusCode != http.StatusOK {
		t.Fatalf("/admin/devices/remove = %d, want 200", rmResp.StatusCode)
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var satRevoke sessionauth.Open
	if err := json.NewDecoder(wsConn).Decode(&satRevoke); err != nil {
		t.Fatalf("read satellite WS lan_revoke: %v", err)
	}
	if satRevoke.Op != "lan_revoke" || satRevoke.Device != "dev-sat" || satRevoke.LANReason != "device_removed" {
		t.Fatalf("unexpected satellite revoke msg: %+v", satRevoke)
	}
}

func TestLANRetryAfterUsesRemainingQuotaWindow(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name    string
		last    time.Duration
		quota   bool
		seconds string
		scope   string
	}{
		{"device", 3200 * time.Millisecond, false, "2", ""},
		{"namespace", 6 * time.Second, true, "44", "namespace"},
		{"both", 0, true, "44", "namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(EnvTokenStore("synthetic:owner"))
			defer r.Close()
			r.SetClock(httpstream.NewSimClock(now))
			r.hagents["owner/box"] = &httpAgent{ns: "owner", device: "box", lastSeen: now, open: make(chan sessionauth.Open, 1)}
			r.lanRateDevice = map[string]time.Time{"owner/box": now.Add(-tc.last)}
			if tc.quota {
				r.lanRateNS = map[string][]time.Time{"owner": {
					now.Add(-time.Second), now.Add(-16*time.Second - 400*time.Millisecond), now, now, now,
				}}
			}
			req := httptest.NewRequest(http.MethodPost, "/lan/ticket", strings.NewReader(`{"target":"owner/box"}`))
			req.Header.Set("Authorization", "Bearer synthetic")
			rec := httptest.NewRecorder()
			r.handleLANTicket(rec, req)
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != tc.seconds || rec.Header().Get(protocol.LANRateScopeHeader) != tc.scope {
				t.Fatalf("status=%d retry=%q scope=%q", rec.Code, rec.Header().Get("Retry-After"), rec.Header().Get(protocol.LANRateScopeHeader))
			}
			if len(r.lanTickets) != 0 || len(r.hagents["owner/box"].open) != 0 {
				t.Fatal("rate-limited request opened a listener")
			}
		})
	}
}

func TestLANReadyWaitIsNegotiated(t *testing.T) {
	for _, tc := range []struct {
		name, header, reason string
		wait                 time.Duration
	}{
		{"legacy", "", "timeout_200ms", 200 * time.Millisecond},
		{"extended", "1", "ready_timeout", 500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(EnvTokenStore("synthetic:owner"))
			defer r.Close()
			clock := httpstream.NewSimClock(time.Unix(1700000000, 0))
			r.SetClock(clock)
			opens := make(chan sessionauth.Open, 1)
			r.hagents["owner/box"] = &httpAgent{ns: "owner", device: "box", lastSeen: clock.Now(), open: opens}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/lan/ticket", strings.NewReader(`{"target":"owner/box"}`))
			req.Header.Set("Authorization", "Bearer synthetic")
			if tc.header != "" {
				req.Header.Set(protocol.LANNegotiationHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); r.handleLANTicket(rec, req) }()
			deadline := time.Now().Add(2 * time.Second)
			for clock.Waiters() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if clock.Waiters() != 1 {
				t.Fatal("relay did not park the ready timer")
			}
			open := <-opens
			if open.Op != "lan_open" || open.ExpiresAt.Sub(clock.Now()) != 10*time.Second {
				t.Fatal("unexpected open or altered ticket TTL")
			}
			clock.Advance(tc.wait - time.Millisecond)
			if clock.Waiters() != 1 {
				t.Fatal("ready timer fired early")
			}
			clock.Advance(time.Millisecond)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("relay exceeded ready deadline")
			}
			var reply protocol.LANTicketResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || reply.Reason != tc.reason || reply.Ticket != "" || len(r.lanTickets) != 0 {
				t.Fatalf("invalid timeout response or uncollected ticket (reason=%q)", reply.Reason)
			}
		})
	}
}
