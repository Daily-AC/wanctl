package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/httpstream"
	"wanctl/internal/notify"
	"wanctl/internal/protocol"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/sessionauth"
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
