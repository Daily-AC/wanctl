package relay

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"wanctl/internal/admission"
)

// Disabling an account (S-05) sets users.disabled_at and blocks credential
// resolution without revoking individual tokens, so re-enabling restores access.

// ErrAccountDisabled is ResolveIdentity's answer for a disabled account.
var ErrAccountDisabled = errors.New(accountDisabledBody)

// accountDisabledBody is the exact 403 body /admin/resolve-user returns for a
// disabled account (contract with internal/portal).
const accountDisabledBody = "account-disabled"

// AccountDisabler reads and sets the disabled flag.
type AccountDisabler interface {
	AccountDisabled(namespace string) (at *time.Time, found bool, err error)
	SetAccountDisabled(namespace string, disabled bool) (at *time.Time, found bool, err error)
}

// namespaceEnabled is ANDed into credential lookups; namespaces without a user
// row (portal, static tokens) are never disabled.
func namespaceEnabled(col string) string {
	return `NOT EXISTS (SELECT 1 FROM users du WHERE du.namespace = ` + col + ` AND du.disabled_at IS NOT NULL)`
}

// TokenAccountDisabled reports whether token is a live token of a disabled account.
func (p *PGStore) TokenAccountDisabled(token string) bool {
	var disabled bool
	err := p.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM tokens t JOIN users u ON u.namespace = t.namespace
		WHERE t.hash = $1 AND t.revoked_at IS NULL AND t.kind <> 'delegated'
		  AND (t.expires_at IS NULL OR t.expires_at > now()) AND u.disabled_at IS NOT NULL)`, HashToken(token)).Scan(&disabled)
	return err == nil && disabled
}

// refuseAgent returns 403 account-disabled (so the agent keeps polling and
// reconnects when re-enabled) instead of 401 (which makes agents stop).
func (r *Relay) refuseAgent(w http.ResponseWriter, req *http.Request) {
	if token, ok := admission.Token(req); ok {
		if store, ok := r.ts.(interface{ TokenAccountDisabled(string) bool }); ok {
			if store.TokenAccountDisabled(token) {
				http.Error(w, accountDisabledBody, http.StatusForbidden)
				return
			}
		} else if r.upstreamStore != nil && r.upstreamStore.TokenAccountDisabled(token) {
			http.Error(w, accountDisabledBody, http.StatusForbidden)
			return
		}
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func (p *PGStore) AccountDisabled(namespace string) (*time.Time, bool, error) {
	var at sql.NullTime
	err := p.db.QueryRow(`SELECT disabled_at FROM users WHERE namespace = $1`, namespace).Scan(&at)
	return disabledResult(at, err)
}

func (p *PGStore) SetAccountDisabled(namespace string, disabled bool) (*time.Time, bool, error) {
	q := `UPDATE users SET disabled_at = NULL WHERE namespace = $1 RETURNING disabled_at`
	if disabled {
		// Disabling twice preserves the original timestamp.
		q = `UPDATE users SET disabled_at = COALESCE(disabled_at, now()) WHERE namespace = $1 RETURNING disabled_at`
	}
	var at sql.NullTime
	err := p.db.QueryRow(q, namespace).Scan(&at)
	return disabledResult(at, err)
}

func disabledResult(at sql.NullTime, err error) (*time.Time, bool, error) {
	found, err := optionalRow(err)
	if !found || err != nil {
		return nil, false, err
	}
	return nullTimePtr(at), true, nil
}

func (r *Relay) adminAccountDisable(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) {
		return
	}
	store, ok := requireStore[AccountDisabler](w, r.admin, "this admin store cannot disable accounts")
	if !ok {
		return
	}
	var ns string
	var set *bool
	switch req.Method {
	case http.MethodGet:
		ns = req.URL.Query().Get("namespace")
	case http.MethodPost:
		var body struct {
			Namespace string `json:"namespace"`
			Disabled  *bool  `json:"disabled"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Disabled == nil {
			http.Error(w, `body must be {"namespace":"…","disabled":true|false}`, http.StatusBadRequest)
			return
		}
		ns, set = body.Namespace, body.Disabled
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
		return
	}
	ns = strings.TrimSpace(ns)
	if ns == "" {
		http.Error(w, "namespace required", http.StatusBadRequest)
		return
	}
	if r.portalNS != "" && ns == r.portalNS {
		if set != nil {
			http.Error(w, "the portal's namespace cannot be disabled", http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"namespace": ns, "disabled": false, "disabled_at": nil})
		return
	}
	var (
		at    *time.Time
		found bool
		err   error
	)
	if set == nil {
		at, found, err = store.AccountDisabled(ns)
	} else {
		at, found, err = store.SetAccountDisabled(ns, *set)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "no such account", http.StatusNotFound)
		return
	}
	out := map[string]any{"namespace": ns, "disabled": at != nil, "disabled_at": at}
	if set != nil && *set {
		r.revokeLANTicketsForNamespace(ns, "account_disabled")
		sessions, devices := r.disconnectNamespace(ns)
		r.notifySatellitesInvalidate(ns, "", "account_disabled")
		out["sessions_closed"], out["devices_disconnected"] = sessions, devices
		if r.audit != nil {
			r.audit.Audit(ns, "", "account disabled")
		}
	} else if set != nil && r.audit != nil {
		r.audit.Audit(ns, "", "account enabled")
	}
	writeJSON(w, out)
}

// disconnectNamespace closes all active sessions involving ns and drops its
// registered device control channels.
func (r *Relay) disconnectNamespace(ns string) (sessions, devices int) {
	var held []*accessLease
	r.leaseMu.Lock()
	for _, l := range r.leases {
		owner, _, _ := strings.Cut(l.target, "/")
		if l.access.Namespace == ns || owner == ns {
			held = append(held, l)
		}
	}
	r.leaseMu.Unlock()
	for _, l := range held {
		l.close()
	}

	r.registrationMu.Lock()
	var offline []*httpAgent
	var kick []*agentConn
	r.mu.Lock()
	for key, a := range r.agents {
		if a.ns == ns {
			delete(r.agents, key)
			kick = append(kick, a)
		}
	}
	r.mu.Unlock()
	for _, a := range kick {
		if a.kick != nil {
			go a.kick()
		}
	}

	r.hmu.Lock()
	for key, a := range r.hagents {
		if a.ns == ns {
			delete(r.hagents, key)
			offline = append(offline, a)
			close(a.changed)
			a.changed = make(chan struct{})
			devices++
		}
	}
	r.hmu.Unlock()
	r.registrationMu.Unlock()
	r.clearNamespaceSatellitePresence(ns)
	for _, a := range kick {
		r.pruneDeviceVersions(a.ns, a.device)
	}
	for _, a := range offline {
		r.pruneDeviceVersions(a.ns, a.device)
	}
	return len(held), devices + len(kick)
}

type accountStatusReader interface {
	AccountDisabled(namespace string) (*time.Time, bool, error)
}

// accountsEnabled fails closed on storage errors. Called after publication so
// disable either sees the published object or this check sees disabled_at.
func (r *Relay) accountsEnabled(namespaces ...string) bool {
	store, ok := r.admin.(accountStatusReader)
	if !ok {
		store, ok = r.ts.(accountStatusReader)
	}
	if !ok && r.upstreamStore != nil {
		store, ok = r.upstreamStore, true
	}
	if !ok {
		return true
	}
	for i, ns := range namespaces {
		if ns == "" || (r.portalNS != "" && ns == r.portalNS) {
			continue
		}
		if slices.Contains(namespaces[:i], ns) {
			continue
		}
		at, _, err := store.AccountDisabled(ns)
		if err != nil || at != nil {
			return false
		}
	}
	return true
}
