package portal

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/client"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/transport"
)

type portalSatAdmin struct {
	mu       sync.Mutex
	devices  map[string][]map[string]any
	disabled map[string]*time.Time
}

func (p *portalSatAdmin) ResolveUser(identity string) (string, error) { return identity, nil }
func (p *portalSatAdmin) ResolveIdentity(provider, subject, login, name, reservedNS string) (string, string, error) {
	return "alice", "user", nil
}
func (p *portalSatAdmin) CreateInvite(string) (relay.Invite, error)             { return relay.Invite{}, nil }
func (p *portalSatAdmin) ListInvites() ([]relay.Invite, error)                  { return nil, nil }
func (p *portalSatAdmin) RevokeInvite(int) (bool, error)                        { return false, nil }
func (p *portalSatAdmin) UpsertDevice(ns, name, fp string)                      {}
func (p *portalSatAdmin) IssueToken(string, string, int) (string, error)        { return "", nil }
func (p *portalSatAdmin) ListTokens(string) ([]map[string]any, error)           { return nil, nil }
func (p *portalSatAdmin) RevokeToken(string, int) error                         { return nil }
func (p *portalSatAdmin) ListUsers() ([]string, error)                          { return nil, nil }
func (p *portalSatAdmin) ListAdminNamespaces() ([]string, error)                { return nil, nil }
func (p *portalSatAdmin) LookupUser(string) (bool, error)                       { return true, nil }
func (p *portalSatAdmin) ListFriends(string) ([]relay.Friend, error)            { return nil, nil }
func (p *portalSatAdmin) IsFriend(a, b string) (bool, error)                    { return false, nil }
func (p *portalSatAdmin) RemoveDevice(string, string) error                     { return nil }
func (p *portalSatAdmin) ListACL(string) ([]map[string]any, error)              { return nil, nil }
func (p *portalSatAdmin) ListReceivedACL(string) ([]relay.ReceivedShare, error) { return nil, nil }
func (p *portalSatAdmin) AddACL(string, string, string, bool) error             { return nil }
func (p *portalSatAdmin) SetACLManage(string, string, string, bool) (bool, error) {
	return false, nil
}
func (p *portalSatAdmin) GrantACL(string, string, string, bool) (int, error) { return 0, nil }
func (p *portalSatAdmin) RevokeACL(string, int) error                        { return nil }
func (p *portalSatAdmin) RevokeACLMatch(string, int, string, string) (bool, error) {
	return false, nil
}
func (p *portalSatAdmin) ListAudit(string) ([]map[string]any, error) { return nil, nil }
func (p *portalSatAdmin) RoleForNamespace(string) (string, error)    { return "user", nil }
func (p *portalSatAdmin) CreateAccessRequest(string, string, string, string) (relay.AccessRequest, error) {
	return relay.AccessRequest{}, nil
}
func (p *portalSatAdmin) LatestAccessRequest(string, string) (relay.AccessRequest, bool, error) {
	return relay.AccessRequest{}, false, nil
}
func (p *portalSatAdmin) ListAccessRequests() ([]relay.AccessRequest, error) { return nil, nil }
func (p *portalSatAdmin) DecideAccessRequest(int, string, string) (relay.AccessRequest, bool, error) {
	return relay.AccessRequest{}, false, nil
}
func (p *portalSatAdmin) ContactEmail(string, string) (relay.ContactEmail, error) {
	return relay.ContactEmail{}, nil
}
func (p *portalSatAdmin) IssueEmailConfirmation(string, string, string, string, string) (relay.EmailConfirmation, string, error) {
	return relay.EmailConfirmation{}, "", nil
}
func (p *portalSatAdmin) MarkEmailConfirmationSent(int) error           { return nil }
func (p *portalSatAdmin) FailEmailConfirmation(int) error               { return nil }
func (p *portalSatAdmin) CancelEmailConfirmations(string, string) error { return nil }
func (p *portalSatAdmin) PeekEmailConfirmation(string) (relay.EmailConfirmation, error) {
	return relay.EmailConfirmation{}, nil
}
func (p *portalSatAdmin) ConfirmEmail(string) (relay.EmailConfirmation, error) {
	return relay.EmailConfirmation{}, nil
}
func (p *portalSatAdmin) FriendRequest(string, string, string) (string, error) { return "", nil }
func (p *portalSatAdmin) FriendAccept(string, string) error                    { return nil }
func (p *portalSatAdmin) FriendDecline(string, string) error                   { return nil }
func (p *portalSatAdmin) FriendRemove(string, string) error                    { return nil }
func (p *portalSatAdmin) RegisterDevice(ns, id, name, fp string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.devices[ns] = []map[string]any{{"name": id, "owner": ns, "display_name": name, "fingerprint": fp}}
	return true, nil
}
func (p *portalSatAdmin) ListDevices(ns string) ([]map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []map[string]any
	for _, d := range p.devices[ns] {
		cp := map[string]any{}
		for k, v := range d {
			cp[k] = v
		}
		out = append(out, cp)
	}
	return out, nil
}
func (p *portalSatAdmin) AccountDisabled(ns string) (*time.Time, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.disabled[ns]
	return at, ok, nil
}
func (p *portalSatAdmin) SetAccountDisabled(ns string, disabled bool) (*time.Time, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled == nil {
		p.disabled = map[string]*time.Time{}
	}
	if disabled {
		now := time.Now().UTC()
		p.disabled[ns] = &now
		return &now, true, nil
	}
	p.disabled[ns] = nil
	return nil, true, nil
}

var _ relay.AccountDisabler = (*portalSatAdmin)(nil)

func TestPortalConsoleFollowsSatelliteNode(t *testing.T) {
	const adminSecret = "secret-secret-secret-secret-32bytes"
	admin := &portalSatAdmin{
		devices:  map[string][]map[string]any{},
		disabled: map[string]*time.Time{"alice": nil},
	}

	primary := relay.New(relay.EnvTokenStore("alice-tok:alice,portal-tok:portal"))
	primary.SetAdmin(admin)
	primary.SetPortalNS("portal")
	primary.SetAdminSecret(adminSecret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	upStore := upstream.New(primarySrv.URL, adminSecret)
	sat := relay.New(upStore)
	sat.SetPortalNS("portal")
	sat.SetAdminSecret(adminSecret)
	sat.SetUpstreamRelay(primarySrv.URL, adminSecret)
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()
	sat.SetNodeInfo("ls", "cn", satSrv.URL)
	sat.StartSatellite()
	defer sat.StopSatellite()

	// Portal identity.
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	portalID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	// Agent registers on satellite with portal's fingerprint pre-trusted.
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	agID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agent.Options{
		RelayURL:  satSrv.URL,
		Token:     "alice-tok",
		Name:      "sat-device",
		Transport: "http",
		PortalFPs: []string{portalID.Fingerprint},
		Mode:      policy.ModeNormal,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	agCtx, agCancel := context.WithCancel(context.Background())
	defer agCancel()
	go ag.Run(agCtx)

	// Wait for primary to reflect device presence on ls.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, primarySrv.URL+"/resolve?target="+ag.DeviceID(), nil)
		req.Header.Set("Authorization", "Bearer alice-tok")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			var res protocol.NodeResolveResponse
			_ = json.NewDecoder(resp.Body).Decode(&res)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && res.NodeURL == satSrv.URL {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Wire portal against primarySrv (admin + dialer).
	s := New(Config{
		RelayAdminURL: primarySrv.URL,
		AdminSecret:   adminSecret,
		UserHeader:    "X-Auth-Request-Email",
		RelayDialURL:  primarySrv.URL,
		PortalToken:   "portal-tok",
		Transport:     "http",
		Identity:      portalID,
		Known:         transport.NewMemStore(),
	})
	defer s.Close()
	portalSrv := httptest.NewServer(s.Handler())
	defer portalSrv.Close()

	// 1. /api/devices sees online=true via primary's merged satellite presence.
	req, _ := http.NewRequest(http.MethodGet, portalSrv.URL+"/api/devices", nil)
	req.Header.Set("X-Auth-Request-Email", "alice@example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/devices = %v %v", resp, err)
	}
	var csrfCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "wanctl_csrf" {
			csrfCookie = c
		}
	}
	var devList struct {
		Devices []struct {
			Name   string `json:"name"`
			Online bool   `json:"online"`
		} `json:"devices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&devList)
	resp.Body.Close()
	if len(devList.Devices) != 1 || !devList.Devices[0].Online {
		t.Fatalf("expected portal /api/devices online=true, got %+v", devList.Devices)
	}

	// 2. /api/devices/console follows node_url to satellite ls and opens console.
	req, _ = http.NewRequest(http.MethodGet, portalSrv.URL+"/api/devices/console?device="+ag.DeviceID(), nil)
	req.Header.Set("X-Auth-Request-Email", "alice@example.com")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/devices/console = %v %v", resp, err)
	}
	var st struct {
		Mode string `json:"mode"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.Mode != "normal" {
		t.Fatalf("console state mode = %q, want normal", st.Mode)
	}

	// 3. Unpaired controller pairs via primary->satellite while portal console is
	// active; portal surfaces pending pairing in /api/pending, approves it via
	// /api/devices/pair, and switches mode.
	ctlID, err := transport.IdentityFromSeed([]byte(strings.Repeat("p", 32)), "sat-ctl")
	if err != nil {
		t.Fatal(err)
	}
	known := transport.NewMemStore()
	if err := known.Pin("alice/"+ag.DeviceID(), agID.Fingerprint, false); err != nil {
		t.Fatal(err)
	}
	ctl := client.NewWith(ctlID, known, primarySrv.URL, "alice-tok", "http")
	ctl.SetLabel("test-ctl")
	t.Setenv("WANCTL_PORTAL", portalSrv.URL)
	type pairOutcome struct {
		trusted bool
		err     error
	}
	pairDone := make(chan pairOutcome, 1)
	go func() {
		tr, _, perr := ctl.Pair(agCtx, ag.DeviceID())
		pairDone <- pairOutcome{trusted: tr, err: perr}
	}()

	// Wait until /api/pending surfaces ctlID.Fingerprint from the satellite device.
	pendDeadline := time.Now().Add(4 * time.Second)
	foundPending := false
	for time.Now().Before(pendDeadline) {
		preq, _ := http.NewRequest(http.MethodGet, portalSrv.URL+"/api/pending", nil)
		preq.Header.Set("X-Auth-Request-Email", "alice@example.com")
		presp, perr := http.DefaultClient.Do(preq)
		if perr == nil {
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(presp.Body)
			presp.Body.Close()
			if presp.StatusCode == http.StatusOK && strings.Contains(buf.String(), ctlID.Fingerprint) {
				foundPending = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !foundPending {
		t.Fatalf("GET /api/pending never surfaced pending pairing for %s", ctlID.Fingerprint)
	}

	pairBody, _ := json.Marshal(map[string]string{"device": ag.DeviceID(), "fp": ctlID.Fingerprint, "verdict": "y"})
	req, _ = http.NewRequest(http.MethodPost, portalSrv.URL+"/api/devices/pair", bytes.NewReader(pairBody))
	req.Header.Set("X-Auth-Request-Email", "alice@example.com")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", portalSrv.URL)
	if csrfCookie != nil {
		req.AddCookie(csrfCookie)
		req.Header.Set("X-CSRF-Token", csrfCookie.Value)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/devices/pair = %v %v", resp, err)
	}
	resp.Body.Close()

	select {
	case out := <-pairDone:
		if out.err != nil || !out.trusted {
			t.Fatalf("ctl.Pair after portal approval = trusted=%v err=%v, want true/nil", out.trusted, out.err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("ctl.Pair did not complete after portal approval")
	}

	modeBody, _ := json.Marshal(map[string]string{"device": ag.DeviceID(), "mode": "bypass"})
	req, _ = http.NewRequest(http.MethodPost, portalSrv.URL+"/api/devices/mode", bytes.NewReader(modeBody))
	req.Header.Set("X-Auth-Request-Email", "alice@example.com")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", portalSrv.URL)
	if csrfCookie != nil {
		req.AddCookie(csrfCookie)
		req.Header.Set("X-CSRF-Token", csrfCookie.Value)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/devices/mode = %v %v", resp, err)
	}
	resp.Body.Close()

	var execOut, execErr strings.Builder
	code, err := ctl.ExecTo(agCtx, client.ExecRequest{
		Target:  ag.DeviceID(),
		Command: "echo portal-sat-ok",
		OneShot: true,
	}, &execOut, &execErr)
	if err != nil || code != 0 || strings.TrimSpace(execOut.String()) != "portal-sat-ok" {
		t.Fatalf("post-pair Exec = code=%d out=%q errOut=%q err=%v", code, execOut.String(), execErr.String(), err)
	}
}

func TestPortalAuthLoginPreservesHashFragment(t *testing.T) {
	// 1. Server safeNext must preserve deep-link fragments like /#pair?device=...
	want := "/#pair?device=b2ae5b67-a45d-4b30-b543-0059b5332e8c&fp=SHA256%3Aabc"
	if got := safeNext(want); got != want {
		t.Fatalf("safeNext(%q) = %q, want preserved fragment", want, got)
	}
	// 2. auth.js on /auth/login must carry location.hash into the GitHub OAuth
	// button's next parameter so opening /#pair?... while logged out pops the
	// pairing confirmation card after sign-in instead of dropping the hash.
	raw, err := assets.ReadFile("web/auth.js")
	if err != nil {
		t.Fatalf("read web/auth.js: %v", err)
	}
	js := string(raw)
	if !strings.Contains(js, "location.hash") || !strings.Contains(js, "/auth/github") {
		t.Fatalf("web/auth.js must preserve location.hash into /auth/github next parameter on login page")
	}
}

func TestPortalSatellitePostgresEndToEnd(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("WANCTL_TEST_POSTGRES"))
	if dsn == "" {
		if os.Getenv("WANCTL_REQUIRE_POSTGRES") == "1" {
			t.Fatal("WANCTL_REQUIRE_POSTGRES=1 but WANCTL_TEST_POSTGRES is unset")
		}
		t.Skip("set WANCTL_TEST_POSTGRES to run real-Postgres Portal+Primary+Satellite test")
	}
	schema := "portal_sat_pg_" + strings.ReplaceAll(time.Now().Format("150405.000000"), ".", "")
	baseDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if _, err := baseDB.Exec("CREATE SCHEMA " + schema); err != nil {
		baseDB.Close()
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = baseDB.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = baseDB.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()

	pg, err := relay.OpenPG(u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })

	if _, err := baseDB.Exec("INSERT INTO " + schema + ".users (provider, provider_subject, namespace, name, role) VALUES ('header','alice@example.com','alice','Alice','user')"); err != nil {
		t.Fatal(err)
	}
	aliceTok, err := pg.IssueToken("alice", "pg-alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	portalTok, err := pg.IssueToken("portal", "pg-portal", 0)
	if err != nil {
		t.Fatal(err)
	}

	const adminSecret = "secret-secret-secret-secret-32bytes"
	primary := relay.New(pg)
	primary.SetAdmin(pg)
	primary.SetACL(pg)
	primary.SetPortalNS("portal")
	primary.SetAdminSecret(adminSecret)
	primarySrv := httptest.NewServer(primary.Handler())
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	sat := relay.New(upstream.New(primarySrv.URL, adminSecret))
	sat.SetPortalNS("portal")
	sat.SetAdminSecret(adminSecret)
	sat.SetUpstreamRelay(primarySrv.URL, adminSecret)
	satSrv := httptest.NewServer(sat.Handler())
	defer satSrv.Close()
	sat.SetNodeInfo("ls", "cn", satSrv.URL)
	sat.StartSatellite()
	defer sat.StopSatellite()

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	portalID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	ag, err := agent.New(agent.Options{
		RelayURL:  primarySrv.URL,
		RelayNode: "ls",
		Token:     aliceTok,
		Name:      "pg-sat-device",
		Transport: "http",
		PortalFPs: []string{portalID.Fingerprint},
		Mode:      policy.ModeNormal,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	agCtx, agCancel := context.WithCancel(context.Background())
	defer agCancel()
	go ag.Run(agCtx)

	deadline := time.Now().Add(5 * time.Second)
	probeClient := &http.Client{Timeout: time.Second}
	routedToSat := false
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, primarySrv.URL+"/resolve?target=alice/"+ag.DeviceID(), nil)
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		resp, err := probeClient.Do(req)
		if err == nil {
			var res protocol.NodeResolveResponse
			_ = json.NewDecoder(resp.Body).Decode(&res)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && res.NodeURL == satSrv.URL {
				routedToSat = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !routedToSat {
		t.Fatalf("real-PG agent did not route to satellite %s within 5s", satSrv.URL)
	}

	s := New(Config{
		RelayAdminURL: primarySrv.URL,
		AdminSecret:   adminSecret,
		UserHeader:    "X-Auth-Request-Email",
		RelayDialURL:  primarySrv.URL,
		PortalToken:   portalTok,
		Transport:     "http",
		Identity:      portalID,
		Known:         transport.NewMemStore(),
	})
	defer s.Close()
	portalSrv := httptest.NewServer(s.Handler())
	defer portalSrv.Close()

	req, _ := http.NewRequest(http.MethodGet, portalSrv.URL+"/api/devices/console?device="+ag.DeviceID(), nil)
	req.Header.Set("X-Auth-Request-Email", "alice@example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("real-PG portal GET /api/devices/console = %v %v", resp, err)
	}
	resp.Body.Close()
}
