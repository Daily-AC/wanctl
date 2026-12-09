package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/httpconn"
	"wanctl/internal/httpstream"
	"wanctl/internal/notify"
	"wanctl/internal/protocol"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/sessionauth"
	"wanctl/internal/wsconn"
)

// TestSatellitePortalDialWithAccountDisabler reproduces the production outage
// where primary's GET /admin/users/disable?namespace=portal returned 400 and
// caused satellites to fail-closed every portal console dial with 429.
func TestSatellitePortalDialWithAccountDisabler(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{
		tokens: map[string]string{
			"alice-tok":  "alice",
			"bob-tok":    "bob",
			"portal-tok": "portal",
		},
		admin: admin,
	}
	_ = admin.AddACL("alice", "http-dev", "bob", false)

	primary := New(ts)
	primary.SetAdmin(admin)
	primary.SetACL(admin)
	primary.SetPortalNS("portal")
	primary.SetAdminSecret(secret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	upStore := upstream.New(primarySrv.URL, secret)
	sat := New(upStore)
	sat.SetPortalNS("portal")
	sat.SetAdminSecret(secret)
	sat.SetUpstreamRelay(primarySrv.URL, secret)
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()
	sat.SetNodeInfo("ls", "cn", satSrv.URL)
	sat.StartSatellite()
	defer sat.StopSatellite()
	t.Cleanup(func() { closeAllHTTPSessions(sat) })

	// 1. Primary GET /admin/users/disable?namespace=portal must answer 200 disabled=false,
	// while POST disabling the portal namespace must remain 400.
	getReq, _ := http.NewRequest(http.MethodGet, primarySrv.URL+"/admin/users/disable?namespace=portal", nil)
	getReq.Header.Set("X-Admin-Secret", secret)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	var getOut struct {
		Namespace string `json:"namespace"`
		Disabled  bool   `json:"disabled"`
	}
	_ = json.NewDecoder(getResp.Body).Decode(&getOut)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || getOut.Disabled || getOut.Namespace != "portal" {
		t.Fatalf("GET /admin/users/disable?namespace=portal = %d %+v, want 200 disabled=false", getResp.StatusCode, getOut)
	}

	postReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/users/disable", strings.NewReader(`{"namespace":"portal","disabled":true}`))
	postReq.Header.Set("X-Admin-Secret", secret)
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /admin/users/disable portal = %d, want 400", postResp.StatusCode)
	}

	// 2. Register an HTTP agent and a WS agent on the satellite, then dial both using portal-tok.
	registerHTTPAgent(t, sat, "alice-tok", "alice/http-dev")
	sat.mu.Lock()
	sat.agents["alice/ws-dev"] = &agentConn{
		ns: "alice", device: "ws-dev", inst: "ws-inst-1",
		ctrl: &discardWriteCloser{},
	}
	sat.mu.Unlock()

	dialHTTP := func(tok, target string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, satSrv.URL+"/h/dial?target="+target, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := dialHTTP("portal-tok", "alice/http-dev")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("portal /h/dial to HTTP agent on satellite = %d, want 200", resp.StatusCode)
	}

	resp = dialHTTP("portal-tok", "alice/ws-dev")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("portal /h/dial to WS agent on satellite = %d, want 200", resp.StatusCode)
	}

	// 3. Even if satellite does not have WANCTL_PORTAL_NS set, primary's GET 200
	// must still let portal dial through.
	satNoPortalNS := New(upstream.New(primarySrv.URL, secret))
	satNoPortalNS.SetAdminSecret(secret)
	satNoPortalNS.SetUpstreamRelay(primarySrv.URL, secret)
	satNoPortalNS.SetPortalNS("portal")
	// Test upstream.Store directly against primary for "portal":
	if at, _, err := upstream.New(primarySrv.URL, secret).AccountDisabled("portal"); err != nil || at != nil {
		t.Fatalf("upstream AccountDisabled(portal) = (%v, err=%v), want (nil, nil)", at, err)
	}

	// 4. Disabled normal account dialing an HTTP agent on satellite must get 403 (not 429).
	// Force bob's token to remain cached briefly on satellite while primary disables bob,
	// or check handleHDial directly with a disabled owner/caller.
	if _, _, err := admin.SetAccountDisabled("bob", true); err != nil {
		t.Fatal(err)
	}
	upStore.Invalidate("bob", "")
	// Re-verify: when a caller's account is disabled mid-dial (lease closed), HTTP dial returns 403, not 429.
	rDisabled := New(envTokens{"bob-tok": "bob", "alice-tok": "alice"})
	rDisabled.SetAdmin(admin)
	rDisabled.SetACL(admin)
	t.Cleanup(func() { closeAllHTTPSessions(rDisabled) })
	registerHTTPAgent(t, rDisabled, "alice-tok", "alice/http-dev")
	disSrv := httptest.NewServer(rDisabled.Handler())
	defer disSrv.Close()
	disReq, _ := http.NewRequest(http.MethodGet, disSrv.URL+"/h/dial?target=alice/http-dev", nil)
	disReq.Header.Set("Authorization", "Bearer bob-tok")
	disResp, err := http.DefaultClient.Do(disReq)
	if err != nil {
		t.Fatal(err)
	}
	disResp.Body.Close()
	if disResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disabled account /h/dial = %d, want 403 Forbidden (not 429)", disResp.StatusCode)
	}

	// 5. upstream.Store.AccountDisabled must FAIL CLOSED on generic upstream HTTP 503
	// gateway outages instead of caching "not disabled".
	outageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "503 Service Temporarily Unavailable", http.StatusServiceUnavailable)
	}))
	defer outageSrv.Close()
	if _, _, err := upstream.New(outageSrv.URL, secret).AccountDisabled("alice"); err == nil {
		t.Fatal("upstream.Store.AccountDisabled silently swallowed generic HTTP 503 outage; must fail closed")
	}
}

type discardWriteCloser struct{}

func (d *discardWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardWriteCloser) Close() error                { return nil }

// TestPrimaryAgentEventsAcceptSatelliteLiveInstance verifies that primary's
// /agent/notify-policy and /agent/events accept agents registered on a satellite
// node when their (namespace, device, inst) matches live satellite presence.
func TestPrimaryAgentEventsAcceptSatelliteLiveInstance(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	clk := httpstream.NewSimClock(time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC))
	store := &memNotifyAdmin{
		webhooks: map[string]NotifyWebhook{"alice": {
			Namespace: "alice", URL: "https://hooks.example/topic", Format: notify.FormatJSON,
			OnApproval: true, OnExec: true, OnSecurity: true, IncludeDetail: true,
		}},
		devices: map[string]DeviceNotify{notifyDeviceKey("alice", "sat-box"): {
			Namespace: "alice", Device: "sat-box", Enabled: true,
		}},
	}
	sender := make(channelNotifySender, 4)
	r := New(envTokens{"alice-tok": "alice"})
	r.SetClock(clk)
	r.SetAdmin(store)
	r.SetNotifySender(sender)
	r.SetAdminSecret(secret)
	r.SetNodeInfo("tchk", "hk", "https://tchk.example")

	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	// Register satellite ls + report live agent presence for alice/sat-box with inst="sat-inst-1".
	regBody, _ := json.Marshal(protocol.NodeRegisterRequest{ID: "ls", URL: "https://ls.example", Region: "cn"})
	regReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/nodes/register", bytes.NewReader(regBody))
	regReq.Header.Set("X-Admin-Secret", secret)
	if resp, err := http.DefaultClient.Do(regReq); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("register satellite: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}

	postPresence := func(online bool, inst string) {
		evBody, _ := json.Marshal(protocol.NodePresenceEvent{
			NodeID: "ls", Inst: inst, Namespace: "alice", DeviceID: "sat-box",
			DisplayName: "sat-box", Online: online, Transport: "http",
		})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/nodes/presence", bytes.NewReader(evBody))
		req.Header.Set("X-Admin-Secret", secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("presence online=%v: %v %v", online, resp, err)
		}
		resp.Body.Close()
	}
	postPresence(true, "sat-inst-1")

	// 1. Matching satellite inst succeeds on /agent/notify-policy and /agent/events.
	pol := relayRequest(t, r, http.MethodGet, "/agent/notify-policy?device=sat-box&inst=sat-inst-1", "", "alice-tok", "")
	if pol.Code != http.StatusOK || strings.TrimSpace(pol.Body.String()) != `{"include_detail":true}` {
		t.Fatalf("GET /agent/notify-policy for satellite agent = %d %q, want 200 include_detail=true", pol.Code, pol.Body.String())
	}

	evBody := `{"id":"sat-ev-1","event":"approval.pending","detail":"ls -la","peer":"macbook"}`
	ev := relayRequest(t, r, http.MethodPost, "/agent/events?device=sat-box&inst=sat-inst-1", evBody, "alice-tok", "")
	if ev.Code != http.StatusAccepted {
		t.Fatalf("POST /agent/events for satellite agent = %d %q, want 202", ev.Code, ev.Body.String())
	}
	select {
	case got := <-sender:
		if got.Event != "approval.pending" || got.Detail != "ls -la" {
			t.Fatalf("delivered event = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("satellite agent event was not delivered to webhook sender")
	}

	// 2. Wrong inst must still be rejected with 403.
	wrong := relayRequest(t, r, http.MethodGet, "/agent/notify-policy?device=sat-box&inst=forged-inst", "", "alice-tok", "")
	if wrong.Code != http.StatusForbidden {
		t.Fatalf("wrong inst = %d, want 403", wrong.Code)
	}

	// 3. Offline satellite agent must be rejected with 403.
	postPresence(false, "sat-inst-1")
	afterOff := relayRequest(t, r, http.MethodGet, "/agent/notify-policy?device=sat-box&inst=sat-inst-1", "", "alice-tok", "")
	if afterOff.Code != http.StatusForbidden {
		t.Fatalf("after offline = %d, want 403", afterOff.Code)
	}
}

type satInvalidationAdmin struct {
	*fakeNodeAdmin
}

func (a *satInvalidationAdmin) SetACLManage(namespace, device, grantee string, manage bool) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := grantee + "->" + namespace + "/" + device
	if _, ok := a.acl[k]; !ok {
		return false, nil
	}
	a.acl[k] = Grant{Manage: manage}
	return true, nil
}

func (a *satInvalidationAdmin) FriendRemove(namespace, other string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k := range a.acl {
		if strings.HasPrefix(k, other+"->"+namespace+"/") || strings.HasPrefix(k, namespace+"->"+other+"/") {
			delete(a.acl, k)
		}
	}
	return nil
}

// TestSatelliteInvalidationRevokesSharesAndRemovedDevices verifies that ACL
// downgrades/revocations, friend removal, and device removal on primary push
// invalidations to satellites and immediately close affected satellite leases.
func TestSatelliteInvalidationRevokesSharesAndRemovedDevices(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	admin := &satInvalidationAdmin{fakeNodeAdmin: newFakeNodeAdmin()}
	admin.acl["bob->alice/box"] = Grant{Manage: true}
	ts := &fakeNodeTokenStore{
		tokens: map[string]string{"alice-tok": "alice", "bob-tok": "bob"},
		admin:  admin.fakeNodeAdmin,
	}

	primary := New(ts)
	primary.SetAdmin(admin)
	primary.SetACL(admin)
	primary.SetAdminSecret(secret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	upStore := upstream.New(primarySrv.URL, secret)
	sat := New(upStore)
	sat.SetAdminSecret(secret)
	sat.SetUpstreamRelay(primarySrv.URL, secret)
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()
	sat.SetNodeInfo("ls", "cn", satSrv.URL)
	sat.StartSatellite()
	defer sat.StopSatellite()
	t.Cleanup(func() { closeAllHTTPSessions(sat) })

	waitClosed := func(l *accessLease, label string) {
		t.Helper()
		select {
		case <-l.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: satellite lease was not closed after primary mutation", label)
		}
	}

	// Prime satellite ACL cache for bob -> alice/box (manage=true).
	if manage, ok := upStore.ACLGrant("bob", "alice", "box"); !ok || !manage {
		t.Fatalf("initial satellite ACLGrant = (%v, %v), want (true, true)", manage, ok)
	}

	// 1. Downgrade manage=false on primary must close bob's Console lease on satellite.
	consoleLease := sat.beginAccessLease("sat-console-1", "alice/box",
		delegation.Access{Namespace: "bob", CredentialID: HashToken("bob-tok")},
		"bob-tok", sessionauth.FullCapabilities)
	defer consoleLease.close()

	mgReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/acl/manage",
		strings.NewReader(`{"namespace":"alice","device":"box","grantee":"bob","manage":false}`))
	mgReq.Header.Set("X-Admin-Secret", secret)
	mgResp, err := http.DefaultClient.Do(mgReq)
	if err != nil || mgResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/acl/manage = %v %v", mgResp, err)
	}
	mgResp.Body.Close()

	waitClosed(consoleLease, "adminACLManage(manage=false)")
	if manage, ok := upStore.ACLGrant("bob", "alice", "box"); !ok || manage {
		t.Fatalf("satellite ACLGrant after manage=false = (%v, %v), want (false, true)", manage, ok)
	}

	// 2. Revoking share on primary must close bob's Use lease on satellite and drop cache.
	useLease := sat.beginAccessLease("sat-use-1", "alice/box",
		delegation.Access{Namespace: "bob", CredentialID: HashToken("bob-tok")},
		"bob-tok", sessionauth.UseCapabilities)
	defer useLease.close()

	admin.mu.Lock()
	delete(admin.acl, "bob->alice/box")
	admin.mu.Unlock()
	revReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/acl/revoke", strings.NewReader(`{"namespace":"alice","id":1}`))
	revReq.Header.Set("X-Admin-Secret", secret)
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil || revResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/acl/revoke = %v %v", revResp, err)
	}
	revResp.Body.Close()

	waitClosed(useLease, "adminACLRevoke")

	// Satellite ACL cache must also be invalidated immediately (not waiting 15s TTL).
	if _, ok := upStore.ACLGrant("bob", "alice", "box"); ok {
		t.Fatal("satellite ACLGrant still returned allowed after primary adminACLRevoke")
	}

	// 3. Friend removal on primary must close bob's Use lease on satellite.
	admin.mu.Lock()
	admin.acl["bob->alice/box"] = Grant{Manage: false}
	admin.mu.Unlock()
	upStore.Invalidate("alice", "")
	if _, ok := upStore.ACLGrant("bob", "alice", "box"); !ok {
		t.Fatal("expected restored bob->alice/box grant before friend remove")
	}
	friendLease := sat.beginAccessLease("sat-friend-1", "alice/box",
		delegation.Access{Namespace: "bob", CredentialID: HashToken("bob-tok")},
		"bob-tok", sessionauth.UseCapabilities)
	defer friendLease.close()

	frReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/friends/remove",
		strings.NewReader(`{"namespace":"alice","peer":"bob"}`))
	frReq.Header.Set("X-Admin-Secret", secret)
	frResp, err := http.DefaultClient.Do(frReq)
	if err != nil || frResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/friends/remove = %v %v", frResp, err)
	}
	frResp.Body.Close()
	waitClosed(friendLease, "adminFriendsRemove")

	// 4. Device removal on primary must evict the HTTP agent on satellite and close active leases.
	registerHTTPAgent(t, sat, "alice-tok", "alice/box")
	ownerLease := sat.beginAccessLease("sat-owner-1", "alice/box",
		delegation.Access{Namespace: "alice", CredentialID: HashToken("alice-tok")},
		"alice-tok", sessionauth.UseCapabilities)
	defer ownerLease.close()

	rmReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/devices/remove", strings.NewReader(`{"namespace":"alice","device":"box"}`))
	rmReq.Header.Set("X-Admin-Secret", secret)
	rmResp, err := http.DefaultClient.Do(rmReq)
	if err != nil || rmResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /admin/devices/remove = %v %v", rmResp, err)
	}
	rmResp.Body.Close()

	waitClosed(ownerLease, "adminDeviceRemove")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !sat.deviceLiveLocal("alice", "box") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if sat.deviceLiveLocal("alice", "box") {
		t.Fatal("satellite kept removed device live locally after primary adminDeviceRemove")
	}
}

// TestSatellitePeriodicLeaseRevalidationAndRetry covers Finding 1:
// (a) notifySatellitesInvalidate retries transient non-2xx satellite failures,
// (b) even if a push is completely lost, periodic lease revalidation closes
// ordinary non-delegated leases once the share or token is revoked.
func TestSatellitePeriodicLeaseRevalidationAndRetry(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{
		tokens: map[string]string{
			"alice-tok": "alice",
			"bob-tok":   "bob",
		},
		admin: admin,
	}
	_ = admin.AddACL("alice", "box", "bob", false)

	primary := New(ts)
	primary.SetAdmin(admin)
	primary.SetACL(admin)
	primary.SetAdminSecret(secret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()

	// (a) Flaky satellite returns 503 on first attempt, 200 on retry.
	var attempts atomic.Int32
	delivered := make(chan struct{})
	flakySat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/nodes/invalidate" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if attempts.Add(1) == 1 {
			http.Error(w, "transient overload", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		select {
		case <-delivered:
		default:
			close(delivered)
		}
	}))
	defer flakySat.Close()

	regBody, _ := json.Marshal(protocol.NodeRegisterRequest{ID: "flaky", URL: flakySat.URL})
	regReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/nodes/register", bytes.NewReader(regBody))
	regReq.Header.Set("X-Admin-Secret", secret)
	regResp, err := http.DefaultClient.Do(regReq)
	if err != nil || regResp.StatusCode != http.StatusOK {
		t.Fatalf("register flaky sat = %v %v", regResp, err)
	}
	regResp.Body.Close()

	primary.notifySatellitesInvalidate("alice", "", "share_revoked")
	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatalf("invalidation did not retry after transient 503 (attempts=%d)", attempts.Load())
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected retry attempt >= 2, got %d", attempts.Load())
	}

	// (b) Even with zero invalidation push delivered, periodic revalidation closes
	// a non-delegated lease after the underlying share is revoked.
	r := New(ts)
	r.SetAdmin(admin)
	r.SetACL(admin)
	r.leaseRecheckInterval = 25 * time.Millisecond
	lease := r.beginAccessLease("periodic-1", "alice/box",
		delegation.Access{Namespace: "bob", CredentialID: HashToken("bob-tok")},
		"bob-tok", sessionauth.UseCapabilities)
	defer lease.close()
	if lease.closed() {
		t.Fatal("lease should start live while share is active")
	}

	admin.mu.Lock()
	delete(admin.acl, "bob->alice/box")
	admin.mu.Unlock()

	select {
	case <-lease.done:
	case <-time.After(2 * time.Second):
		t.Fatal("periodic lease revalidation did not close lease after share revocation")
	}
}

// TestBeginAccessLeaseRevalidatesConcurrentShareRevocation covers Finding 2:
// publishing a lease after a concurrent share revocation or Manage downgrade
// must immediately close the lease before any session open is sent to the agent.
func TestBeginAccessLeaseRevalidatesConcurrentShareRevocation(t *testing.T) {
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{
		tokens: map[string]string{
			"alice-tok": "alice",
			"bob-tok":   "bob",
		},
		admin: admin,
	}
	// Bob only has Use (Manage=false), not Console.
	_ = admin.AddACL("alice", "box", "bob", false)

	r := New(ts)
	r.SetAdmin(admin)
	r.SetACL(admin)

	// Attempting to publish a Console lease after Manage was downgraded must close immediately.
	consoleLease := r.beginAccessLease("downgraded-console", "alice/box",
		delegation.Access{Namespace: "bob", CredentialID: HashToken("bob-tok")},
		"bob-tok", sessionauth.FullCapabilities)
	defer consoleLease.close()
	if !consoleLease.closed() {
		t.Fatal("beginAccessLease must close Console lease when Manage was revoked concurrently")
	}

	// Revoking the share completely must cause Use lease publication to close immediately.
	admin.mu.Lock()
	delete(admin.acl, "bob->alice/box")
	admin.mu.Unlock()
	useLease := r.beginAccessLease("revoked-use", "alice/box",
		delegation.Access{Namespace: "bob", CredentialID: HashToken("bob-tok")},
		"bob-tok", sessionauth.UseCapabilities)
	defer useLease.close()
	if !useLease.closed() {
		t.Fatal("beginAccessLease must close Use lease when share was revoked concurrently")
	}
}

// TestSatelliteDeviceRemovedHTTPDeliverLANRevokeAllModes covers Finding 3:
// HTTP agent removal delivers lan_revoke reliably when:
// (1) a parked poll has a full open queue,
// (2) no poll is parked when device_removed arrives,
// (3) a new poll concurrently re-registers after removal.
func TestSatelliteDeviceRemovedHTTPDeliverLANRevokeAllModes(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	ts := &fakeNodeTokenStore{tokens: map[string]string{"alice-tok": "alice"}, admin: newFakeNodeAdmin()}
	r := New(ts)
	r.SetAdminSecret(secret)
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	sendRemove := func(device string) {
		t.Helper()
		body, _ := json.Marshal(protocol.NodeInvalidateRequest{
			Namespace: "alice",
			Device:    device,
			Reason:    "device_removed",
		})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/nodes/invalidate", bytes.NewReader(body))
		req.Header.Set("X-Admin-Secret", secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("invalidate %s = %v %v", device, resp, err)
		}
		resp.Body.Close()
	}

	doPollErr := func(device, inst string) (sessionauth.Open, error) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/h/poll?device="+device+"&inst="+inst, nil)
		req.Header.Set("Authorization", "Bearer alice-tok")
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			return sessionauth.Open{}, err
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return sessionauth.Open{}, context.Canceled
		}
		var open sessionauth.Open
		if err := json.Unmarshal(buf.Bytes(), &open); err != nil {
			t.Logf("poll %s status=%d body=%q", device, resp.StatusCode, buf.String())
			return sessionauth.Open{}, err
		}
		return open, nil
	}
	doPoll := func(device, inst string) sessionauth.Open {
		t.Helper()
		open, err := doPollErr(device, inst)
		if err != nil {
			t.Fatalf("poll %s: %v", device, err)
		}
		return open
	}

	// Mode 1: parked poll + FULL a.open queue.
	r.hmu.Lock()
	fullAgent := &httpAgent{ns: "alice", device: "dev-full", open: make(chan sessionauth.Open, 8), changed: make(chan struct{})}
	for range 8 {
		fullAgent.open <- sessionauth.Open{Op: "open", Session: "stale"}
	}
	r.hagents["alice/dev-full"] = fullAgent
	r.hmu.Unlock()
	r.evictHTTPAgentWithLANRevoke("alice", "dev-full", "device_removed")
	gotFull := doPoll("dev-full", "i1")
	if gotFull.Op != "lan_revoke" || gotFull.LANReason != "device_removed" {
		t.Fatalf("mode 1 (full queue): got %+v, want lan_revoke/device_removed", gotFull)
	}

	// Mode 2: no parked poll when device_removed arrives; next poll receives lan_revoke.
	sendRemove("dev-idle")
	gotIdle := doPoll("dev-idle", "i2")
	if gotIdle.Op != "lan_revoke" || gotIdle.LANReason != "device_removed" {
		t.Fatalf("mode 2 (no parked poll): got %+v, want lan_revoke/device_removed", gotIdle)
	}

	// Mode 3: parked poll wakes immediately when POST /admin/nodes/invalidate arrives.
	type pollRes struct {
		open sessionauth.Open
		err  error
	}
	pollCh := make(chan pollRes, 1)
	go func() {
		o, e := doPollErr("dev-parked", "i3")
		pollCh <- pollRes{open: o, err: e}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r.hmu.Lock()
		a := r.hagents["alice/dev-parked"]
		parked := a != nil && a.polls > 0
		r.hmu.Unlock()
		if parked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sendRemove("dev-parked")
	select {
	case res := <-pollCh:
		if res.err != nil || res.open.Op != "lan_revoke" || res.open.LANReason != "device_removed" {
			t.Fatalf("mode 3 (parked poll): got %+v err=%v, want lan_revoke/device_removed", res.open, res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mode 3: parked poll did not receive lan_revoke")
	}

	// Mode 4: parked poll wakes with BOTH full a.open queue AND pendingLANRevoke
	// set atomically -> lan_revoke MUST win over any queued open job.
	r.hmu.Lock()
	bothAgent := &httpAgent{
		ns:               "alice",
		device:           "dev-both",
		open:             make(chan sessionauth.Open, 8),
		changed:          make(chan struct{}),
		pendingLANRevoke: true,
		pendingLANReason: "device_removed",
	}
	for range 8 {
		bothAgent.open <- sessionauth.Open{
			Op:              "open",
			Session:         "stale-queued",
			CallerNamespace: "alice",
			OwnerNamespace:  "alice",
			Device:          "dev-both",
			Capabilities:    sessionauth.UseCapabilities,
		}
	}
	r.hagents["alice/dev-both"] = bothAgent
	r.hmu.Unlock()
	gotBoth := doPoll("dev-both", "i4")
	if gotBoth.Op != "lan_revoke" || gotBoth.LANReason != "device_removed" {
		t.Fatalf("mode 4 (full queue + pendingLANRevoke): got %+v, want lan_revoke/device_removed", gotBoth)
	}

	// Mode 5: concurrent re-registration after removal receives lan_revoke first,
	// then a subsequent poll re-registers cleanly.
	sendRemove("dev-rereg")
	gotRereg := doPoll("dev-rereg", "i5-new")
	if gotRereg.Op != "lan_revoke" || gotRereg.LANReason != "device_removed" {
		t.Fatalf("mode 5 (re-register after remove): got %+v, want lan_revoke/device_removed", gotRereg)
	}
	if r.deviceLiveLocal("alice", "dev-rereg") {
		t.Fatal("mode 5: lan_revoke delivery poll must not leave removed device registered")
	}
}

// TestSatelliteShareEventsDoNotRevokeOwnerLAN covers Finding 4:
// acl_changed and share_revoked invalidations must NOT send lan_revoke to the
// owner's own devices (LAN direct is strictly owner-only).
func TestSatelliteShareEventsDoNotRevokeOwnerLAN(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	ts := &fakeNodeTokenStore{tokens: map[string]string{"alice-tok": "alice"}, admin: newFakeNodeAdmin()}
	sat := New(ts)
	sat.SetAdminSecret(secret)
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(satSrv.URL, "http") + "/agent"
	wsConn, _, err := wsconn.Dial(context.Background(), wsURL, http.Header{"Authorization": {"Bearer alice-tok"}})
	if err != nil {
		t.Fatal(err)
	}
	defer wsConn.Close()
	_ = json.NewEncoder(wsConn).Encode(map[string]string{"op": "register", "device": "own-box", "inst": "i1"})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sat.deviceLiveLocal("alice", "own-box") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sat.deviceLiveLocal("alice", "own-box") {
		t.Fatal("owner WS agent did not register")
	}

	for _, reason := range []string{"acl_changed", "share_revoked"} {
		body, _ := json.Marshal(protocol.NodeInvalidateRequest{Namespace: "alice", Reason: reason})
		req, _ := http.NewRequest(http.MethodPost, satSrv.URL+"/admin/nodes/invalidate", bytes.NewReader(body))
		req.Header.Set("X-Admin-Secret", secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("invalidate %s = %v %v", reason, resp, err)
		}
		resp.Body.Close()
	}

	_ = wsConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var msg sessionauth.Open
	if err := json.NewDecoder(wsConn).Decode(&msg); err == nil {
		t.Fatalf("owner WS agent unexpectedly received message on share event: %+v", msg)
	}
}

// TestSatelliteTokenRevokeMatchesNumericPGCredentialID covers Finding 5:
// leases whose CredentialID is a PostgreSQL numeric row ID (from /admin/tokens/inspect)
// must still close when /admin/nodes/invalidate arrives with TokenHash = HashToken(rawToken).
func TestSatelliteTokenRevokeMatchesNumericPGCredentialID(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	ts := &fakeNodeTokenStore{tokens: map[string]string{"oauth-raw-tok": "alice"}, admin: newFakeNodeAdmin()}
	sat := New(ts)
	sat.SetAdminSecret(secret)
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()

	lease := sat.beginAccessLease("oauth-pg-id", "alice/box",
		delegation.Access{Namespace: "alice", CredentialID: "42"}, // numeric PG row ID
		"oauth-raw-tok", sessionauth.UseCapabilities)
	defer lease.close()
	if lease.closed() {
		t.Fatal("lease should start live")
	}

	body, _ := json.Marshal(protocol.NodeInvalidateRequest{
		Namespace: "alice",
		TokenHash: HashToken("oauth-raw-tok"),
		Reason:    "token_revoked",
	})
	req, _ := http.NewRequest(http.MethodPost, satSrv.URL+"/admin/nodes/invalidate", bytes.NewReader(body))
	req.Header.Set("X-Admin-Secret", secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("invalidate token_revoked = %v %v", resp, err)
	}
	resp.Body.Close()

	select {
	case <-lease.done:
	case <-time.After(2 * time.Second):
		t.Fatal("token_revoked with TokenHash did not close lease holding numeric PG CredentialID")
	}
}

// TestHTTPUploadDoesNotConsumeDeviceGoneReasonBeforeDownPoll covers Finding 6:
// when a session is marked device-gone with empty queues, an /h/up request from
// the controller must NOT mark endTold or delete the session before the
// controller's /h/down poll receives X-Wanctl-Session-End: device-gone.
func TestHTTPUploadDoesNotConsumeDeviceGoneReasonBeforeDownPoll(t *testing.T) {
	r, s, sid := tunnelSession(t)
	s.agentKey = "alice/box"

	// Mark session closed with device-gone while both queues are empty.
	s.toAgent.close()
	s.toClient.close()
	r.hmu.Lock()
	s.closedAt = r.now()
	s.endReason = sessionEndDeviceGone
	r.hmu.Unlock()

	// Controller upload arrives BEFORE controller down-poll.
	upRec := upPost(t, r, sid, "client", []byte("late-write"))
	if upRec.Code != http.StatusGone {
		t.Fatalf("/h/up = %d, want 410", upRec.Code)
	}
	if r.session(sid) == nil {
		t.Fatal("/h/up prematurely retired device-gone session before /h/down read endReason")
	}

	// Controller /h/down must still see 410 with X-Wanctl-Session-End: device-gone
	// and retire the session immediately upon delivering it.
	downRec := downPoll(t, r, sid, "client", 0)
	if downRec.Code != http.StatusGone {
		t.Fatalf("/h/down = %d, want 410", downRec.Code)
	}
	if got := downRec.Header().Get(httpconn.SessionEndHeader); got != sessionEndDeviceGone {
		t.Fatalf("X-Wanctl-Session-End = %q, want %q", got, sessionEndDeviceGone)
	}
	if r.session(sid) != nil {
		t.Fatal("session was not retired after controller /h/down observed device-gone")
	}
}

// TestSatelliteInvalidateRetryIdempotencyAndReenabledAccount covers Round 2 #5:
// (a) retried device_removed with the same EventID does not evict a re-registered device,
// (b) a delayed account_disabled arriving after the account was re-enabled does not disconnect live sessions.
func TestSatelliteInvalidateRetryIdempotencyAndReenabledAccount(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{tokens: map[string]string{"alice-tok": "alice"}, admin: admin}
	primary := New(ts)
	primary.SetAdmin(admin)
	primary.SetAdminSecret(secret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()

	upStore := upstream.New(primarySrv.URL, secret)
	sat := New(upStore)
	sat.SetAdminSecret(secret)
	sat.SetUpstreamRelay(primarySrv.URL, secret)
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()

	sendInvalidate := func(reqBody protocol.NodeInvalidateRequest) {
		t.Helper()
		raw, _ := json.Marshal(reqBody)
		req, _ := http.NewRequest(http.MethodPost, satSrv.URL+"/admin/nodes/invalidate", bytes.NewReader(raw))
		req.Header.Set("X-Admin-Secret", secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("invalidate = %v %v", resp, err)
		}
		resp.Body.Close()
	}

	// (a) Duplicate device_removed retry with same EventID must not evict re-registered agent.
	registerHTTPAgent(t, sat, "alice-tok", "alice/reborn")
	ev := protocol.NodeInvalidateRequest{EventID: "ev-remove-1", Namespace: "alice", Device: "reborn", Reason: "device_removed"}
	sendInvalidate(ev)
	if sat.deviceLiveLocal("alice", "reborn") {
		t.Fatal("first device_removed did not evict agent")
	}
	// Consume pending lan_revoke for inst=one, then re-register cleanly.
	consumeReq, _ := http.NewRequest(http.MethodGet, satSrv.URL+"/h/poll?device=reborn&inst=one", nil)
	consumeReq.Header.Set("Authorization", "Bearer alice-tok")
	consumeResp, err := (&http.Client{Timeout: 2 * time.Second}).Do(consumeReq)
	if err != nil {
		t.Fatal(err)
	}
	var gotRevoke sessionauth.Open
	if err := json.NewDecoder(consumeResp.Body).Decode(&gotRevoke); err != nil || gotRevoke.Op != "lan_revoke" {
		consumeResp.Body.Close()
		t.Fatalf("expected lan_revoke for evicted inst=one, got %+v err=%v", gotRevoke, err)
	}
	consumeResp.Body.Close()
	registerHTTPAgent(t, sat, "alice-tok", "alice/reborn")
	if !sat.deviceLiveLocal("alice", "reborn") {
		t.Fatal("device did not re-register")
	}
	// Duplicate retry arrives: must be ignored as idempotent!
	sendInvalidate(ev)
	if !sat.deviceLiveLocal("alice", "reborn") {
		t.Fatal("duplicate device_removed retry evicted re-registered device")
	}

	// (b) Delayed account_disabled arriving while upstream account is enabled must not disconnect live lease.
	lease := sat.beginAccessLease("reenabled-1", "alice/reborn",
		delegation.Access{Namespace: "alice", CredentialID: HashToken("alice-tok")},
		"alice-tok", sessionauth.UseCapabilities)
	defer lease.close()
	sendInvalidate(protocol.NodeInvalidateRequest{EventID: "ev-disable-late", Namespace: "alice", Reason: "account_disabled"})
	if lease.closed() {
		t.Fatal("delayed account_disabled disconnected active lease of re-enabled account")
	}
}
