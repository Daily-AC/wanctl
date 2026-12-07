package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"wanctl/internal/httpstream"
	"wanctl/internal/protocol"
	"wanctl/internal/relay/upstream"
)

type fakeNodeAdmin struct {
	mu       sync.Mutex
	devices  map[string][]map[string]any
	aliases  map[string]map[string]string
	disabled map[string]*time.Time
	acl      map[string]Grant
	revoked  int
	promoted map[string]bool
}

func newFakeNodeAdmin() *fakeNodeAdmin {
	return &fakeNodeAdmin{
		devices:  map[string][]map[string]any{},
		aliases:  map[string]map[string]string{},
		disabled: map[string]*time.Time{},
		acl:      map[string]Grant{},
		promoted: map[string]bool{},
	}
}

func (f *fakeNodeAdmin) ResolveUser(identity string) (string, error) { return identity, nil }
func (f *fakeNodeAdmin) ResolveIdentity(provider, subject, login, name, reservedNS string) (string, string, error) {
	return login, "user", nil
}
func (f *fakeNodeAdmin) CreateInvite(githubLogin string) (Invite, error) { return Invite{}, nil }
func (f *fakeNodeAdmin) ListInvites() ([]Invite, error)                  { return nil, nil }
func (f *fakeNodeAdmin) RevokeInvite(id int) (bool, error)               { return false, nil }
func (f *fakeNodeAdmin) UpsertDevice(namespace, name, fingerprint string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.devices[namespace] {
		if d["name"] == name && d["owner"] == namespace {
			d["fingerprint"] = fingerprint
			return
		}
	}
	f.devices[namespace] = append(f.devices[namespace], map[string]any{
		"name":        name,
		"owner":       namespace,
		"fingerprint": fingerprint,
	})
}
func (f *fakeNodeAdmin) UpsertDeviceCreated(namespace, name, fingerprint string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.devices[namespace] {
		if d["name"] == name && d["owner"] == namespace {
			d["fingerprint"] = fingerprint
			return false
		}
	}
	f.devices[namespace] = append(f.devices[namespace], map[string]any{
		"name":        name,
		"owner":       namespace,
		"fingerprint": fingerprint,
	})
	return true
}
func (f *fakeNodeAdmin) RegisterDevice(ns, id, name, fp string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.devices[ns] {
		if d["name"] == id && d["owner"] == ns {
			d["display_name"] = name
			d["fingerprint"] = fp
			return false, nil
		}
	}
	f.devices[ns] = append(f.devices[ns], map[string]any{
		"name":         id,
		"owner":        ns,
		"display_name": name,
		"fingerprint":  fp,
		"legacy_name":  "legacy-" + name,
	})
	return true, nil
}
func (f *fakeNodeAdmin) IssueToken(namespace, label string, days int) (string, error) {
	return "", nil
}
func (f *fakeNodeAdmin) ListTokens(namespace string) ([]map[string]any, error) { return nil, nil }
func (f *fakeNodeAdmin) RevokeToken(namespace string, id int) error {
	f.mu.Lock()
	f.revoked++
	f.mu.Unlock()
	return nil
}
func (f *fakeNodeAdmin) ListDevices(namespace string) ([]map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, d := range f.devices[namespace] {
		cp := map[string]any{}
		for k, v := range d {
			cp[k] = v
		}
		out = append(out, cp)
	}
	return out, nil
}
func (f *fakeNodeAdmin) ListUsers() ([]string, error)           { return nil, nil }
func (f *fakeNodeAdmin) ListAdminNamespaces() ([]string, error) { return nil, nil }
func (f *fakeNodeAdmin) LookupUser(namespace string) (bool, error) {
	return true, nil
}
func (f *fakeNodeAdmin) CreateAccessRequest(provider, subject, login, note string) (AccessRequest, error) {
	return AccessRequest{}, nil
}
func (f *fakeNodeAdmin) LatestAccessRequest(provider, subject string) (AccessRequest, bool, error) {
	return AccessRequest{}, false, nil
}
func (f *fakeNodeAdmin) ListAccessRequests() ([]AccessRequest, error) { return nil, nil }
func (f *fakeNodeAdmin) DecideAccessRequest(id int, status, decidedBy string) (AccessRequest, bool, error) {
	return AccessRequest{}, false, nil
}
func (f *fakeNodeAdmin) ContactEmail(provider, subject string) (ContactEmail, error) {
	return ContactEmail{}, nil
}
func (f *fakeNodeAdmin) IssueEmailConfirmation(provider, subject, login, address, next string) (EmailConfirmation, string, error) {
	return EmailConfirmation{}, "", nil
}
func (f *fakeNodeAdmin) MarkEmailConfirmationSent(id int) error                  { return nil }
func (f *fakeNodeAdmin) FailEmailConfirmation(id int) error                      { return nil }
func (f *fakeNodeAdmin) CancelEmailConfirmations(provider, subject string) error { return nil }
func (f *fakeNodeAdmin) PeekEmailConfirmation(token string) (EmailConfirmation, error) {
	return EmailConfirmation{}, nil
}
func (f *fakeNodeAdmin) ConfirmEmail(token string) (EmailConfirmation, error) {
	return EmailConfirmation{}, nil
}
func (f *fakeNodeAdmin) FriendRequest(requester, addressee, reservedNS string) (string, error) {
	return "", nil
}
func (f *fakeNodeAdmin) FriendAccept(namespace, requester string) error  { return nil }
func (f *fakeNodeAdmin) FriendDecline(namespace, requester string) error { return nil }
func (f *fakeNodeAdmin) FriendRemove(namespace, other string) error      { return nil }
func (f *fakeNodeAdmin) ListFriends(namespace string) ([]Friend, error)  { return nil, nil }
func (f *fakeNodeAdmin) IsFriend(a, b string) (bool, error)              { return false, nil }
func (f *fakeNodeAdmin) RemoveDevice(namespace, device string) error     { return nil }
func (f *fakeNodeAdmin) ListACL(namespace string) ([]map[string]any, error) {
	return nil, nil
}
func (f *fakeNodeAdmin) ListReceivedACL(namespace string) ([]ReceivedShare, error) {
	return nil, nil
}
func (f *fakeNodeAdmin) AddACL(namespace, device, grantee string, manage bool) error {
	f.mu.Lock()
	f.acl[grantee+"->"+namespace+"/"+device] = Grant{Manage: manage}
	f.mu.Unlock()
	return nil
}
func (f *fakeNodeAdmin) SetACLManage(namespace, device, grantee string, manage bool) (bool, error) {
	return false, nil
}
func (f *fakeNodeAdmin) GrantACL(namespace, device, grantee string, manage bool) (int, error) {
	return 0, nil
}
func (f *fakeNodeAdmin) RevokeACL(namespace string, id int) error { return nil }
func (f *fakeNodeAdmin) RevokeACLMatch(namespace string, id int, device, grantee string) (bool, error) {
	return false, nil
}
func (f *fakeNodeAdmin) ListAudit(namespace string) ([]map[string]any, error) { return nil, nil }
func (f *fakeNodeAdmin) RoleForNamespace(namespace string) (string, error)    { return "user", nil }
func (f *fakeNodeAdmin) ACLGrant(callerNS, targetNS, device string) (Grant, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.acl[callerNS+"->"+targetNS+"/"+device]
	return g, ok
}
func (f *fakeNodeAdmin) SetDeviceAlias(namespace, device, alias string) (DeviceAlias, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.aliases[namespace] == nil {
		f.aliases[namespace] = map[string]string{}
	}
	f.aliases[namespace][device] = alias
	return DeviceAlias{Name: device, Alias: alias}, nil
}
func (f *fakeNodeAdmin) ResolveDeviceTarget(namespace, target string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, al := range f.aliases[namespace] {
		if id == target || strings.EqualFold(al, target) {
			return id, true
		}
	}
	for _, d := range f.devices[namespace] {
		if d["name"] == target {
			return target, true
		}
	}
	return "", false
}
func (f *fakeNodeAdmin) ListDeviceAliases(namespace string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.aliases[namespace] {
		out[k] = v
	}
	return out, nil
}
func (f *fakeNodeAdmin) AccountDisabled(namespace string) (*time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.disabled[namespace]
	return at, ok, nil
}
func (f *fakeNodeAdmin) SetAccountDisabled(namespace string, disabled bool) (*time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if disabled {
		now := time.Now().UTC()
		f.disabled[namespace] = &now
		return &now, true, nil
	}
	f.disabled[namespace] = nil
	return nil, true, nil
}

type fakeNodeTokenStore struct {
	tokens map[string]string
	admin  *fakeNodeAdmin
}

func (s *fakeNodeTokenStore) Resolve(tok string) (string, bool) {
	ns, ok := s.tokens[tok]
	if !ok {
		return "", false
	}
	if at, _, err := s.admin.AccountDisabled(ns); err == nil && at != nil {
		return "", false
	}
	return ns, true
}

func (s *fakeNodeTokenStore) TokenAccountDisabled(tok string) bool {
	ns, ok := s.tokens[tok]
	if !ok {
		return false
	}
	at, _, err := s.admin.AccountDisabled(ns)
	return err == nil && at != nil
}

func TestNodeDirectoryPresenceFencingAndMerge(t *testing.T) {
	clk := httpstream.NewSimClock(time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC))
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{tokens: map[string]string{"tok-alice": "alice", "tok-bob": "bob"}, admin: admin}
	r := New(ts)
	r.SetClock(clk)
	r.SetAdmin(admin)
	r.SetACL(admin)
	r.SetAdminSecret("secret-secret-secret-secret-32bytes")
	r.SetNodeInfo("tchk", "hk", "https://tchk.example")

	srv := httptest.NewServer(r.Handler())
	defer srv.Close()

	// Unauthenticated /nodes rejected.
	resp, err := http.Get(srv.URL + "/nodes")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /nodes unauth = %d, want 401", resp.StatusCode)
	}

	// Register satellite ls.
	regBody, _ := json.Marshal(protocol.NodeRegisterRequest{ID: "ls", URL: "https://ls.example", Region: "cn", Load: 4})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/nodes/register", bytes.NewReader(regBody))
	req.Header.Set("X-Admin-Secret", "secret-secret-secret-secret-32bytes")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("register satellite = %v %v", resp, err)
	}
	resp.Body.Close()

	// Verify /nodes lists both tchk and ls as healthy.
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/nodes", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /nodes = %v %v", resp, err)
	}
	var dir protocol.NodeDirectory
	_ = json.NewDecoder(resp.Body).Decode(&dir)
	resp.Body.Close()
	if dir.DefaultNode != "tchk" || len(dir.Nodes) != 2 {
		t.Fatalf("unexpected directory: %+v", dir)
	}

	// Register device on primary DB and report presence on ls (inst-1).
	devID := "11111111-1111-4111-8111-111111111111"
	fp := "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	_, _ = admin.RegisterDevice("alice", devID, "lab-box", fp)

	postPresence := func(ev protocol.NodePresenceEvent) {
		b, _ := json.Marshal(ev)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/admin/nodes/presence", bytes.NewReader(b))
		req.Header.Set("X-Admin-Secret", "secret-secret-secret-secret-32bytes")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("presence = %v %v", resp, err)
		}
		resp.Body.Close()
	}

	postPresence(protocol.NodePresenceEvent{
		NodeID: "ls", Inst: "inst-1", Namespace: "alice", DeviceID: devID, DisplayName: "lab-box", Online: true,
	})

	// Primary liveness, /peers, /admin/devices, and /resolve must merge satellite presence.
	if !r.deviceLive("alice", devID) {
		t.Fatal("deviceLive(alice, devID) = false, want true via satellite presence")
	}
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/admin/devices?namespace=alice", nil)
	req.Header.Set("X-Admin-Secret", "secret-secret-secret-secret-32bytes")
	resp, _ = http.DefaultClient.Do(req)
	var devsOut struct {
		Devices []map[string]any `json:"devices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&devsOut)
	resp.Body.Close()
	if len(devsOut.Devices) != 1 || devsOut.Devices[0]["online"] != true {
		t.Fatalf("adminDevices online merge failed: %+v", devsOut.Devices)
	}

	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/resolve?target=lab-box", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, _ = http.DefaultClient.Do(req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/resolve status = %d", resp.StatusCode)
	}
	var resOut protocol.NodeResolveResponse
	_ = json.NewDecoder(resp.Body).Decode(&resOut)
	resp.Body.Close()
	if resOut.Target != "alice/"+devID || resOut.NodeID != "ls" || resOut.NodeURL != "https://ls.example" || resOut.LegacyTarget != "alice/legacy-lab-box" {
		t.Fatalf("unexpected /resolve: %+v", resOut)
	}

	// Fencing: device moves to inst-2 (or another node), then stale inst-1 disconnects.
	postPresence(protocol.NodePresenceEvent{
		NodeID: "ls", Inst: "inst-2", Namespace: "alice", DeviceID: devID, DisplayName: "lab-box", Online: true,
	})
	postPresence(protocol.NodePresenceEvent{
		NodeID: "ls", Inst: "inst-1", Namespace: "alice", DeviceID: devID, Online: false,
	})
	if !r.deviceLive("alice", devID) {
		t.Fatal("stale inst-1 disconnect evicted active inst-2 presence")
	}

	// Fencing across nodes: another node reports online, old node reports offline.
	reg2, _ := json.Marshal(protocol.NodeRegisterRequest{ID: "sg", URL: "https://sg.example", Region: "sg"})
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/admin/nodes/register", bytes.NewReader(reg2))
	req.Header.Set("X-Admin-Secret", "secret-secret-secret-secret-32bytes")
	http.DefaultClient.Do(req)
	postPresence(protocol.NodePresenceEvent{
		NodeID: "sg", Inst: "inst-3", Namespace: "alice", DeviceID: devID, DisplayName: "lab-box", Online: true,
	})
	postPresence(protocol.NodePresenceEvent{
		NodeID: "ls", Inst: "inst-2", Namespace: "alice", DeviceID: devID, Online: false,
	})
	if !r.deviceLive("alice", devID) {
		t.Fatal("old node disconnect evicted newer node presence")
	}
	_, url, live := r.satelliteRoute("alice", devID)
	if !live || url != "https://sg.example" {
		t.Fatalf("expected sg route after move, got live=%v url=%q", live, url)
	}

	// Satellite TTL expiration marks satellite unhealthy and presence offline.
	clk.Advance(satellitePresenceTTL + time.Second)
	if r.deviceLive("alice", devID) {
		t.Fatal("expired satellite presence still reported live")
	}
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/h/nodes", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, _ = http.DefaultClient.Do(req)
	_ = json.NewDecoder(resp.Body).Decode(&dir)
	resp.Body.Close()
	for _, n := range dir.Nodes {
		if n.ID == "sg" && n.Healthy {
			t.Fatal("expired satellite sg still marked healthy")
		}
	}
}

func TestSatelliteProxyACLRevocationAndLegacyDeviceID(t *testing.T) {
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{tokens: map[string]string{"tok-alice": "alice", "tok-bob": "bob"}, admin: admin}
	primary := New(ts)
	primary.SetAdmin(admin)
	primary.SetACL(admin)
	primary.SetAdminSecret("secret-secret-secret-secret-32bytes")
	primary.SetNodeInfo("tchk", "hk", "")
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	upStore := upstream.New(primarySrv.URL, "secret-secret-secret-secret-32bytes")
	sat := New(upStore)
	sat.SetAdminSecret("secret-secret-secret-secret-32bytes")
	sat.SetUpstreamRelay(primarySrv.URL, "secret-secret-secret-secret-32bytes")
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()
	sat.SetNodeInfo("ls", "cn", satSrv.URL)
	sat.StartSatellite()
	defer sat.StopSatellite()

	// Share alice/legacy-pc with bob in primary ACL.
	_ = admin.AddACL("alice", "legacy-pc", "bob", false)

	// Connect legacy agent (#4: no device_id, hostname only) via HTTP /h/poll on satellite!
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, satSrv.URL+"/h/poll?device=legacy-pc&name=legacy-pc&inst=i1", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()

	// Wait until primary sees legacy-pc via satellite presence.
	deadline := time.Now().Add(3 * time.Second)
	for !primary.deviceLive("alice", "legacy-pc") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !primary.deviceLive("alice", "legacy-pc") {
		t.Fatal("primary did not observe satellite legacy agent registration")
	}

	// Shared grantee bob resolves alice/legacy-pc via satellite /resolve -> ACL proxy -> node_url = satSrv.URL.
	req, _ := http.NewRequest(http.MethodGet, satSrv.URL+"/resolve?target=alice/legacy-pc", nil)
	req.Header.Set("Authorization", "Bearer tok-bob")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("bob /resolve on satellite failed: %v %v", resp, err)
	}
	var res protocol.NodeResolveResponse
	_ = json.NewDecoder(resp.Body).Decode(&res)
	resp.Body.Close()
	if res.Target != "alice/legacy-pc" || res.NodeID != "ls" || res.NodeURL != satSrv.URL {
		t.Fatalf("bob /resolve = %+v, want ls (%s)", res, satSrv.URL)
	}

	// Verify /peers on primary and satellite includes legacy-pc.
	req, _ = http.NewRequest(http.MethodGet, primarySrv.URL+"/peers", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, _ = http.DefaultClient.Do(req)
	var peers struct {
		Devices []string `json:"devices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&peers)
	resp.Body.Close()
	if len(peers.Devices) != 1 || peers.Devices[0] != "legacy-pc" {
		t.Fatalf("primary /peers = %+v", peers.Devices)
	}

	// Disable alice on primary -> primary pushes /admin/nodes/invalidate to sat -> sat returns 403 account-disabled.
	disBody := strings.NewReader(`{"namespace":"alice","disabled":true}`)
	req, _ = http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/users/disable", disBody)
	req.Header.Set("X-Admin-Secret", "secret-secret-secret-secret-32bytes")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("disable alice = %v %v", resp, err)
	}
	resp.Body.Close()

	// Poll /h/poll on satellite until 403 account-disabled arrives (immediate via invalidation push).
	deadline = time.Now().Add(3 * time.Second)
	got403 := false
	for time.Now().Before(deadline) {
		pctx, pcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		req, _ := http.NewRequestWithContext(pctx, http.MethodGet, satSrv.URL+"/h/poll?device=legacy-pc&name=legacy-pc&inst=i2", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		resp, err := http.DefaultClient.Do(req)
		pcancel()
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusForbidden {
				got403 = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !got403 {
		t.Fatal("satellite did not enforce account-disabled (403) after primary invalidation push")
	}
}

func TestSatelliteStaleHeartbeatDoesNotHijackAndEvictsReplaced(t *testing.T) {
	const adminSecret = "secret-secret-secret-secret-32bytes"
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{tokens: map[string]string{"tok-alice": "alice"}, admin: admin}
	primary := New(ts)
	primary.SetAdmin(admin)
	primary.SetAdminSecret(adminSecret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	satA := New(upstream.New(primarySrv.URL, adminSecret))
	satA.SetAdminSecret(adminSecret)
	satA.SetUpstreamRelay(primarySrv.URL, adminSecret)
	satASrv := httptest.NewServer(satA.Handler())
	defer satASrv.Close()
	satA.SetNodeInfo("sat-a", "cn", satASrv.URL)
	satA.StartSatellite()
	defer satA.StopSatellite()

	satB := New(upstream.New(primarySrv.URL, adminSecret))
	satB.SetAdminSecret(adminSecret)
	satB.SetUpstreamRelay(primarySrv.URL, adminSecret)
	satBSrv := httptest.NewServer(satB.Handler())
	defer satBSrv.Close()
	satB.SetNodeInfo("sat-b", "us", satBSrv.URL)
	satB.StartSatellite()
	defer satB.StopSatellite()

	resolveNode := func() protocol.NodeResolveResponse {
		req, _ := http.NewRequest(http.MethodGet, primarySrv.URL+"/resolve?target=alice/work", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("/resolve err: %v", err)
		}
		defer resp.Body.Close()
		var out protocol.NodeResolveResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// Agent registers HTTP poll session on sat-a, then drops TCP without /h/deregister.
	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		req, _ := http.NewRequestWithContext(ctxA, http.MethodGet, satASrv.URL+"/h/poll?device=work&name=work&inst=inst-a", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if resolveNode().NodeID == "sat-a" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := resolveNode(); got.NodeID != "sat-a" {
		t.Fatalf("expected sat-a initially, got %+v", got)
	}
	cancelA()
	<-doneA

	if !satA.deviceLiveLocal("alice", "work") {
		t.Fatal("expected sat-a to still hold stale hagent after dropped /h/poll")
	}

	// Agent reconnects to sat-b.
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	go func() {
		req, _ := http.NewRequestWithContext(ctxB, http.MethodGet, satBSrv.URL+"/h/poll?device=work&name=work&inst=inst-b", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if resolveNode().NodeID == "sat-b" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := resolveNode(); got.NodeID != "sat-b" {
		t.Fatalf("expected primary /resolve to switch to sat-b, got %+v", got)
	}

	// sat-a fires periodic heartbeat sync -> primary must reject takeover and sat-a must evict stale hagent.
	satA.syncAllPresenceToUpstream()
	if got := resolveNode(); got.NodeID != "sat-b" || got.NodeURL != satBSrv.URL {
		t.Fatalf("stale sat-a heartbeat hijacked presence: %+v", got)
	}
	if satA.deviceLiveLocal("alice", "work") {
		t.Fatal("sat-a did not evict stale hagent after Replaced=true heartbeat response")
	}

	// Empty Inst on Online: false must NOT wipe non-empty sat-b Inst.
	b, _ := json.Marshal(protocol.NodePresenceEvent{
		NodeID:    "sat-b",
		Namespace: "alice",
		DeviceID:  "work",
		Online:    false,
		Inst:      "",
	})
	req, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/nodes/presence", bytes.NewReader(b))
	req.Header.Set("X-Admin-Secret", adminSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("presence offline request err: %v", err)
	}
	resp.Body.Close()
	if got := resolveNode(); got.NodeID != "sat-b" {
		t.Fatalf("empty Inst offline event wiped sat-b presence: %+v", got)
	}

	// adminDeviceRemove must clear satPresence on primary.
	rmReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/devices/remove", strings.NewReader(`{"namespace":"alice","device":"work"}`))
	rmReq.Header.Set("X-Admin-Secret", adminSecret)
	rmResp, err := http.DefaultClient.Do(rmReq)
	if err != nil || rmResp.StatusCode != http.StatusOK {
		t.Fatalf("admin/devices/remove failed: %v %v", rmResp, err)
	}
	rmResp.Body.Close()
	primary.nodesMu.Lock()
	_, stillPresent := primary.satPresence["alice/work"]
	primary.nodesMu.Unlock()
	if stillPresent {
		t.Fatal("adminDeviceRemove did not clear satPresence entry")
	}

	// Re-populate satPresence and verify disconnectNamespace clears it.
	primary.reportSatellitePresenceToSelfForTest("sat-b", "alice", "work", "inst-b")
	primary.disconnectNamespace("alice")
	primary.nodesMu.Lock()
	_, stillPresent = primary.satPresence["alice/work"]
	primary.nodesMu.Unlock()
	if stillPresent {
		t.Fatal("disconnectNamespace did not clear satPresence entry")
	}
}

func (r *Relay) reportSatellitePresenceToSelfForTest(nodeID, ns, dev, inst string) {
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	r.satPresence[ns+"/"+dev] = &satellitePresence{
		nodeID:    nodeID,
		namespace: ns,
		deviceID:  dev,
		inst:      inst,
		updatedAt: time.Now().UTC(),
		expiresAt: time.Now().UTC().Add(time.Minute),
	}
}

func TestSatelliteResolvePrefersLiveLocalOverStaleUpstream(t *testing.T) {
	const adminSecret = "secret-secret-secret-secret-32bytes"
	primary := New(EnvTokenStore("tok-alice:alice"))
	primary.SetAdminSecret(adminSecret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	satB := New(upstream.New(primarySrv.URL, adminSecret))
	satB.SetAdminSecret(adminSecret)
	satB.SetUpstreamRelay(primarySrv.URL, adminSecret)
	satBSrv := httptest.NewServer(satB.Handler())
	defer satBSrv.Close()
	satB.SetNodeInfo("sat-b", "us", satBSrv.URL)

	// Pretend upstream still thinks device is on sat-a.
	regBody, _ := json.Marshal(protocol.NodeRegisterRequest{ID: "sat-a", URL: "https://sat-a.example.com"})
	regReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/nodes/register", bytes.NewReader(regBody))
	regReq.Header.Set("X-Admin-Secret", adminSecret)
	if resp, err := http.DefaultClient.Do(regReq); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("register sat-a failed: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	primary.reportSatellitePresenceToSelfForTest("sat-a", "alice", "work", "inst-a")

	// Meanwhile sat-b already has a live local hagent for alice/work.
	satB.hmu.Lock()
	satB.hagents["alice/work"] = &httpAgent{
		ns:       "alice",
		device:   "work",
		inst:     "inst-b",
		lastSeen: time.Now(),
	}
	satB.hmu.Unlock()

	req, _ := http.NewRequest(http.MethodGet, satBSrv.URL+"/resolve?target=alice/work", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("satB /resolve err: %v %v", resp, err)
	}
	defer resp.Body.Close()
	var res protocol.NodeResolveResponse
	_ = json.NewDecoder(resp.Body).Decode(&res)
	if res.NodeID != "sat-b" || res.NodeURL != satBSrv.URL {
		t.Fatalf("satB /resolve did not prefer live local agent: %+v", res)
	}
}

func TestPrimaryDefaultNodeIDRejectsSatelliteIDDefault(t *testing.T) {
	const adminSecret = "secret-secret-secret-secret-32bytes"
	primary := New(EnvTokenStore("tok:alice"))
	primary.SetAdminSecret(adminSecret)
	// Do NOT call SetNodeInfo -> effectiveNodeID() is "default".
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()

	body, _ := json.Marshal(protocol.NodeRegisterRequest{
		ID:  "default",
		URL: "https://sat.example.com",
	})
	req, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/nodes/register", bytes.NewReader(body))
	req.Header.Set("X-Admin-Secret", adminSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("register err: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict registering id=default when primary uses default node ID, got %d", resp.StatusCode)
	}
}

func TestNodeURLSecurityAndOriginValidation(t *testing.T) {
	const adminSecret = "secret-secret-secret-secret-32bytes"
	primary := New(EnvTokenStore("tok:alice"))
	primary.SetAdminSecret(adminSecret)
	primary.SetNodeInfo("tchk", "hk", "https://primary.example.com")
	// Invalid URLs must be ignored rather than clobbering valid publicURL.
	primary.SetNodeInfo("tchk", "hk", "https://user:pass@primary.example.com")
	primary.SetNodeInfo("tchk", "hk", "https://primary.example.com/unexpected")
	if primary.nodePublicURL != "https://primary.example.com" {
		t.Fatalf("SetNodeInfo stored invalid URL: %q", primary.nodePublicURL)
	}

	// effectivePublicURL must ignore untrusted non-loopback req.Host when nodePublicURL is empty.
	rNoPub := New(EnvTokenStore("tok:alice"))
	rNoPub.SetNodeInfo("sat", "us", "")
	untrustedReq := httptest.NewRequest(http.MethodGet, "http://evil.example.com/resolve", nil)
	untrustedReq.Host = "evil.example.com"
	if got := rNoPub.effectivePublicURL(untrustedReq); got != "" {
		t.Fatalf("effectivePublicURL trusted arbitrary Host: %q", got)
	}
	loopbackReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/resolve", nil)
	loopbackReq.Host = "127.0.0.1:8080"
	if got := rNoPub.effectivePublicURL(loopbackReq); got != "http://127.0.0.1:8080" {
		t.Fatalf("effectivePublicURL on loopback = %q, want http://127.0.0.1:8080", got)
	}

	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()

	// Reject non-loopback http:// satellite when primary is https://primary.example.com.
	for _, badURL := range []string{
		"http://sat.example.com",
		"https://sat.example.com/path",
		"https://u:p@sat.example.com",
	} {
		body, _ := json.Marshal(protocol.NodeRegisterRequest{ID: "sat", URL: badURL})
		req, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/nodes/register", bytes.NewReader(body))
		req.Header.Set("X-Admin-Secret", adminSecret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("register err: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %q, got %d", badURL, resp.StatusCode)
		}
	}

	// Loopback http://127.0.0.1 is allowed for local dev/testing even when primary is https://.
	okBody, _ := json.Marshal(protocol.NodeRegisterRequest{ID: "sat-local", URL: "http://127.0.0.1:18080"})
	req, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/admin/nodes/register", bytes.NewReader(okBody))
	req.Header.Set("X-Admin-Secret", adminSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("register loopback err: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK for loopback http://127.0.0.1:18080, got %d", resp.StatusCode)
	}
}

func TestSatelliteStaleHeartbeatAfterMoveToPrimaryIsRejectedAndEvicted(t *testing.T) {
	const adminSecret = "secret-secret-secret-secret-32bytes"
	admin := newFakeNodeAdmin()
	ts := &fakeNodeTokenStore{tokens: map[string]string{"tok-alice": "alice"}, admin: admin}
	primary := New(ts)
	primary.SetAdmin(admin)
	primary.SetAdminSecret(adminSecret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	satA := New(upstream.New(primarySrv.URL, adminSecret))
	satA.SetAdminSecret(adminSecret)
	satA.SetUpstreamRelay(primarySrv.URL, adminSecret)
	satASrv := httptest.NewServer(satA.Handler())
	defer satASrv.Close()
	satA.SetNodeInfo("sat-a", "cn", satASrv.URL)
	satA.StartSatellite()
	defer satA.StopSatellite()

	resolveNode := func() protocol.NodeResolveResponse {
		req, _ := http.NewRequest(http.MethodGet, primarySrv.URL+"/resolve?target=alice/work", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("/resolve err: %v", err)
		}
		defer resp.Body.Close()
		var out protocol.NodeResolveResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// Agent connects on sat-a and drops TCP without /h/deregister.
	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		req, _ := http.NewRequestWithContext(ctxA, http.MethodGet, satASrv.URL+"/h/poll?device=work&name=work&inst=inst-a", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if resolveNode().NodeID == "sat-a" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := resolveNode(); got.NodeID != "sat-a" {
		t.Fatalf("expected sat-a initially, got %+v", got)
	}
	cancelA()
	<-doneA

	// Agent moves to primary.
	ctxP, cancelP := context.WithCancel(context.Background())
	doneP := make(chan struct{})
	go func() {
		defer close(doneP)
		req, _ := http.NewRequestWithContext(ctxP, http.MethodGet, primarySrv.URL+"/h/poll?device=work&name=work&inst=inst-p", nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if primary.deviceLiveLocal("alice", "work") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !primary.deviceLiveLocal("alice", "work") {
		t.Fatal("primary did not become locally live for alice/work")
	}

	// sat-a fires delayed heartbeat sync -> primary must NOT resurrect satPresence and must return Replaced=true so sat-a evicts.
	satA.syncAllPresenceToUpstream()
	if satA.deviceLiveLocal("alice", "work") {
		t.Fatal("sat-a did not evict stale local hagent when agent moved to primary")
	}
	primary.nodesMu.Lock()
	_, resurrected := primary.satPresence["alice/work"]
	primary.nodesMu.Unlock()
	if resurrected {
		t.Fatal("primary resurrected ghost satPresence entry from stale sat-a heartbeat")
	}

	// Agent deregisters from primary cleanly.
	cancelP()
	<-doneP
	deregReq, _ := http.NewRequest(http.MethodPost, primarySrv.URL+"/h/deregister?device=work&inst=inst-p", nil)
	deregReq.Header.Set("Authorization", "Bearer tok-alice")
	deregResp, err := http.DefaultClient.Do(deregReq)
	if err != nil {
		t.Fatalf("/h/deregister err: %v", err)
	}
	deregResp.Body.Close()

	if primary.deviceLive("alice", "work") {
		t.Fatal("primary.deviceLive is still true after deregister (ghost sat-a presence)")
	}
	if satA.deviceLiveLocal("alice", "work") {
		t.Fatal("satA.deviceLiveLocal still true")
	}
}
