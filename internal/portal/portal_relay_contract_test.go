package portal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/relay"
	"wanctl/internal/serverlog"
	"wanctl/internal/transport"
)

const contractAdminSecret = "wanctl_contract_admin_secret_0123456789abcdef"

type contractIdentity struct {
	Namespace string
	Role      string
	Disabled  bool
	Conflict  bool
	Pending   bool
	Email     string
	Confirmed bool
}

type contractDevice struct {
	Owner         string
	Name          string
	Alias         string
	Fingerprint   string
	DisplayName   string
	WanctlVersion string
}

type contractToken struct {
	ID        int
	Namespace string
	Raw       string
	Label     string
	Kind      string
	CreatedAt time.Time
	ExpiresAt *time.Time
	RevokedAt *time.Time
}

type contractACL struct {
	ID        int
	Owner     string
	Device    string
	Grantee   string
	Manage    bool
	CreatedAt time.Time
	RevokedAt *time.Time
}

type contractFriend struct {
	Requester string
	Addressee string
	Status    string
	Since     time.Time
}

// contractAdminStore is a thread-safe in-memory implementation of the relay
// store interfaces (AdminStore, DeviceAliasStore, NotifyStore, delegation.Store)
// so tests exercise a real portal.Server wired over HTTP to a real relay.Relay.
type contractAdminStore struct {
	mu sync.Mutex

	identities map[string]contractIdentity // "provider\x00subject" -> identity
	users      map[string]string           // namespace -> role
	devices    map[string]*contractDevice  // "ns/name" -> device

	nextTokenID int
	tokens      []*contractToken

	nextACLID int
	acls      []*contractACL

	friends []*contractFriend

	nextInviteID int
	invites      []*relay.Invite

	nextReqID      int
	accessRequests []*relay.AccessRequest

	delegations map[string]delegation.Request

	webhooks     map[string]relay.NotifyWebhook
	deviceNotify map[string]relay.DeviceNotify
	notifyHealth map[string]relay.NotifyHealth

	lark map[string]relay.DeviceLarkApproval

	audits map[string][]map[string]any
}

func newContractAdminStore() *contractAdminStore {
	return &contractAdminStore{
		identities:   map[string]contractIdentity{},
		users:        map[string]string{},
		devices:      map[string]*contractDevice{},
		delegations:  map[string]delegation.Request{},
		webhooks:     map[string]relay.NotifyWebhook{},
		deviceNotify: map[string]relay.DeviceNotify{},
		notifyHealth: map[string]relay.NotifyHealth{},
		lark:         map[string]relay.DeviceLarkApproval{},
		audits:       map[string][]map[string]any{},
	}
}

func (s *contractAdminStore) seedUser(provider, subject string, id contractIdentity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identities[provider+"\x00"+subject] = id
	if id.Namespace != "" && !id.Pending && !id.Conflict {
		role := id.Role
		if role == "" {
			role = "user"
		}
		s.users[id.Namespace] = role
	}
}

func (s *contractAdminStore) seedDevice(d contractDevice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := d
	if cp.DisplayName == "" {
		cp.DisplayName = cp.Name
	}
	s.devices[cp.Owner+"/"+cp.Name] = &cp
}

func (s *contractAdminStore) seedAudit(ns, device, event string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits[ns] = append(s.audits[ns], map[string]any{
		"ts":     time.Now().UTC(),
		"device": device,
		"event":  event,
	})
}

func (s *contractAdminStore) seedDelegation(req delegation.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delegations[req.ID] = req
}

// --- relay.AdminStore ---

func (s *contractAdminStore) ResolveUser(identity string) (string, error) {
	ns, _, err := s.ResolveIdentity("header", identity, "", "", "")
	return ns, err
}

func (s *contractAdminStore) ResolveIdentity(provider, subject, login, name, reservedNS string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(provider)) + "\x00" + strings.TrimSpace(subject)
	rec, ok := s.identities[key]
	if !ok {
		return "", "", relay.ErrPendingInvite
	}
	if rec.Disabled {
		return "", "", relay.ErrAccountDisabled
	}
	if rec.Conflict {
		return "", "", fmt.Errorf("%w: %q", relay.ErrNamespaceConflict, rec.Namespace)
	}
	if rec.Pending {
		return "", "", relay.ErrPendingInvite
	}
	if reservedNS != "" && strings.EqualFold(rec.Namespace, reservedNS) {
		return "", "", fmt.Errorf("%w: %q is reserved", relay.ErrNamespaceConflict, rec.Namespace)
	}
	role := rec.Role
	if role == "" {
		role = "user"
	}
	return rec.Namespace, role, nil
}

func (s *contractAdminStore) CreateInvite(githubLogin string) (relay.Invite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	login := strings.ToLower(strings.TrimSpace(githubLogin))
	if login == "" {
		return relay.Invite{}, fmt.Errorf("%w: a GitHub login is required", relay.ErrInviteLogin)
	}
	s.nextInviteID++
	inv := &relay.Invite{
		ID:          s.nextInviteID,
		GitHubLogin: login,
		CreatedAt:   time.Now().UTC().Truncate(time.Second),
	}
	s.invites = append(s.invites, inv)
	return *inv, nil
}

func (s *contractAdminStore) ListInvites() ([]relay.Invite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]relay.Invite, 0, len(s.invites))
	for i := len(s.invites) - 1; i >= 0; i-- {
		out = append(out, *s.invites[i])
	}
	return out, nil
}

func (s *contractAdminStore) RevokeInvite(id int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, inv := range s.invites {
		if inv.ID == id && inv.UsedAt == nil {
			s.invites = append(s.invites[:i], s.invites[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

func (s *contractAdminStore) UpsertDevice(namespace, name, fingerprint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := namespace + "/" + name
	if existing, ok := s.devices[key]; ok {
		if fingerprint != "" {
			existing.Fingerprint = fingerprint
		}
		return
	}
	s.devices[key] = &contractDevice{Owner: namespace, Name: name, DisplayName: name, Fingerprint: fingerprint}
}

func (s *contractAdminStore) IssueToken(namespace, label string, days int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextTokenID++
	var rawBuf [20]byte
	_, _ = rand.Read(rawBuf[:])
	raw := "wanctl_" + hex.EncodeToString(rawBuf[:])
	now := time.Now().UTC().Truncate(time.Second)
	var exp *time.Time
	if days > 0 {
		t := now.AddDate(0, 0, days)
		exp = &t
	}
	s.tokens = append(s.tokens, &contractToken{
		ID:        s.nextTokenID,
		Namespace: namespace,
		Raw:       raw,
		Label:     label,
		Kind:      "access",
		CreatedAt: now,
		ExpiresAt: exp,
	})
	return raw, nil
}

func (s *contractAdminStore) ListTokens(namespace string) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for i := len(s.tokens) - 1; i >= 0; i-- {
		tk := s.tokens[i]
		if tk.Namespace != namespace {
			continue
		}
		out = append(out, map[string]any{
			"id":         tk.ID,
			"label":      tk.Label,
			"created_at": tk.CreatedAt,
			"expires_at": tk.ExpiresAt,
			"revoked_at": tk.RevokedAt,
			"kind":       tk.Kind,
			"grant_id":   "",
			"devices":    []map[string]string{},
		})
	}
	return out, nil
}

func (s *contractAdminStore) RevokeToken(namespace string, id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Second)
	for _, tk := range s.tokens {
		if tk.Namespace == namespace && tk.ID == id && tk.RevokedAt == nil {
			tk.RevokedAt = &now
		}
	}
	return nil
}

func (s *contractAdminStore) ListDevices(namespace string) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	keys := make([]string, 0, len(s.devices))
	for k := range s.devices {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		d := s.devices[k]
		if d.Owner == namespace {
			out = append(out, map[string]any{
				"name":           d.Name,
				"alias":          d.Alias,
				"fingerprint":    d.Fingerprint,
				"last_seen":      time.Now().UTC(),
				"wanctl_version": d.WanctlVersion,
				"opencu_version": "",
				"owner":          d.Owner,
				"shared":         false,
				"display_name":   d.DisplayName,
				"legacy_name":    "",
			})
		}
	}
	for _, a := range s.acls {
		if a.Grantee != namespace || a.RevokedAt != nil {
			continue
		}
		d, ok := s.devices[a.Owner+"/"+a.Device]
		if !ok {
			continue
		}
		out = append(out, map[string]any{
			"name":           d.Name,
			"alias":          d.Alias,
			"fingerprint":    d.Fingerprint,
			"last_seen":      time.Now().UTC(),
			"wanctl_version": d.WanctlVersion,
			"opencu_version": "",
			"owner":          d.Owner,
			"shared":         true,
			"perms":          relay.SharedGrant,
			"manage":         a.Manage,
			"display_name":   d.DisplayName,
			"legacy_name":    "",
		})
	}
	return out, nil
}

func (s *contractAdminStore) ListLarkApproval(namespace string) ([]relay.DeviceLarkApproval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []relay.DeviceLarkApproval{}
	for _, cfg := range s.lark {
		if cfg.Namespace == namespace {
			out = append(out, cfg)
		}
	}
	return out, nil
}

func (s *contractAdminStore) UpsertLarkApproval(cfg relay.DeviceLarkApproval) (relay.DeviceLarkApproval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	s.lark[cfg.Namespace+"/"+cfg.Device] = cfg
	return cfg, nil
}

func (s *contractAdminStore) ListUsers() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.users))
	for ns := range s.users {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out, nil
}

func (s *contractAdminStore) ListAdminNamespaces() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for ns, role := range s.users {
		if role == "admin" {
			out = append(out, ns)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *contractAdminStore) LookupUser(namespace string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.users[namespace]
	return ok, nil
}

func (s *contractAdminStore) CreateAccessRequest(provider, subject, login, note string) (relay.AccessRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.accessRequests) - 1; i >= 0; i-- {
		existing := s.accessRequests[i]
		if existing.Provider == provider && existing.Subject == subject {
			switch existing.Status {
			case "pending":
				return relay.AccessRequest{}, relay.ErrAccessRequestOpen
			case "approved":
				return relay.AccessRequest{}, relay.ErrAccessRequestSettled
			}
			break
		}
	}
	s.nextReqID++
	req := &relay.AccessRequest{
		ID:        s.nextReqID,
		Provider:  provider,
		Subject:   subject,
		Login:     login,
		Note:      note,
		Status:    "pending",
		CreatedAt: time.Now().UTC().Truncate(time.Second),
	}
	s.accessRequests = append(s.accessRequests, req)
	return *req, nil
}

func (s *contractAdminStore) LatestAccessRequest(provider, subject string) (relay.AccessRequest, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.accessRequests) - 1; i >= 0; i-- {
		req := s.accessRequests[i]
		if req.Provider == provider && req.Subject == subject {
			return *req, true, nil
		}
	}
	return relay.AccessRequest{}, false, nil
}

func (s *contractAdminStore) ListAccessRequests() ([]relay.AccessRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]relay.AccessRequest, 0, len(s.accessRequests))
	for i := len(s.accessRequests) - 1; i >= 0; i-- {
		out = append(out, *s.accessRequests[i])
	}
	return out, nil
}

func (s *contractAdminStore) DecideAccessRequest(id int, status, decidedBy string) (relay.AccessRequest, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, req := range s.accessRequests {
		if req.ID == id && req.Status == "pending" {
			now := time.Now().UTC().Truncate(time.Second)
			req.Status = status
			req.DecidedAt = &now
			req.DecidedBy = decidedBy
			if status == "approved" {
				s.nextInviteID++
				s.invites = append(s.invites, &relay.Invite{
					ID:          s.nextInviteID,
					GitHubLogin: req.Login,
					CreatedAt:   now,
				})
			}
			return *req, true, nil
		}
	}
	return relay.AccessRequest{}, false, nil
}

func (s *contractAdminStore) ContactEmail(provider, subject string) (relay.ContactEmail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.identities[strings.ToLower(strings.TrimSpace(provider))+"\x00"+strings.TrimSpace(subject)]
	if !ok {
		return relay.ContactEmail{}, nil
	}
	out := relay.ContactEmail{Address: rec.Email}
	if rec.Confirmed {
		t := time.Now().UTC().Truncate(time.Second)
		out.ConfirmedAt = &t
	}
	return out, nil
}

func (s *contractAdminStore) IssueEmailConfirmation(string, string, string, string, string) (relay.EmailConfirmation, string, error) {
	return relay.EmailConfirmation{}, "", nil
}
func (s *contractAdminStore) MarkEmailConfirmationSent(int) error           { return nil }
func (s *contractAdminStore) FailEmailConfirmation(int) error               { return nil }
func (s *contractAdminStore) CancelEmailConfirmations(string, string) error { return nil }
func (s *contractAdminStore) PeekEmailConfirmation(string) (relay.EmailConfirmation, error) {
	return relay.EmailConfirmation{}, relay.ErrTokenUnknown
}
func (s *contractAdminStore) ConfirmEmail(string) (relay.EmailConfirmation, error) {
	return relay.EmailConfirmation{}, relay.ErrTokenUnknown
}

func (s *contractAdminStore) FriendRequest(requester, addressee, reservedNS string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if requester == addressee {
		return "", fmt.Errorf("%w: cannot add yourself", relay.ErrNamespaceConflict)
	}
	if _, ok := s.users[addressee]; !ok {
		return "", relay.ErrNoSuchUser
	}
	for _, f := range s.friends {
		same := (f.Requester == requester && f.Addressee == addressee) ||
			(f.Requester == addressee && f.Addressee == requester)
		if !same {
			continue
		}
		if f.Status == "accepted" || f.Requester == requester {
			return f.Status, nil
		}
		f.Status = "accepted"
		f.Since = time.Now().UTC().Truncate(time.Second)
		return "accepted", nil
	}
	s.friends = append(s.friends, &contractFriend{
		Requester: requester,
		Addressee: addressee,
		Status:    "pending",
		Since:     time.Now().UTC().Truncate(time.Second),
	})
	return "pending", nil
}

func (s *contractAdminStore) FriendAccept(namespace, requester string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.friends {
		if f.Addressee == namespace && f.Requester == requester && f.Status == "pending" {
			f.Status = "accepted"
			f.Since = time.Now().UTC().Truncate(time.Second)
			return nil
		}
	}
	return relay.ErrNoSuchFriend
}

func (s *contractAdminStore) FriendDecline(namespace, requester string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.friends {
		if f.Addressee == namespace && f.Requester == requester && f.Status == "pending" {
			s.friends = append(s.friends[:i], s.friends[i+1:]...)
			return nil
		}
	}
	return relay.ErrNoSuchFriend
}

func (s *contractAdminStore) FriendRemove(namespace, other string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	for i, f := range s.friends {
		if (f.Requester == namespace && f.Addressee == other) || (f.Requester == other && f.Addressee == namespace) {
			s.friends = append(s.friends[:i], s.friends[i+1:]...)
			removed = true
			break
		}
	}
	if !removed {
		return relay.ErrNoSuchFriend
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, a := range s.acls {
		if a.RevokedAt == nil && ((a.Owner == namespace && a.Grantee == other) || (a.Owner == other && a.Grantee == namespace)) {
			a.RevokedAt = &now
		}
	}
	return nil
}

func (s *contractAdminStore) ListFriends(namespace string) ([]relay.Friend, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []relay.Friend{}
	for _, f := range s.friends {
		switch {
		case f.Requester == namespace:
			dir := "outgoing"
			if f.Status == "accepted" {
				dir = ""
			}
			out = append(out, relay.Friend{Namespace: f.Addressee, Status: f.Status, Direction: dir, Since: f.Since})
		case f.Addressee == namespace:
			dir := "incoming"
			if f.Status == "accepted" {
				dir = ""
			}
			out = append(out, relay.Friend{Namespace: f.Requester, Status: f.Status, Direction: dir, Since: f.Since})
		}
	}
	return out, nil
}

func (s *contractAdminStore) isFriendLocked(a, b string) bool {
	if a == b {
		return false
	}
	for _, f := range s.friends {
		if f.Status == "accepted" && ((f.Requester == a && f.Addressee == b) || (f.Requester == b && f.Addressee == a)) {
			return true
		}
	}
	return false
}

func (s *contractAdminStore) IsFriend(a, b string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isFriendLocked(a, b), nil
}

func (s *contractAdminStore) RemoveDevice(namespace, device string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.devices, namespace+"/"+device)
	now := time.Now().UTC().Truncate(time.Second)
	for _, a := range s.acls {
		if a.Owner == namespace && a.Device == device && a.RevokedAt == nil {
			a.RevokedAt = &now
		}
	}
	return nil
}

func (s *contractAdminStore) ListACL(namespace string) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for i := len(s.acls) - 1; i >= 0; i-- {
		a := s.acls[i]
		if a.Owner != namespace || a.RevokedAt != nil {
			continue
		}
		out = append(out, map[string]any{
			"id":         a.ID,
			"device":     a.Device,
			"grantee":    a.Grantee,
			"perms":      relay.SharedGrant,
			"manage":     a.Manage,
			"created_at": a.CreatedAt,
		})
	}
	return out, nil
}

func (s *contractAdminStore) ListReceivedACL(namespace string) ([]relay.ReceivedShare, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []relay.ReceivedShare{}
	for _, a := range s.acls {
		if a.Grantee == namespace && a.RevokedAt == nil {
			out = append(out, relay.ReceivedShare{Device: a.Device, Owner: a.Owner, Perms: relay.SharedGrant, Manage: a.Manage})
		}
	}
	return out, nil
}

func (s *contractAdminStore) AddACL(namespace, device, grantee string, manage bool) error {
	_, err := s.GrantACL(namespace, device, grantee, manage)
	return err
}

func (s *contractAdminStore) GrantACL(namespace, device, grantee string, manage bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isFriendLocked(namespace, grantee) {
		return 0, relay.ErrNotFriends
	}
	s.nextACLID++
	s.acls = append(s.acls, &contractACL{
		ID:        s.nextACLID,
		Owner:     namespace,
		Device:    device,
		Grantee:   grantee,
		Manage:    manage,
		CreatedAt: time.Now().UTC().Truncate(time.Second),
	})
	return s.nextACLID, nil
}

func (s *contractAdminStore) SetACLManage(namespace, device, grantee string, manage bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, a := range s.acls {
		if a.Owner == namespace && a.Device == device && a.Grantee == grantee && a.RevokedAt == nil {
			a.Manage = manage
			changed = true
		}
	}
	return changed, nil
}

func (s *contractAdminStore) RevokeACL(namespace string, id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Second)
	for _, a := range s.acls {
		if a.Owner == namespace && a.ID == id && a.RevokedAt == nil {
			a.RevokedAt = &now
		}
	}
	return nil
}

func (s *contractAdminStore) RevokeACLMatch(namespace string, id int, device, grantee string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Second)
	changed := false
	for _, a := range s.acls {
		if a.Owner != namespace || a.RevokedAt != nil {
			continue
		}
		if (id != 0 && a.ID == id) || (id == 0 && a.Device == device && a.Grantee == grantee) {
			a.RevokedAt = &now
			changed = true
		}
	}
	return changed, nil
}

func (s *contractAdminStore) ListAudit(namespace string) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.audits[namespace]
	out := make([]map[string]any, len(src))
	copy(out, src)
	return out, nil
}

func (s *contractAdminStore) RoleForNamespace(namespace string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.users[namespace], nil
}

// --- relay.DeviceAliasStore ---

func (s *contractAdminStore) SetDeviceAlias(namespace, device, alias string) (relay.DeviceAlias, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[namespace+"/"+device]
	if !ok {
		return relay.DeviceAlias{}, relay.ErrDeviceNotFound
	}
	if alias != "" {
		for _, other := range s.devices {
			if other.Owner != namespace || other.Name == device {
				continue
			}
			if strings.EqualFold(other.Name, alias) {
				return relay.DeviceAlias{}, relay.ErrAliasShadowsDevice
			}
			if other.Alias != "" && strings.EqualFold(other.Alias, alias) {
				return relay.DeviceAlias{}, relay.ErrAliasTaken
			}
		}
	}
	d.Alias = alias
	return relay.DeviceAlias{Name: d.Name, Alias: d.Alias}, nil
}

func (s *contractAdminStore) ResolveDeviceTarget(namespace, target string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.devices[namespace+"/"+target]; ok {
		return target, true
	}
	for _, d := range s.devices {
		if d.Owner == namespace && d.Alias != "" && strings.EqualFold(d.Alias, target) {
			return d.Name, true
		}
	}
	return "", false
}

func (s *contractAdminStore) ListDeviceAliases(namespace string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for _, d := range s.devices {
		if d.Owner == namespace {
			if d.Alias != "" {
				out[d.Name] = d.Alias
			} else {
				out[d.Name] = d.Name
			}
		}
	}
	return out, nil
}

// --- relay.NotifyStore ---

func (s *contractAdminStore) GetNotifyWebhook(namespace string) (relay.NotifyWebhook, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, ok := s.webhooks[namespace]
	if !ok {
		return relay.NotifyWebhook{Namespace: namespace, Format: "json", OnApproval: true, OnLifecycle: true, OnSecurity: true, ExecFailuresOnly: true}, false, nil
	}
	return cfg, true, nil
}

func (s *contractAdminStore) UpsertNotifyWebhook(cfg relay.NotifyWebhook) (relay.NotifyWebhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	s.webhooks[cfg.Namespace] = cfg
	return cfg, nil
}

func (s *contractAdminStore) DeleteNotifyWebhook(namespace string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.webhooks, namespace)
	return nil
}

func (s *contractAdminStore) GetDeviceNotify(namespace, device string) (relay.DeviceNotify, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, ok := s.deviceNotify[namespace+"/"+device]
	if !ok {
		return relay.DeviceNotify{Namespace: namespace, Device: device}, false, nil
	}
	return cfg, true, nil
}

func (s *contractAdminStore) UpsertDeviceNotify(cfg relay.DeviceNotify) (relay.DeviceNotify, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg.UpdatedAt = time.Now().UTC().Truncate(time.Second)
	s.deviceNotify[cfg.Namespace+"/"+cfg.Device] = cfg
	return cfg, nil
}

func (s *contractAdminStore) GetNotifyHealth(namespace, device string) (relay.NotifyHealth, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.notifyHealth[namespace+"/"+device]
	return h, ok, nil
}

func (s *contractAdminStore) RecordNotifyHealth(h relay.NotifyHealth) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notifyHealth[h.Namespace+"/"+h.Device] = h
	return nil
}

// --- delegation.Store ---

func (s *contractAdminStore) CreateDelegation(_ context.Context, in delegation.NewRequest) (delegation.Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req := delegation.Request{
		ID:                    in.ID,
		Label:                 in.Label,
		ControllerFingerprint: in.ControllerFingerprint,
		Status:                "pending",
		CreatedAt:             time.Now().UTC().Truncate(time.Second),
		RequestExpiresAt:      in.RequestExpiresAt,
	}
	s.delegations[req.ID] = req
	return req, nil
}

func (s *contractAdminStore) GetDelegation(_ context.Context, id string) (delegation.Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.delegations[id]
	if !ok {
		return delegation.Request{}, delegation.ErrNotFound
	}
	return req, nil
}

func (s *contractAdminStore) GetDelegationByTicket(context.Context, string, string) (delegation.Request, error) {
	return delegation.Request{}, delegation.ErrNotFound
}

func (s *contractAdminStore) ApproveDelegation(_ context.Context, in delegation.Approval) (delegation.Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.delegations[in.RequestID]
	if !ok {
		return delegation.Request{}, delegation.ErrNotFound
	}
	if req.Status != "pending" {
		return delegation.Request{}, delegation.ErrConflict
	}
	if req.ControllerFingerprint != in.ControllerFingerprint {
		return delegation.Request{}, delegation.ErrConflict
	}
	now := time.Now().UTC().Truncate(time.Second)
	exp := now.Add(time.Duration(in.Minutes) * time.Minute)
	devs := make([]delegation.Device, 0, len(in.Devices))
	for _, devID := range in.Devices {
		devs = append(devs, delegation.Device{
			Namespace:   in.Namespace,
			ID:          devID,
			Fingerprint: in.DeviceFingerprints[devID],
		})
	}
	req.Status = "approved"
	req.Namespace = in.Namespace
	req.DecidedAt = &now
	req.ExpiresAt = &exp
	req.Devices = devs
	s.delegations[in.RequestID] = req
	return req, nil
}

func (s *contractAdminStore) RejectDelegation(_ context.Context, id, ns string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.delegations[id]
	if !ok {
		return delegation.ErrNotFound
	}
	if req.Status != "pending" {
		return delegation.ErrConflict
	}
	now := time.Now().UTC().Truncate(time.Second)
	req.Status = "rejected"
	req.Namespace = ns
	req.DecidedAt = &now
	s.delegations[id] = req
	return nil
}

func (s *contractAdminStore) ResolveAccess(string) (delegation.Access, bool) {
	return delegation.Access{}, false
}

// --- test harness wiring real portal.Server -> real relay.Relay via httptest.NewServer ---

type portalRelayFixture struct {
	store     *contractAdminStore
	relay     *relay.Relay
	relaySrv  *httptest.Server
	portal    *Server
	portalSrv *httptest.Server
	portalID  *transport.Identity
	relayLogs *serverlog.Buffer
	portalLog *serverlog.Buffer
	forgotPin chan string
}

func newContractIdentity(t *testing.T) *transport.Identity {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &transport.Identity{Fingerprint: transport.Fingerprint(pub)}
}

func newPortalRelayFixture(t *testing.T, oauthMode bool) *portalRelayFixture {
	t.Helper()
	store := newContractAdminStore()
	r := relay.New(relay.EnvTokenStore("wanctl_seed_token_000000000000000000000000000000000001:alice"))
	r.SetAdmin(store)
	r.SetAdminSecret(contractAdminSecret)
	r.SetPortalNS("portal")

	relayLogs := serverlog.New(32, 8192)
	r.SetLogBuffer(relayLogs)

	forgotPin := make(chan string, 8)
	r.SetPinForgetter(func(ns, device string) {
		forgotPin <- ns + "/" + device
	})

	relaySrv := httptest.NewServer(r.Handler())
	t.Cleanup(relaySrv.Close)

	portalID := newContractIdentity(t)
	cfg := Config{
		RelayAdminURL: relaySrv.URL,
		RelayDialURL:  strings.Replace(relaySrv.URL, "http://", "ws://", 1),
		AdminSecret:   contractAdminSecret,
		Identity:      portalID,
		Transport:     "http",
		UserHeader:    "X-User",
	}
	if oauthMode {
		cfg.UserHeader = ""
		cfg.GitHubClientID = "contract-gh-client"
		cfg.GitHubClientSecret = "contract-gh-secret"
		cfg.SessionSecret = "wanctl_contract_session_secret_0123456789abcdef"
	}
	s := New(cfg)
	portalLogs := serverlog.New(32, 8192)
	s.SetLogBuffer(portalLogs)

	portalSrv := httptest.NewServer(s.Handler())
	t.Cleanup(portalSrv.Close)
	s.publicOrigin = portalSrv.URL

	return &portalRelayFixture{
		store:     store,
		relay:     r,
		relaySrv:  relaySrv,
		portal:    s,
		portalSrv: portalSrv,
		portalID:  portalID,
		relayLogs: relayLogs,
		portalLog: portalLogs,
		forgotPin: forgotPin,
	}
}

func (f *portalRelayFixture) oauthCookie(t *testing.T, subject, login, name string) *http.Cookie {
	t.Helper()
	val, err := f.portal.encodeSession(&principal{
		Provider: providerGitHub,
		Subject:  subject,
		Login:    login,
		Name:     name,
		Issued:   time.Now().Unix(),
		Expires:  time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: sessionCookieName, Value: val}
}

func (f *portalRelayFixture) doPortal(t *testing.T, method, path string, body any, userHeader string, sess *http.Cookie) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			rdr = strings.NewReader(v)
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		}
	}
	req, err := http.NewRequest(method, f.portalSrv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if userHeader != "" {
		req.Header.Set("X-User", userHeader)
	}
	if sess != nil {
		req.AddCookie(sess)
	}
	if method == http.MethodPost {
		csrf := newCSRFToken()
		req.Header.Set("Origin", f.portalSrv.URL)
		req.Header.Set(csrfHeaderName, csrf)
		req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, raw
}

func TestPortalRelayContract_AdminSecretAuth(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})

	// Direct call to real relay /admin/* without X-Admin-Secret must be 403.
	resp, body := func() (*http.Response, []byte) {
		r, err := http.Get(f.relaySrv.URL + "/admin/devices?namespace=alice")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r, b
	}()
	if resp.StatusCode != http.StatusForbidden || strings.TrimSpace(string(body)) != "forbidden" {
		t.Fatalf("direct relay /admin/devices without secret = %d %q, want 403 forbidden", resp.StatusCode, string(body))
	}

	// Portal misconfigured with a wrong AdminSecret hitting the real relay must fail closed.
	badPortal := New(Config{
		RelayAdminURL: f.relaySrv.URL,
		AdminSecret:   "wanctl_wrong_admin_secret_00000000000000000000",
		UserHeader:    "X-User",
	})
	badSrv := httptest.NewServer(badPortal.Handler())
	defer badSrv.Close()

	req, _ := http.NewRequest(http.MethodGet, badSrv.URL+"/api/me", nil)
	req.Header.Set("X-User", "alice@example.com")
	meResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	meResp.Body.Close()
	if meResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("portal with wrong admin secret /api/me = %d, want 502", meResp.StatusCode)
	}

	// Portal /admin/logs requires matching X-Admin-Secret; wrong secret is 403.
	logReq, _ := http.NewRequest(http.MethodGet, f.portalSrv.URL+"/admin/logs?service=relay", nil)
	logReq.Header.Set("X-Admin-Secret", "wrong-secret")
	logResp, err := http.DefaultClient.Do(logReq)
	if err != nil {
		t.Fatal(err)
	}
	logResp.Body.Close()
	if logResp.StatusCode != http.StatusForbidden {
		t.Fatalf("portal /admin/logs with wrong secret = %d, want 403", logResp.StatusCode)
	}
}

func TestPortalRelayContract_ResolveUserAndMe(t *testing.T) {
	f := newPortalRelayFixture(t, true)
	f.store.seedUser("github", "101", contractIdentity{Namespace: "alice", Role: "admin", Email: "alice@example.com", Confirmed: true})
	f.store.seedUser("github", "102", contractIdentity{Namespace: "pending-user", Pending: true})
	f.store.seedUser("github", "103", contractIdentity{Namespace: "disabled-user", Disabled: true})
	f.store.seedUser("github", "104", contractIdentity{Namespace: "alice", Conflict: true})

	// Admitted admin resolves cleanly with exact /api/me JSON schema.
	resp, raw := f.doPortal(t, http.MethodGet, "/api/me", nil, "", f.oauthCookie(t, "101", "alice", "Alice A"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/me admitted = %d %s", resp.StatusCode, raw)
	}
	var me map[string]any
	if err := json.Unmarshal(raw, &me); err != nil {
		t.Fatalf("decode /api/me: %v", err)
	}
	if me["namespace"] != "alice" || me["role"] != "admin" || me["provider"] != "github" ||
		me["login"] != "alice" || me["name"] != "Alice A" ||
		me["avatar_url"] != "https://avatars.githubusercontent.com/u/101?s=96" {
		t.Fatalf("unexpected /api/me payload: %#v", me)
	}

	// Pending invite: exact 403 "pending-invite" contract across relay -> portal.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/me", nil, "", f.oauthCookie(t, "102", "bob", "Bob"))
	if resp.StatusCode != http.StatusForbidden || strings.TrimSpace(string(raw)) != pendingInviteBody {
		t.Fatalf("pending /api/me = %d %q, want 403 %q", resp.StatusCode, string(raw), pendingInviteBody)
	}

	// Disabled account: exact 403 "account-disabled" contract across relay -> portal.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/me", nil, "", f.oauthCookie(t, "103", "charlie", "Charlie"))
	if resp.StatusCode != http.StatusForbidden || strings.TrimSpace(string(raw)) != accountDisabledBody {
		t.Fatalf("disabled /api/me = %d %q, want 403 %q", resp.StatusCode, string(raw), accountDisabledBody)
	}

	// Namespace conflict: relay 409 propagates as portal 409.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/me", nil, "", f.oauthCookie(t, "104", "alice-dup", "Dup"))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "already owned") {
		t.Fatalf("conflict /api/me = %d %q, want 409 with conflict detail", resp.StatusCode, string(raw))
	}
}

func TestPortalRelayContract_TokensLifecycle(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})

	// Issue a token via portal POST /api/tokens -> real relay POST /admin/tokens/issue.
	resp, raw := f.doPortal(t, http.MethodPost, "/api/tokens", map[string]any{"label": "ci-box", "days": 30}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/tokens = %d %s", resp.StatusCode, raw)
	}
	var issued struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &issued); err != nil || !strings.HasPrefix(issued.Token, "wanctl_") {
		t.Fatalf("issued token payload = %s", raw)
	}

	// List tokens via portal GET /api/tokens -> real relay GET /admin/tokens.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/tokens", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tokens = %d %s", resp.StatusCode, raw)
	}
	var listed struct {
		Tokens []struct {
			ID        int        `json:"id"`
			Label     string     `json:"label"`
			Kind      string     `json:"kind"`
			RevokedAt *time.Time `json:"revoked_at"`
			ExpiresAt *time.Time `json:"expires_at"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("decode GET /api/tokens: %v", err)
	}
	if len(listed.Tokens) != 1 || listed.Tokens[0].Label != "ci-box" || listed.Tokens[0].Kind != "access" ||
		listed.Tokens[0].RevokedAt != nil || listed.Tokens[0].ExpiresAt == nil {
		t.Fatalf("unexpected token list: %+v", listed.Tokens)
	}
	tokenID := listed.Tokens[0].ID

	// Revoke token via portal POST /api/tokens/revoke -> real relay POST /admin/tokens/revoke.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/tokens/revoke", map[string]any{"id": tokenID}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/tokens/revoke = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodGet, "/api/tokens", nil, "alice@example.com", nil)
	if err := json.Unmarshal(raw, &listed); err != nil || len(listed.Tokens) != 1 || listed.Tokens[0].RevokedAt == nil {
		t.Fatalf("token not revoked after revoke: %d %s", resp.StatusCode, raw)
	}
}

func TestPortalRelayContract_DevicesAliasAndRemove(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})
	f.store.seedUser("header", "bob@example.com", contractIdentity{Namespace: "bob", Role: "user", Confirmed: true})
	fp1 := transport.Fingerprint([]byte("contract-device-1"))
	fp2 := transport.Fingerprint([]byte("contract-device-2"))
	f.store.seedDevice(contractDevice{Owner: "alice", Name: "devbox", Fingerprint: fp1, WanctlVersion: "v0.30.0"})
	f.store.seedDevice(contractDevice{Owner: "alice", Name: "gpu-rig", Alias: "taken-alias", Fingerprint: fp2, WanctlVersion: "v0.30.0"})

	// GET /api/devices -> real relay GET /admin/devices.
	resp, raw := f.doPortal(t, http.MethodGet, "/api/devices", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/devices = %d %s", resp.StatusCode, raw)
	}
	var devs struct {
		Devices []map[string]any `json:"devices"`
	}
	if err := json.Unmarshal(raw, &devs); err != nil || len(devs.Devices) != 2 {
		t.Fatalf("GET /api/devices = %s", raw)
	}
	if _, hasOnline := devs.Devices[0]["online"]; !hasOnline {
		t.Fatalf("relay /admin/devices omitted online field: %+v", devs.Devices[0])
	}

	// Valid alias update via POST /api/devices/alias -> POST /admin/devices/alias.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/devices/alias", map[string]string{"device": "devbox", "alias": "office-pc"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/devices/alias = %d %s", resp.StatusCode, raw)
	}
	var aliasOut relay.DeviceAlias
	if err := json.Unmarshal(raw, &aliasOut); err != nil || aliasOut.Name != "devbox" || aliasOut.Alias != "office-pc" {
		t.Fatalf("alias response = %s", raw)
	}

	// Invalid alias (contains '/') -> relay returns 400 exact token "alias_invalid".
	resp, raw = f.doPortal(t, http.MethodPost, "/api/devices/alias", map[string]string{"device": "devbox", "alias": "bad/name"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusBadRequest || strings.TrimSpace(string(raw)) != relay.ErrAliasInvalid.Error() {
		t.Fatalf("invalid alias = %d %q, want 400 %q", resp.StatusCode, string(raw), relay.ErrAliasInvalid.Error())
	}

	// Taken alias -> relay returns 409 exact token "alias_taken".
	resp, raw = f.doPortal(t, http.MethodPost, "/api/devices/alias", map[string]string{"device": "devbox", "alias": "taken-alias"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusConflict || strings.TrimSpace(string(raw)) != relay.ErrAliasTaken.Error() {
		t.Fatalf("taken alias = %d %q, want 409 %q", resp.StatusCode, string(raw), relay.ErrAliasTaken.Error())
	}

	// Remove owned device via POST /api/devices/remove -> POST /admin/devices/remove.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/devices/remove", map[string]string{"device": "devbox"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/devices/remove = %d %s", resp.StatusCode, raw)
	}
	select {
	case forgot := <-f.forgotPin:
		if forgot != "alice/devbox" {
			t.Fatalf("forgotPin = %q, want alice/devbox", forgot)
		}
	case <-time.After(time.Second):
		t.Fatal("relay SetPinForgetter hook was not invoked on device remove")
	}

	// Subsequent GET /api/devices must not contain removed device.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/devices", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), `"devbox"`) {
		t.Fatalf("removed device still present: %d %s", resp.StatusCode, raw)
	}
}

func TestPortalRelayContract_EnrollMintAndExchange(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})

	resp, raw := f.doPortal(t, http.MethodGet, "/enroll", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /enroll = %d %s", resp.StatusCode, raw)
	}
	code := extractByAttr(t, string(raw), "id", "acode")
	if len(code) != 9 || code[4] != '-' {
		t.Fatalf("minted enroll code = %q, want XXXX-XXXX", code)
	}

	// Redeem code directly against the real relay's public POST /enroll/exchange.
	exResp, err := http.Post(f.relaySrv.URL+"/enroll/exchange", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer exResp.Body.Close()
	if exResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(exResp.Body)
		t.Fatalf("POST /enroll/exchange = %d %s", exResp.StatusCode, b)
	}
	var ex struct {
		Token     string `json:"token"`
		Namespace string `json:"namespace"`
		PortalFP  string `json:"portal_fp"`
	}
	if err := json.NewDecoder(exResp.Body).Decode(&ex); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ex.Token, "wanctl_") || ex.Namespace != "alice" || ex.PortalFP != f.portalID.Fingerprint {
		t.Fatalf("exchange payload = %+v, want token+alice+%s", ex, f.portalID.Fingerprint)
	}

	// Single-use contract: second redemption must fail with 401.
	exResp2, err := http.Post(f.relaySrv.URL+"/enroll/exchange", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	exResp2.Body.Close()
	if exResp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replay /enroll/exchange = %d, want 401", exResp2.StatusCode)
	}
}

func TestPortalRelayContract_FriendsAndACL(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})
	f.store.seedUser("header", "bob@example.com", contractIdentity{Namespace: "bob", Role: "user", Confirmed: true})
	f.store.seedDevice(contractDevice{Owner: "alice", Name: "devbox", Fingerprint: transport.Fingerprint([]byte("devbox-fp"))})

	// User lookup exact match: 200 {"namespace":"bob"} when found, 404 "no-such-user" when absent.
	resp, raw := f.doPortal(t, http.MethodGet, "/api/users/lookup?namespace=bob", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(raw)) != `{"namespace":"bob"}` {
		t.Fatalf("lookup bob = %d %s, want 200 {\"namespace\":\"bob\"}", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodGet, "/api/users/lookup?namespace=ghost", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusNotFound || strings.TrimSpace(string(raw)) != relay.ErrNoSuchUser.Error() {
		t.Fatalf("lookup ghost = %d %q, want 404 %q", resp.StatusCode, string(raw), relay.ErrNoSuchUser.Error())
	}

	// Sharing before friendship must fail with 403 exact error token "not-friends".
	resp, raw = f.doPortal(t, http.MethodPost, "/api/acl", map[string]any{"device": "devbox", "grantee": "bob", "manage": false}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusForbidden || strings.TrimSpace(string(raw)) != relay.ErrNotFriends.Error() {
		t.Fatalf("ACL before friendship = %d %q, want 403 %q", resp.StatusCode, string(raw), relay.ErrNotFriends.Error())
	}

	// Request unknown user -> 404 "no-such-user".
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/request", map[string]string{"namespace": "ghost"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusNotFound || strings.TrimSpace(string(raw)) != relay.ErrNoSuchUser.Error() {
		t.Fatalf("friend request unknown = %d %q, want 404 %q", resp.StatusCode, string(raw), relay.ErrNoSuchUser.Error())
	}

	// Alice requests Bob -> 200 {"status":"pending"}.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/request", map[string]string{"namespace": "bob"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"status":"pending"`) {
		t.Fatalf("friend request bob = %d %s", resp.StatusCode, raw)
	}

	// Bob lists friends and sees incoming pending request from alice.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/friends", nil, "bob@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"namespace":"alice"`) || !strings.Contains(string(raw), `"direction":"incoming"`) {
		t.Fatalf("bob GET /api/friends = %d %s", resp.StatusCode, raw)
	}

	// Bob accepts Alice.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/accept", map[string]string{"namespace": "alice"}, "bob@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("friend accept = %d %s", resp.StatusCode, raw)
	}

	// Alice's /api/namespaces now lists accepted friend bob.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/namespaces", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"bob"`) {
		t.Fatalf("GET /api/namespaces = %d %s", resp.StatusCode, raw)
	}

	// Alice grants ACL to bob with manage=false.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/acl", map[string]any{"device": "devbox", "grantee": "bob", "manage": false}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/acl = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodGet, "/api/acl", nil, "alice@example.com", nil)
	var aclList struct {
		ACL []struct {
			ID      int    `json:"id"`
			Device  string `json:"device"`
			Grantee string `json:"grantee"`
			Perms   string `json:"perms"`
			Manage  bool   `json:"manage"`
		} `json:"acl"`
	}
	if err := json.Unmarshal(raw, &aclList); err != nil || len(aclList.ACL) != 1 ||
		aclList.ACL[0].Device != "devbox" || aclList.ACL[0].Grantee != "bob" ||
		aclList.ACL[0].Perms != relay.SharedGrant || aclList.ACL[0].Manage {
		t.Fatalf("GET /api/acl = %d %s", resp.StatusCode, raw)
	}
	aclID := aclList.ACL[0].ID

	// Toggle manage switch via POST /api/acl/manage -> POST /admin/acl/manage.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/acl/manage", map[string]any{"device": "devbox", "grantee": "bob", "manage": true}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"manage":true`) {
		t.Fatalf("POST /api/acl/manage = %d %s", resp.StatusCode, raw)
	}

	// Toggle manage on missing grant -> 404.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/acl/manage", map[string]any{"device": "devbox", "grantee": "nobody", "manage": true}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /api/acl/manage missing = %d %s, want 404", resp.StatusCode, raw)
	}

	// Revoke ACL -> disappears from GET /api/acl.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/acl/revoke", map[string]any{"id": aclID}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/acl/revoke = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodGet, "/api/acl", nil, "alice@example.com", nil)
	if err := json.Unmarshal(raw, &aclList); err != nil || len(aclList.ACL) != 0 {
		t.Fatalf("ACL not empty after revoke: %s", raw)
	}

	// Remove friend -> 200; removing again -> 404 "no-such-friend".
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/remove", map[string]string{"namespace": "bob"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("friend remove = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/remove", map[string]string{"namespace": "bob"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusNotFound || strings.TrimSpace(string(raw)) != relay.ErrNoSuchFriend.Error() {
		t.Fatalf("duplicate friend remove = %d %q, want 404 %q", resp.StatusCode, string(raw), relay.ErrNoSuchFriend.Error())
	}

	// Re-request and decline via POST /api/friends/decline -> POST /admin/friends/decline.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/request", map[string]string{"namespace": "bob"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-request bob = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/decline", map[string]string{"namespace": "alice"}, "bob@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("friend decline = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodPost, "/api/friends/decline", map[string]string{"namespace": "alice"}, "bob@example.com", nil)
	if resp.StatusCode != http.StatusNotFound || strings.TrimSpace(string(raw)) != relay.ErrNoSuchFriend.Error() {
		t.Fatalf("duplicate friend decline = %d %q, want 404 %q", resp.StatusCode, string(raw), relay.ErrNoSuchFriend.Error())
	}
}

func TestPortalRelayContract_InvitesAndAccessRequests(t *testing.T) {
	f := newPortalRelayFixture(t, true)
	f.store.seedUser("github", "101", contractIdentity{Namespace: "alice", Role: "admin", Email: "alice@example.com", Confirmed: true})
	f.store.seedUser("github", "102", contractIdentity{Namespace: "bob", Role: "user", Email: "bob@example.com", Confirmed: true})
	f.store.seedUser("github", "201", contractIdentity{Namespace: "carol", Pending: true})

	adminSess := f.oauthCookie(t, "101", "alice", "Alice")
	userSess := f.oauthCookie(t, "102", "bob", "Bob")
	pendingSess := f.oauthCookie(t, "201", "carol", "Carol")

	// Non-admin user cannot manage invites or read access-request queue.
	resp, _ := f.doPortal(t, http.MethodGet, "/api/invites", nil, "", userSess)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin GET /api/invites = %d, want 403", resp.StatusCode)
	}
	resp, _ = f.doPortal(t, http.MethodGet, "/api/access-requests", nil, "", userSess)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin GET /api/access-requests = %d, want 403", resp.StatusCode)
	}

	// Admin creates, lists, and revokes an invite through real relay /admin/invites*.
	resp, raw := f.doPortal(t, http.MethodPost, "/api/invites", map[string]string{"github_login": "monalisa"}, "", adminSess)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/invites = %d %s", resp.StatusCode, raw)
	}
	var createdInv struct {
		ID          int    `json:"id"`
		GitHubLogin string `json:"github_login"`
	}
	if err := json.Unmarshal(raw, &createdInv); err != nil || createdInv.ID <= 0 || createdInv.GitHubLogin != "monalisa" {
		t.Fatalf("create invite body = %s", raw)
	}
	resp, raw = f.doPortal(t, http.MethodGet, "/api/invites", nil, "", adminSess)
	var invites []relay.Invite
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &invites) != nil || len(invites) != 1 {
		t.Fatalf("GET /api/invites = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodPost, "/api/invites/revoke", map[string]int{"id": createdInv.ID}, "", adminSess)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/invites/revoke = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodPost, "/api/invites/revoke", map[string]int{"id": 9999}, "", adminSess)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoke missing invite = %d %s, want 404", resp.StatusCode, raw)
	}

	// Pending applicant files an access request via POST /auth/request-access -> POST /admin/access-requests.
	resp, raw = f.doPortal(t, http.MethodPost, "/auth/request-access", map[string]string{"note": "hello from carol"}, "", pendingSess)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth/request-access = %d %s", resp.StatusCode, raw)
	}
	var accessReq relay.AccessRequest
	if err := json.Unmarshal(raw, &accessReq); err != nil || accessReq.ID <= 0 || accessReq.Login != "carol" || accessReq.Status != "pending" {
		t.Fatalf("access request response = %s", raw)
	}
	// Duplicate open request returns 409 "request-open".
	resp, raw = f.doPortal(t, http.MethodPost, "/auth/request-access", map[string]string{"note": "again"}, "", pendingSess)
	if resp.StatusCode != http.StatusConflict || strings.TrimSpace(string(raw)) != relay.ErrAccessRequestOpen.Error() {
		t.Fatalf("duplicate access request = %d %q, want 409 %q", resp.StatusCode, string(raw), relay.ErrAccessRequestOpen.Error())
	}

	// Admin reads queue and approves it via /api/access-requests and /api/access-requests/decide.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/access-requests", nil, "", adminSess)
	var queue struct {
		Requests []relay.AccessRequest `json:"requests"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &queue) != nil || len(queue.Requests) != 1 {
		t.Fatalf("GET /api/access-requests = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodPost, "/api/access-requests/decide", map[string]any{"id": accessReq.ID, "decision": "approved"}, "", adminSess)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/access-requests/decide = %d %s", resp.StatusCode, raw)
	}
	var decided relay.AccessRequest
	if err := json.Unmarshal(raw, &decided); err != nil || decided.Status != "approved" || decided.DecidedBy != "alice" {
		t.Fatalf("decided access request = %s", raw)
	}
	// Deciding again on non-pending request -> 404 "not-found".
	resp, raw = f.doPortal(t, http.MethodPost, "/api/access-requests/decide", map[string]any{"id": accessReq.ID, "decision": "declined"}, "", adminSess)
	if resp.StatusCode != http.StatusNotFound || strings.TrimSpace(string(raw)) != "not-found" {
		t.Fatalf("re-decide access request = %d %q, want 404 not-found", resp.StatusCode, string(raw))
	}
}

func TestPortalRelayContract_Delegations(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})
	f.store.seedUser("header", "bob@example.com", contractIdentity{Namespace: "bob", Role: "user", Confirmed: true})
	devFP := transport.Fingerprint([]byte("delegation-owned-device"))
	ctlFP := transport.Fingerprint([]byte("delegation-controller-fp"))
	f.store.seedDevice(contractDevice{Owner: "alice", Name: "workstation", Fingerprint: devFP})

	const reqApproveID = "req_contract_approve_01"
	const reqRejectID = "req_contract_reject_02"
	f.store.seedDelegation(delegation.Request{
		ID:                    reqApproveID,
		Label:                 "web-ai-session",
		ControllerFingerprint: ctlFP,
		Status:                "pending",
		CreatedAt:             time.Now().UTC(),
		RequestExpiresAt:      time.Now().UTC().Add(10 * time.Minute),
	})
	f.store.seedDelegation(delegation.Request{
		ID:                    reqRejectID,
		Label:                 "web-ai-reject",
		ControllerFingerprint: ctlFP,
		Status:                "pending",
		CreatedAt:             time.Now().UTC(),
		RequestExpiresAt:      time.Now().UTC().Add(10 * time.Minute),
	})

	// GET /api/delegations/request -> real relay GET /admin/delegations/request.
	resp, raw := f.doPortal(t, http.MethodGet, "/api/delegations/request?id="+reqApproveID, nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/delegations/request = %d %s", resp.StatusCode, raw)
	}
	var gotReq delegation.Request
	if err := json.Unmarshal(raw, &gotReq); err != nil || gotReq.ID != reqApproveID || gotReq.Status != "pending" {
		t.Fatalf("delegation request = %s", raw)
	}

	// Missing delegation request -> 404.
	resp, _ = f.doPortal(t, http.MethodGet, "/api/delegations/request?id=req_missing_9999", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing delegation = %d, want 404", resp.StatusCode)
	}

	// Approve delegation via POST /api/delegations/approve -> POST /admin/delegations/approve.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/delegations/approve", map[string]any{
		"request_id":             reqApproveID,
		"devices":                []string{"workstation"},
		"minutes":                30,
		"confirmed":              true,
		"controller_fingerprint": ctlFP,
		"device_fingerprints":    map[string]string{"workstation": devFP},
	}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/delegations/approve = %d %s", resp.StatusCode, raw)
	}
	var approved delegation.Request
	if err := json.Unmarshal(raw, &approved); err != nil || approved.Status != "approved" || approved.Namespace != "alice" || len(approved.Devices) != 1 {
		t.Fatalf("approved delegation = %s", raw)
	}

	// Another user (bob) must get 403 when reading alice's decided grant.
	resp, _ = f.doPortal(t, http.MethodGet, "/api/delegations/request?id="+reqApproveID, nil, "bob@example.com", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("other user reading decided delegation = %d, want 403", resp.StatusCode)
	}

	// Reject second request via POST /api/delegations/reject -> POST /admin/delegations/reject -> 204.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/delegations/reject", map[string]string{"request_id": reqRejectID}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /api/delegations/reject = %d %s, want 204", resp.StatusCode, raw)
	}
}

func TestPortalRelayContract_NotifyAuditAndLogs(t *testing.T) {
	f := newPortalRelayFixture(t, false)
	f.store.seedUser("header", "alice@example.com", contractIdentity{Namespace: "alice", Role: "user", Confirmed: true})
	f.store.seedDevice(contractDevice{Owner: "alice", Name: "devbox", Fingerprint: transport.Fingerprint([]byte("notify-dev"))})
	f.store.seedAudit("alice", "devbox", "dial")

	// Unconfigured webhook GET /api/notify + POST /api/notify/test conflict contract.
	resp, raw := f.doPortal(t, http.MethodGet, "/api/notify", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"configured":false`) {
		t.Fatalf("unconfigured GET /api/notify = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodPost, "/api/notify/test", map[string]any{}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(raw), "webhook is not configured") {
		t.Fatalf("unconfigured POST /api/notify/test = %d %s, want 409", resp.StatusCode, raw)
	}

	// Configure valid HTTPS webhook -> POST returns full URL, subsequent GET masks URL and hides secret.
	hookURL := "https://hooks.example.com/v1/ingest/wanctl_hook_path_9876"
	resp, raw = f.doPortal(t, http.MethodPost, "/api/notify", map[string]any{
		"url":    hookURL,
		"format": "json",
		"secret": "wanctl_webhook_signing_secret",
	}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"configured":true`) || !strings.Contains(string(raw), `"secret_set":true`) {
		t.Fatalf("POST /api/notify = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodGet, "/api/notify", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), "wanctl_hook_path_9876") ||
		strings.Contains(string(raw), "wanctl_webhook_signing_secret") || !strings.Contains(string(raw), `"url":"https://hooks.example.com/...9876"`) {
		t.Fatalf("masked GET /api/notify = %d %s", resp.StatusCode, raw)
	}

	// Non-HTTPS or loopback webhook URL is refused by real relay validation with 400.
	resp, _ = f.doPortal(t, http.MethodPost, "/api/notify", map[string]any{"url": "http://127.0.0.1/hook", "format": "json"}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid webhook URL = %d, want 400", resp.StatusCode)
	}

	// Per-device notify switch via /api/devices/notify -> /admin/devices/notify.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/devices/notify", map[string]any{"device": "devbox", "enabled": true}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"enabled":true`) {
		t.Fatalf("POST /api/devices/notify = %d %s", resp.StatusCode, raw)
	}
	resp, raw = f.doPortal(t, http.MethodGet, "/api/devices/notify?device=devbox", nil, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"enabled":true`) {
		t.Fatalf("GET /api/devices/notify = %d %s", resp.StatusCode, raw)
	}

	// Delete webhook.
	resp, raw = f.doPortal(t, http.MethodPost, "/api/notify", map[string]any{"delete": true}, "alice@example.com", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"configured":false`) {
		t.Fatalf("delete /api/notify = %d %s", resp.StatusCode, raw)
	}

	// Audit list via GET /api/audit -> GET /admin/audit.
	resp, raw = f.doPortal(t, http.MethodGet, "/api/audit", nil, "alice@example.com", nil)
	var auditOut struct {
		Audit []map[string]any `json:"audit"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &auditOut) != nil || len(auditOut.Audit) != 1 || auditOut.Audit[0]["event"] != "dial" {
		t.Fatalf("GET /api/audit = %d %s", resp.StatusCode, raw)
	}

	// Server logs via portal /admin/logs proxied to real relay /admin/logs, plus portal's own buffer.
	now := time.Now().UTC()
	f.relayLogs.AppendAt(now.Add(-2*time.Second), "relay: accepted token=wanctl_0123456789abcdef0123456789abcdef01234567")
	f.relayLogs.AppendAt(now.Add(-1*time.Second), "relay: contract-probe-line")
	f.portalLog.AppendAt(now.Add(-1*time.Second), "portal: contract-portal-line")

	fetchLogs := func(query string) serverlog.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, f.portalSrv.URL+"/admin/logs?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Admin-Secret", contractAdminSecret)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET /admin/logs?%s = %d %s", query, r.StatusCode, b)
		}
		var out serverlog.Response
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("decode serverlog response: %v (%s)", err, b)
		}
		return out
	}

	relayResp := fetchLogs("service=relay&since=1h")
	if relayResp.Service != "relay" || len(relayResp.Logs) != 2 {
		t.Fatalf("relay logs = %+v", relayResp)
	}
	joined := strings.Join(relayResp.Logs, "\n")
	if strings.Contains(joined, "wanctl_0123456789abcdef0123456789abcdef01234567") || !strings.Contains(joined, "contract-probe-line") {
		t.Fatalf("relay logs failed redaction or content check: %q", joined)
	}

	// Grep on a redacted secret must not match (redaction happens before grep).
	secretProbe := fetchLogs("service=relay&since=1h&grep=wanctl_0123456789abcdef0123456789abcdef01234567")
	if len(secretProbe.Logs) != 0 {
		t.Fatalf("grep matched a redacted secret: %+v", secretProbe.Logs)
	}

	portalResp := fetchLogs("service=portal&since=1h")
	if portalResp.Service != "portal" || len(portalResp.Logs) != 1 || !strings.Contains(portalResp.Logs[0], "contract-portal-line") {
		t.Fatalf("portal logs = %+v", portalResp)
	}
}
