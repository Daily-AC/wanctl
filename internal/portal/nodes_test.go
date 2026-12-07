package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/transport"
)

type portalSatAdmin struct {
	mu      sync.Mutex
	devices map[string][]map[string]any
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

func TestPortalConsoleFollowsSatelliteNode(t *testing.T) {
	const adminSecret = "secret-secret-secret-secret-32bytes"
	admin := &portalSatAdmin{devices: map[string][]map[string]any{}}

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
}
