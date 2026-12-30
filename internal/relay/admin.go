package relay

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"wanctl/internal/relay/httpkit"
	"wanctl/internal/serverlog"
)

// Admin endpoints let the portal manage tokens, ACLs, devices, and audit scoped
// to an SSO-authenticated namespace, gated by a shared secret header.

// SetAdminSecret enables /admin/* when secret is non-empty.
func (r *Relay) SetAdminSecret(secret string) { r.adminSecret = secret }

func (r *Relay) adminOK(req *http.Request) bool {
	return r.admin != nil && r.secretOK(req)
}

// secretOK checks only the shared admin secret (no Postgres backend needed).
func (r *Relay) secretOK(req *http.Request) bool {
	return httpkit.SecretOK(req, r.adminSecret)
}

func (r *Relay) registerAdmin(mux *http.ServeMux) {
	r.registerDelegationAdmin(mux)
	r.registerNodeAdmin(mux)
	mux.HandleFunc("/admin/resolve-user", r.adminResolveUser)
	mux.HandleFunc("/admin/invites", r.adminInvites)
	mux.HandleFunc("/admin/invites/revoke", r.adminInviteRevoke)
	mux.HandleFunc("/admin/users", r.adminUsers)
	mux.HandleFunc("/admin/users/lookup", r.adminUserLookup)
	mux.HandleFunc("/admin/users/disable", r.adminAccountDisable)
	mux.HandleFunc("/admin/friends", r.adminFriends)
	mux.HandleFunc("/admin/friends/request", r.adminFriendHandler("request"))
	mux.HandleFunc("/admin/friends/accept", r.adminFriendHandler("accept"))
	mux.HandleFunc("/admin/friends/decline", r.adminFriendHandler("decline"))
	mux.HandleFunc("/admin/friends/remove", r.adminFriendHandler("remove"))
	mux.HandleFunc("/admin/tokens/resolve", r.adminTokenResolve)
	mux.HandleFunc("/admin/tokens", r.adminTokens)
	mux.HandleFunc("/admin/tokens/issue", r.adminTokenIssue)
	mux.HandleFunc("/admin/tokens/revoke", r.adminTokenRevoke)
	mux.HandleFunc("/admin/devices", r.adminDevices)
	mux.HandleFunc("/admin/devices/alias", r.adminDeviceAlias)
	mux.HandleFunc("/admin/approval-phone", r.adminApprovalPhone)
	mux.HandleFunc("/admin/devices/notify", r.adminDeviceNotify)
	mux.HandleFunc("/admin/notify", r.adminNotify)
	mux.HandleFunc("/admin/notify/test", r.adminNotifyTest)
	mux.HandleFunc("/admin/devices/remove", r.adminDeviceRemove)
	mux.HandleFunc("/admin/acl", r.adminACL)
	mux.HandleFunc("/admin/acl/manage", r.adminACLManage)
	mux.HandleFunc("/admin/acl/revoke", r.adminACLRevoke)
	mux.HandleFunc("/admin/audit", r.adminAudit)
	mux.HandleFunc("/admin/logs", r.adminLogs)
	mux.HandleFunc("/admin/enroll/mint", r.handleEnrollMint)
	mux.HandleFunc("/admin/docs/groups", r.docsAdminHandler(r.docsUpsertGroup, true))
	mux.HandleFunc("/admin/docs/groups/delete", r.docsAdminHandler(r.docsDeleteGroup, false))
	mux.HandleFunc("/admin/docs/articles", r.docsAdminHandler(r.docsUpsertArticle, true))
	mux.HandleFunc("/admin/docs/articles/delete", r.docsAdminHandler(r.docsDeleteArticle, false))
	mux.HandleFunc("/admin/telemetry-pref", r.adminTelemetryPref)
	mux.HandleFunc("/admin/metrics", r.adminMetrics)
	mux.HandleFunc("/admin/metrics/summary", r.adminMetricsSummary)
	mux.HandleFunc("/admin/metrics/ingest", r.adminMetricsIngest)
	mux.HandleFunc("/admin/contact-emails/confirmed", r.adminContactEmailsConfirmed)
}

func (r *Relay) adminLogs(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	q, err := serverlog.ParseQuery(req.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if q.Service != "relay" {
		http.Error(w, "service must be relay", http.StatusBadRequest)
		return
	}
	if r.logs == nil {
		http.Error(w, "relay log buffer is not configured", http.StatusServiceUnavailable)
		return
	}
	serverlog.WriteJSON(w, r.logs.Read(q))
}

func (r *Relay) docsAdminHandler(fn func(http.ResponseWriter, *http.Request, string), withAuthor bool) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !r.requireAdmin(w, req) {
			return
		}
		author := ""
		if withAuthor {
			var probe struct {
				Author string `json:"author"`
			}
			_ = peekJSONBody(req, &probe)
			author = probe.Author
		}
		fn(w, req, author)
	}
}

// adminTokenResolve resolves a raw token to its namespace for satellite relays
// (UpstreamTokenStore). Secret-gated; does not require the Postgres admin store.
func (r *Relay) adminTokenResolve(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) {
		return
	}
	var body struct{ Token string }
	json.NewDecoder(req.Body).Decode(&body)
	if body.Token == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}
	ns, ok := r.ts.Resolve(body.Token)
	if !ok {
		http.Error(w, "unknown token", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]string{"namespace": ns})
}

func (r *Relay) adminResolveUser(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Identity string `json:"identity"`
		Provider string `json:"provider"`
		Subject  string `json:"subject"`
		Login    string `json:"login"`
		Name     string `json:"name"`
	}
	if !decodeJSON(w, req, &body) {
		return
	}
	if body.Identity != "" {
		body.Provider = "header"
		body.Subject = body.Identity
	}
	ns, role, err := r.admin.ResolveIdentity(
		body.Provider, body.Subject, body.Login, body.Name, r.portalNS,
	)
	if err != nil {
		switch {
		case errors.Is(err, ErrPendingInvite):
			writeErrorToken(w, http.StatusForbidden, "pending-invite")
		case errors.Is(err, ErrAccountDisabled):
			writeErrorToken(w, http.StatusForbidden, accountDisabledBody)
		case errors.Is(err, ErrNamespaceConflict):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	contact, err := r.admin.ContactEmail(strings.ToLower(strings.TrimSpace(body.Provider)), strings.TrimSpace(body.Subject))
	writeJSONOrError(w, map[string]any{"namespace": ns, "role": role, "email_confirmed": contact.ConfirmedAt != nil}, err)
}

func (r *Relay) adminInvites(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) {
		return
	}
	switch req.Method {
	case http.MethodPost:
		var body struct {
			GitHubLogin string `json:"github_login"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		invite, err := r.admin.CreateInvite(body.GitHubLogin)
		if errors.Is(err, ErrInviteLogin) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSONOrError(w, map[string]any{"id": invite.ID, "github_login": invite.GitHubLogin}, err)
	case http.MethodGet:
		invites, err := r.admin.ListInvites()
		writeJSONOrError(w, invites, err)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (r *Relay) adminInviteRevoke(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if !decodeJSON(w, req, &body) {
		return
	}
	revoked, err := r.admin.RevokeInvite(body.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !revoked {
		http.Error(w, "invite not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) adminUsers(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	out, err := r.admin.ListUsers()
	writeJSONOrError(w, map[string]any{"namespaces": out}, err)
}

func (r *Relay) adminTokens(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	out, err := r.admin.ListTokens(req.URL.Query().Get("namespace"))
	writeJSONOrError(w, map[string]any{"tokens": out}, err)
}

func (r *Relay) adminTokenIssue(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	var body struct {
		Namespace, Label string
		Days             int
	}
	json.NewDecoder(req.Body).Decode(&body)
	raw, err := r.admin.IssueToken(body.Namespace, body.Label, body.Days)
	writeJSONOrError(w, map[string]string{"token": raw}, err)
}

func (r *Relay) adminTokenRevoke(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	var body struct {
		Namespace string
		ID        int
	}
	json.NewDecoder(req.Body).Decode(&body)
	err := r.admin.RevokeToken(body.Namespace, body.ID)
	if err == nil {
		r.closeRevokedTokenLeases(body.Namespace)
		r.revokeLANTicketsForNamespace(body.Namespace, "token_revoked")
		r.notifySatellitesInvalidate(body.Namespace, "", "token_revoked")
	}
	writeStatusOrError(w, http.StatusOK, err)
}

func (r *Relay) adminDevices(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	ns := req.URL.Query().Get("namespace")
	out, err := r.admin.ListDevices(ns)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Overlay live registry state so the UI reflects dial-ability directly.
	for _, d := range out {
		name, _ := d["name"].(string)
		owner, _ := d["owner"].(string)
		if owner == "" {
			owner = ns
		}
		d["online"] = r.deviceLive(owner, name)
		installed, _ := d["wanctl_version"].(string)
		d["wanctl_status"] = deviceVersionStatus(installed, r.latestStable)
	}
	writeJSON(w, map[string]any{"devices": out, "latest_wanctl_version": r.latestStable})
}

func (r *Relay) adminDeviceAlias(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Namespace string `json:"namespace"`
		Device    string `json:"device"`
		Alias     string `json:"alias"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Namespace == "" || body.Device == "" {
		writeErrorToken(w, http.StatusBadRequest, ErrAliasInvalid.Error())
		return
	}
	alias, err := normalizeDeviceAlias(body.Alias)
	if err != nil {
		writeErrorToken(w, http.StatusBadRequest, ErrAliasInvalid.Error())
		return
	}
	store, ok := requireStore[DeviceAliasStore](w, r.admin, "device aliases are not supported by the admin store")
	if !ok {
		return
	}
	out, err := store.SetDeviceAlias(body.Namespace, body.Device, alias)
	switch {
	case errors.Is(err, ErrAliasInvalid):
		writeErrorToken(w, http.StatusBadRequest, ErrAliasInvalid.Error())
	case errors.Is(err, ErrAliasTaken):
		writeErrorToken(w, http.StatusConflict, ErrAliasTaken.Error())
	case errors.Is(err, ErrAliasShadowsDevice):
		writeErrorToken(w, http.StatusConflict, ErrAliasShadowsDevice.Error())
	case errors.Is(err, ErrDeviceNotFound):
		writeErrorToken(w, http.StatusNotFound, ErrDeviceNotFound.Error())
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		writeJSON(w, out)
	}
}

// adminDeviceRemove unbinds a device record from a namespace.
func (r *Relay) adminDeviceRemove(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	var body struct{ Namespace, Device string }
	json.NewDecoder(req.Body).Decode(&body)
	if body.Namespace == "" || body.Device == "" {
		http.Error(w, "namespace and device required", http.StatusBadRequest)
		return
	}
	if err := r.admin.RemoveDevice(body.Namespace, body.Device); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	r.closeRevokedShares(body.Namespace)
	r.revokeLANTicketsForDevice(body.Namespace, body.Device, "device_removed")
	r.notifySatellitesInvalidateDevice(body.Namespace, body.Device, "device_removed")
	r.evictHTTPAgentWithLANRevoke(body.Namespace, body.Device, "device_removed")
	r.clearSatellitePresence(body.Namespace, body.Device)
	r.pruneDeviceVersions(body.Namespace, body.Device)
	// Clear in-process TOFU pins so a reinstall under the same name is not locked out (ADR 0002).
	if r.forgetPin != nil {
		r.forgetPin(body.Namespace, body.Device)
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) adminACL(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	if req.Method == http.MethodPost {
		// Any legacy "perms" field is ignored; shares inherit use and vary only Manage.
		var body struct {
			Namespace, Device, Grantee string
			Manage                     bool
		}
		json.NewDecoder(req.Body).Decode(&body)
		if strings.TrimSpace(body.Namespace) == "" || strings.TrimSpace(body.Device) == "" ||
			strings.TrimSpace(body.Grantee) == "" {
			http.Error(w, "namespace, device and grantee are required", http.StatusBadRequest)
			return
		}
		device, ok := r.resolveOwnedDevice(w, body.Namespace, body.Device)
		if !ok {
			return
		}
		if err := r.admin.AddACL(body.Namespace, device, body.Grantee, body.Manage); err != nil {
			if errors.Is(err, ErrNotFriends) {
				writeErrorToken(w, http.StatusForbidden, ErrNotFriends.Error())
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		r.notifySatellitesInvalidate(body.Namespace, "", "acl_changed")
		w.WriteHeader(http.StatusOK)
		return
	}
	out, err := r.admin.ListACL(req.URL.Query().Get("namespace"))
	writeJSONOrError(w, map[string]any{"acl": out}, err)
}

// resolveOwnedDevice canonicalizes a display name or alias into the device route.
func (r *Relay) resolveOwnedDevice(w http.ResponseWriter, namespace, device string) (string, bool) {
	store, ok := r.aliases.(interface {
		ResolveDeviceTargetStrict(string, string) (string, error)
	})
	if !ok || device == "" {
		return device, true
	}
	target, err := store.ResolveDeviceTargetStrict(namespace, device)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return "", false
	}
	return target, true
}

func (r *Relay) setShareManage(w http.ResponseWriter, namespace, device, grantee string, manage bool) {
	resolved, ok := r.resolveOwnedDevice(w, namespace, device)
	if !ok {
		return
	}
	changed, err := r.admin.SetACLManage(namespace, resolved, grantee, manage)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !changed {
		http.Error(w, "no live share of that device with that namespace", http.StatusNotFound)
		return
	}
	if !manage {
		r.closeRevokedShares(namespace)
		r.notifySatellitesInvalidate(namespace, "", "share_revoked")
	} else {
		r.notifySatellitesInvalidate(namespace, "", "acl_changed")
	}
	writeJSON(w, map[string]any{"device": resolved, "grantee": grantee, "manage": manage})
}

func (r *Relay) adminACLManage(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Namespace, Device, Grantee string
		Manage                     bool
	}
	json.NewDecoder(req.Body).Decode(&body)
	body.Namespace, body.Device, body.Grantee = strings.TrimSpace(body.Namespace), strings.TrimSpace(body.Device), strings.TrimSpace(body.Grantee)
	if body.Namespace == "" || body.Device == "" || body.Grantee == "" {
		http.Error(w, "namespace, device and grantee are required", http.StatusBadRequest)
		return
	}
	r.setShareManage(w, body.Namespace, body.Device, body.Grantee, body.Manage)
}

func (r *Relay) adminACLRevoke(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	var body struct {
		Namespace string
		ID        int
	}
	json.NewDecoder(req.Body).Decode(&body)
	if err := r.admin.RevokeACL(body.Namespace, body.ID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	r.closeRevokedShares(body.Namespace)
	r.notifySatellitesInvalidate(body.Namespace, "", "share_revoked")
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) adminAudit(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	out, err := r.admin.ListAudit(req.URL.Query().Get("namespace"))
	writeJSONOrError(w, map[string]any{"audit": out}, err)
}

// ConfirmedContactRecipient represents one active, email-confirmed user eligible
// for operator notices via GET /admin/contact-emails/confirmed.
type ConfirmedContactRecipient struct {
	Namespace string `json:"namespace"`
	Provider  string `json:"provider"`
	Subject   string `json:"subject"`
	Name      string `json:"name,omitempty"`
	Address   string `json:"address"`
}

// ContactEmailAdminStore is an optional interface implemented by PGStore so
// existing AdminStore mocks do not need to be altered.
type ContactEmailAdminStore interface {
	ListConfirmedContactEmails() ([]ConfirmedContactRecipient, error)
}

func (r *Relay) adminContactEmailsConfirmed(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	store, ok := requireStore[ContactEmailAdminStore](w, r.admin, "confirmed contact emails are not supported by the admin store")
	if !ok {
		return
	}
	recipients, err := store.ListConfirmedContactEmails()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if recipients == nil {
		recipients = []ConfirmedContactRecipient{}
	}
	writeJSON(w, map[string]any{"recipients": recipients})
}

// --- PGStore admin operations ---

// AdminStore is the DB surface the admin endpoints need.
type AdminStore interface {
	ResolveUser(identity string) (string, error)
	ResolveIdentity(provider, subject, login, name, reservedNS string) (ns, role string, err error)
	CreateInvite(githubLogin string) (Invite, error)
	ListInvites() ([]Invite, error)
	RevokeInvite(id int) (bool, error)
	UpsertDevice(namespace, name, fingerprint string)
	IssueToken(namespace, label string, days int) (string, error)
	ListTokens(namespace string) ([]map[string]any, error)
	RevokeToken(namespace string, id int) error
	ListDevices(namespace string) ([]map[string]any, error)
	ListUsers() ([]string, error)
	ListAdminNamespaces() ([]string, error)
	LookupUser(namespace string) (bool, error)
	CreateAccessRequest(provider, subject, login, note string) (AccessRequest, error)
	LatestAccessRequest(provider, subject string) (AccessRequest, bool, error)
	ListAccessRequests() ([]AccessRequest, error)
	DecideAccessRequest(id int, status, decidedBy string) (AccessRequest, bool, error)
	ContactEmail(provider, subject string) (ContactEmail, error)
	IssueEmailConfirmation(provider, subject, login, address, next string) (EmailConfirmation, string, error)
	MarkEmailConfirmationSent(id int) error
	FailEmailConfirmation(id int) error
	CancelEmailConfirmations(provider, subject string) error
	PeekEmailConfirmation(token string) (EmailConfirmation, error)
	ConfirmEmail(token string) (EmailConfirmation, error)
	FriendRequest(requester, addressee, reservedNS string) (string, error)
	FriendAccept(namespace, requester string) error
	FriendDecline(namespace, requester string) error
	FriendRemove(namespace, other string) error
	ListFriends(namespace string) ([]Friend, error)
	IsFriend(a, b string) (bool, error)
	RemoveDevice(namespace, device string) error
	ListACL(namespace string) ([]map[string]any, error)
	ListReceivedACL(namespace string) ([]ReceivedShare, error)
	AddACL(namespace, device, grantee string, manage bool) error
	SetACLManage(namespace, device, grantee string, manage bool) (bool, error)
	GrantACL(namespace, device, grantee string, manage bool) (int, error)
	RevokeACL(namespace string, id int) error
	RevokeACLMatch(namespace string, id int, device, grantee string) (bool, error)
	ListAudit(namespace string) ([]map[string]any, error)
	RoleForNamespace(namespace string) (string, error)
}

func deriveNS(identity string) string {
	s := identity
	if i := strings.Index(s, "@"); i > 0 {
		s = s[:i]
	}
	s = strings.ToLower(s)
	var b strings.Builder
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteRune(c)
		} else {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// ErrNamespaceConflict means an identity derives to a namespace owned by a
// different immutable identity; callers must never relink it.
var ErrNamespaceConflict = errors.New("derived namespace is already owned by another identity")

// ErrPendingInvite means a GitHub identity has not been admitted yet.
var ErrPendingInvite = errors.New("pending-invite")

// ErrInviteLogin is an invite without a usable GitHub login.
var ErrInviteLogin = errors.New("invite needs a GitHub login")

// Invite is the public representation of an admission invitation.
type Invite struct {
	ID              int        `json:"id"`
	GitHubLogin     string     `json:"github_login"`
	CreatedAt       time.Time  `json:"created_at"`
	UsedAt          *time.Time `json:"used_at"`
	UsedByNamespace string     `json:"used_by_namespace"`
	HasCode         bool       `json:"has_code"`
}

// ResolveUser maps an SSO identity to a namespace, creating/linking the row.
func (p *PGStore) ResolveUser(identity string) (string, error) {
	ns, _, err := p.ResolveIdentity("header", identity, "", "", "")
	return ns, err
}

// ResolveIdentity maps an immutable provider identity to a namespace, creating
// the user when the provider's admission policy permits it.
func (p *PGStore) ResolveIdentity(provider, subject, login, name, reservedNS string) (string, string, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	subject = strings.TrimSpace(subject)
	login = strings.TrimSpace(login)
	name = strings.TrimSpace(name)
	if subject == "" {
		return "", "", sql.ErrNoRows
	}

	if ns, role, err := lookupIdentity(p.db, provider, subject); err == nil {
		// Checked on every portal request so disabling stops active sessions too.
		if at, _, err := p.AccountDisabled(ns); err != nil {
			return "", "", err
		} else if at != nil {
			return "", "", ErrAccountDisabled
		}
		return ns, role, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}

	switch provider {
	case "header":
		preferredNS := deriveNS(subject)
		if err := guardNamespace(preferredNS, reservedNS); err != nil {
			return "", "", err
		}
		return insertIdentity(p.db, provider, subject, preferredNS, subject, "user")
	case "github":
		if !decimalString(subject) {
			return "", "", fmt.Errorf("invalid GitHub subject %q", subject)
		}
		preferredNS := strings.ToLower(login)
		if !validGitHubLogin(preferredNS) {
			return "", "", fmt.Errorf("invalid GitHub login %q", login)
		}
		if err := guardNamespace(preferredNS, reservedNS); err != nil {
			return "", "", err
		}
		return p.resolveGitHubIdentity(subject, preferredNS, name)
	default:
		return "", "", fmt.Errorf("unsupported identity provider %q", provider)
	}
}

func lookupIdentity(q sqlQuerier, provider, subject string) (string, string, error) {
	var ns, role string
	err := q.QueryRow(
		`SELECT namespace, role FROM users WHERE provider = $1 AND provider_subject = $2`,
		provider, subject,
	).Scan(&ns, &role)
	return ns, role, err
}

func insertIdentity(q sqlQuerier, provider, subject, namespace, name, role string) (string, string, error) {
	var insertedNS, insertedRole string
	err := q.QueryRow(
		`INSERT INTO users (provider, provider_subject, namespace, name, role)
		 VALUES ($1,$2,$3,NULLIF($4,''),$5)
		 ON CONFLICT (namespace) DO NOTHING
		 RETURNING namespace, role`,
		provider, subject, namespace, name, role,
	).Scan(&insertedNS, &insertedRole)
	if errors.Is(err, sql.ErrNoRows) {
		// Same immutable identity is idempotent; a different identity is a hard conflict.
		existingNS, existingRole, lookupErr := lookupIdentity(q, provider, subject)
		if lookupErr == nil {
			return existingNS, existingRole, nil
		}
		if !errors.Is(lookupErr, sql.ErrNoRows) {
			return "", "", fmt.Errorf("recheck identity after namespace conflict: %w", lookupErr)
		}
		return "", "", fmt.Errorf("%w: %q", ErrNamespaceConflict, namespace)
	}
	return insertedNS, insertedRole, err
}

func (p *PGStore) resolveGitHubIdentity(subject, namespace, name string) (ns, role string, err error) {
	err = p.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('wanctl_admission'))`); err != nil {
			return err
		}
		if ns, role, err = lookupIdentity(tx, "github", subject); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		var hasAdmin bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE role = 'admin')`).Scan(&hasAdmin); err != nil {
			return err
		}
		inviteID := 0
		role = "admin"
		if hasAdmin {
			role = "user"
			err := tx.QueryRow(
				`SELECT id FROM invites
				  WHERE lower(github_login) = lower($1) AND used_at IS NULL
				  FOR UPDATE`, namespace,
			).Scan(&inviteID)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPendingInvite
			}
			if err != nil {
				return err
			}
		}

		profileName := name
		if profileName == "" {
			profileName = namespace
		}
		if ns, role, err = insertIdentity(tx, "github", subject, namespace, profileName, role); err != nil {
			return err
		}
		if inviteID != 0 {
			updated, err := execAffected(tx,
				`UPDATE invites SET used_at = now(), used_by_namespace = $2
				  WHERE id = $1 AND used_at IS NULL`, inviteID, ns,
			)
			if err != nil {
				return err
			}
			if updated != 1 {
				return ErrPendingInvite
			}
		}
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return ns, role, nil
}

func guardNamespace(namespace, reservedNS string) error {
	if namespace == "" {
		return fmt.Errorf("%w: namespace is empty", ErrNamespaceConflict)
	}
	if reservedNS != "" && strings.EqualFold(namespace, strings.TrimSpace(reservedNS)) {
		return fmt.Errorf("%w: %q is reserved", ErrNamespaceConflict, namespace)
	}
	// Reserve "portal" unconditionally so it cannot be squatted before WANCTL_PORTAL_NS is set.
	if strings.EqualFold(namespace, "portal") {
		return fmt.Errorf("%w: %q is reserved", ErrNamespaceConflict, namespace)
	}
	return nil
}

func validGitHubLogin(login string) bool {
	if login == "" {
		return false
	}
	for _, c := range login {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func decimalString(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (p *PGStore) CreateInvite(githubLogin string) (Invite, error) {
	githubLogin = strings.ToLower(strings.TrimSpace(githubLogin))
	var invite Invite
	if githubLogin == "" {
		return invite, fmt.Errorf("%w: a GitHub login is required", ErrInviteLogin)
	}
	if !validGitHubLogin(githubLogin) {
		return invite, fmt.Errorf("%w: invalid GitHub login %q", ErrInviteLogin, githubLogin)
	}
	err := p.db.QueryRow(
		`INSERT INTO invites (github_login) VALUES ($1)
		 RETURNING id, github_login, created_at`, githubLogin,
	).Scan(&invite.ID, &invite.GitHubLogin, &invite.CreatedAt)
	return invite, err
}

func (p *PGStore) ListInvites() ([]Invite, error) {
	return scanRows(p.db, func(r rowScanner) (Invite, error) {
		var invite Invite
		var usedAt sql.NullTime
		err := r.Scan(
			&invite.ID, &invite.GitHubLogin, &invite.CreatedAt, &usedAt,
			&invite.UsedByNamespace, &invite.HasCode,
		)
		invite.UsedAt = nullTimePtr(usedAt)
		return invite, err
	}, `SELECT id, COALESCE(github_login,''), created_at, used_at,
		        COALESCE(used_by_namespace,''), code_hash IS NOT NULL
		   FROM invites ORDER BY id DESC`)
}

func (p *PGStore) RevokeInvite(id int) (bool, error) {
	deleted, err := execAffected(p.db, `DELETE FROM invites WHERE id = $1 AND used_at IS NULL`, id)
	return deleted == 1, err
}

// UpsertDevice records (or refreshes last_seen for) an online device (best-effort).
func (p *PGStore) UpsertDevice(namespace, name, fingerprint string) {
	_, _ = p.db.Exec(
		`INSERT INTO devices (owner_namespace, device_id, display_name, fingerprint, last_seen) VALUES ($1,$2,$2,NULLIF($3,''),now())
		   ON CONFLICT (owner_namespace, device_id) DO UPDATE
		     SET last_seen = now(),
		         fingerprint = COALESCE(NULLIF(EXCLUDED.fingerprint,''), devices.fingerprint)
 WHERE NOT devices.uses_device_id`,
		namespace, name, fingerprint)
}

func (p *PGStore) IssueToken(namespace, label string, days int) (string, error) {
	raw := "wanctl_" + randHex(20)
	var expires any
	if days > 0 {
		expires = time.Now().AddDate(0, 0, days)
	}
	_, err := p.db.Exec(
		`INSERT INTO tokens (namespace, kind, hash, label, expires_at) VALUES ($1,'access',$2,$3,$4)`,
		namespace, HashToken(raw), label, expires)
	if err != nil {
		return "", err
	}
	return raw, nil
}

func (p *PGStore) ListTokens(namespace string) ([]map[string]any, error) {
	return scanRows(p.db, func(r rowScanner) (map[string]any, error) {
		var id int
		var label, kind, grantID, scopedCommand, scopedDevice string
		var devicesJSON []byte
		var devices []map[string]string
		var created time.Time
		var expires, revoked sql.NullTime
		if err := r.Scan(&id, &label, &created, &expires, &revoked, &kind, &grantID, &scopedCommand, &scopedDevice, &devicesJSON); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(devicesJSON, &devices); err != nil {
			return nil, err
		}
		row := map[string]any{
			"id": id, "label": label, "created_at": created,
			"expires_at": nullTime(expires), "revoked_at": nullTime(revoked),
			"kind": kind, "grant_id": grantID, "devices": devices,
		}
		if scopedCommand != "" {
			row["kind"] = "scoped"
			row["scoped_command"], row["scoped_device"] = scopedCommand, scopedDevice
		}
		return row, nil
	}, `SELECT t.id, COALESCE(t.label,''), t.created_at, t.expires_at, t.revoked_at,
 t.kind,COALESCE(r.id,''),COALESCE(s.command,''),COALESCE(s.device_id,''),COALESCE((SELECT json_agg(json_build_object('namespace',d.namespace,'id',d.device_id,'fingerprint',d.fingerprint) ORDER BY d.device_id)
 FROM delegation_devices d WHERE d.grant_id=r.id),'[]'::json)
 FROM tokens t LEFT JOIN delegation_requests r ON r.token_id=t.id LEFT JOIN scoped_tokens s ON s.token_id=t.id WHERE t.namespace = $1 ORDER BY t.id DESC`, namespace)
}

func (p *PGStore) RevokeToken(namespace string, id int) error {
	_, err := p.db.Exec(`UPDATE tokens SET revoked_at = now() WHERE id = $1 AND namespace = $2 AND revoked_at IS NULL`, id, namespace)
	return err
}

func (p *PGStore) ListDevices(namespace string) ([]map[string]any, error) {
	out, err := scanRows(p.db, func(r rowScanner) (map[string]any, error) {
		var name, alias, fp, owner, perms, displayName, legacyName string
		var usesID, manage, shared bool
		var seen, reported sql.NullTime
		var wanctlVersion, opencuVersion string
		if err := r.Scan(&name, &alias, &fp, &seen, &owner, &shared, &perms, &manage, &displayName, &legacyName, &usesID, &wanctlVersion, &opencuVersion, &reported); err != nil {
			return nil, err
		}
		row := map[string]any{
			// `name` is retained as a compatibility alias for the canonical route.
			"name": name, "alias": alias, "fingerprint": fp, "last_seen": nullTime(seen),
			"wanctl_version": wanctlVersion, "opencu_version": opencuVersion, "versions_reported_at": nullTime(reported),
			"owner": owner, "shared": shared, "display_name": displayName, "legacy_name": legacyName,
		}
		if usesID {
			row["device_id"] = name
		}
		if shared {
			row["perms"] = SharedGrant
			row["manage"] = manage
		}
		return row, nil
	}, `SELECT device_id, alias, fingerprint, last_seen, owner_namespace, shared, perms, manage, display_name, legacy_name, uses_device_id, wanctl_version, opencu_version, versions_reported_at
		   FROM (
		     SELECT d.device_id,
		            COALESCE(d.alias,'') AS alias,
		            COALESCE(d.fingerprint,'') AS fingerprint,
		            d.last_seen,
		            d.owner_namespace,
		            false AS shared,
		            '' AS perms, false AS manage, d.display_name, COALESCE(d.legacy_name,'') AS legacy_name, d.uses_device_id, d.wanctl_version, d.opencu_version, d.versions_reported_at
		       FROM devices d
		      WHERE d.owner_namespace = $1
		     UNION ALL
		     SELECT d.device_id,
		            COALESCE(d.alias,'') AS alias,
		            COALESCE(d.fingerprint,'') AS fingerprint,
		            d.last_seen,
		            d.owner_namespace,
		            true AS shared,
		            a.perms, a.manage, d.display_name, COALESCE(d.legacy_name,'') AS legacy_name, d.uses_device_id, d.wanctl_version, d.opencu_version, d.versions_reported_at
		       FROM acl a
		       JOIN devices d
		         ON d.owner_namespace = a.owner_namespace
		        AND d.device_id = a.device
		      WHERE a.grantee_namespace = $1
		        AND a.revoked_at IS NULL
		   ) visible
		  ORDER BY display_name, shared, owner_namespace, device_id`, namespace)
	if err != nil {
		return nil, err
	}
	markAmbiguousDevices(out)
	return out, nil
}

func markAmbiguousDevices(devices []map[string]any) {
	counts := map[string]int{}
	for _, d := range devices {
		if name, _ := d["name"].(string); name != "" {
			counts[name]++
		}
	}
	for _, d := range devices {
		if name, _ := d["name"].(string); counts[name] > 1 {
			d["ambiguous"] = true
		}
	}
}

// RoleForNamespace reports the admission role of the user owning a namespace,
// returning sql.ErrNoRows when no user record exists.
func (p *PGStore) RoleForNamespace(namespace string) (string, error) {
	var role string
	err := p.db.QueryRow(`SELECT role FROM users WHERE namespace = $1`, namespace).Scan(&role)
	return role, err
}

func (p *PGStore) ListUsers() ([]string, error) {
	return scanRows(p.db, scanString, `SELECT DISTINCT namespace FROM users WHERE namespace <> '' ORDER BY namespace`)
}

// RemoveDevice unbinds a device and its device-scoped records from a namespace atomically.
func (p *PGStore) RemoveDevice(namespace, device string) error {
	return p.withTx(func(tx *sql.Tx) error {
		stmts := []string{
			`DELETE FROM devices WHERE owner_namespace=$1 AND device_id=$2`,
			`DELETE FROM acl WHERE owner_namespace=$1 AND device=$2`,
			// A designation must not outlive its device (ADR 0015).
			`DELETE FROM approval_phone WHERE namespace=$1 AND device=$2`,
			`DELETE FROM device_notify WHERE namespace=$1 AND device=$2`,
			`DELETE FROM device_lark_approval WHERE namespace=$1 AND device=$2`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q, namespace, device); err != nil {
				return err
			}
		}
		if device != "" {
			if _, err := tx.Exec(`DELETE FROM notify_health WHERE namespace=$1 AND device=$2`, namespace, device); err != nil {
				return err
			}
		}
		return nil
	})
}

func (p *PGStore) ListACL(namespace string) ([]map[string]any, error) {
	return scanRows(p.db, func(r rowScanner) (map[string]any, error) {
		var id int
		var device, grantee, perms string
		var manage bool
		var created time.Time
		err := r.Scan(&id, &device, &grantee, &perms, &manage, &created)
		return map[string]any{"id": id, "device": device, "grantee": grantee, "perms": SharedGrant, "manage": manage, "created_at": created}, err
	}, `SELECT id, device, grantee_namespace, perms, manage, created_at FROM acl
		   WHERE owner_namespace = $1 AND revoked_at IS NULL ORDER BY id DESC`, namespace)
}

func (p *PGStore) AddACL(namespace, device, grantee string, manage bool) error {
	_, err := p.GrantACL(namespace, device, grantee, manage)
	return err
}

func (p *PGStore) RevokeACL(namespace string, id int) error {
	_, err := p.db.Exec(`UPDATE acl SET revoked_at = now() WHERE id = $1 AND owner_namespace = $2`, id, namespace)
	return err
}

func (p *PGStore) ListAudit(namespace string) ([]map[string]any, error) {
	return scanRows(p.db, func(r rowScanner) (map[string]any, error) {
		var ts time.Time
		var device, event string
		err := r.Scan(&ts, &device, &event)
		return map[string]any{"ts": ts, "device": device, "event": event}, err
	}, `SELECT ts, COALESCE(device,''), COALESCE(event,'') FROM audit WHERE namespace = $1 ORDER BY id DESC LIMIT 100`, namespace)
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
