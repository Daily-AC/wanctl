package relay

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/delegation"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/sessionauth"
)

const defaultLeaseRecheckInterval = 30 * time.Second

const delegationRecheckInterval = time.Second

func (r *Relay) authAccess(w http.ResponseWriter, req *http.Request) (delegation.Access, string, bool) {
	token, ok := admission.Token(req)
	if !ok {
		return delegation.Access{}, "", false
	}
	a, ok := ResolveAccess(r.ts, token)
	if a.Delegated && a.Namespace == r.portalNS {
		return delegation.Access{}, "", false
	}
	return a, token, ok
}

func (r *Relay) dialAccessAllowed(a delegation.Access, target string) (string, sessionauth.Open, string, bool) {
	key, auth, reason, ok := r.dialAllowedReason(a.Namespace, target)
	if !ok {
		// Suppress resolution diagnostics for delegated callers so they cannot enumerate devices.
		if a.Delegated {
			return "", sessionauth.Open{}, "", false
		}
		return key, auth, reason, false
	}
	if a.Delegated {
		if !a.Allows(key) {
			return "", sessionauth.Open{}, "", false
		}
		auth.Capabilities = sessionauth.UseCapabilities
		if a.ExecOnly != "" {
			auth.Capabilities = sessionauth.Exec
			auth.ExecOnly = a.ExecOnly
		}
		auth.GrantID = a.GrantID
		auth.CredentialID = a.CredentialID
		auth.ControllerFingerprint = a.ControllerFingerprint
		auth.ExpiresAt = a.ExpiresAt
	} else if a.Namespace != "" && a.Namespace == auth.OwnerNamespace && a.Namespace != r.portalNS {
		auth.ExtensionSource = "controller"
	}
	return key, auth, "", true
}

// agentServes reports whether an agent version supports enforcing this credential.
func agentServes(access delegation.Access, delegationOK, scopedOK bool) bool {
	if !access.Delegated {
		return true
	}
	return delegationOK && (access.ExecOnly == "" || scopedOK)
}

func (r *Relay) accessPeers(a delegation.Access) map[string]any {
	devices, aliases := r.livePeers(a.Namespace)
	shared := r.sharedPeers(a.Namespace)
	if a.Delegated {
		filtered := make([]string, 0, len(devices))
		for _, d := range devices {
			if a.Allows(a.Namespace + "/" + d) {
				filtered = append(filtered, d)
			}
		}
		devices = filtered
		for d := range aliases {
			if !a.Allows(a.Namespace + "/" + d) {
				delete(aliases, d)
			}
		}
		filteredShared := make([]SharedPeer, 0, len(shared))
		for _, d := range shared {
			if a.Allows(d.Target) {
				filteredShared = append(filteredShared, d)
			}
		}
		shared = filteredShared
	}
	return r.withDesktopHints(a, peersBody(a.Namespace, devices, aliases, shared), nil, nil)
}

// accessLease ties all carrier legs to the controller credential (kept in relay
// memory only) and records initial caps so downgraded shares close active console sessions.
type accessLease struct {
	r                  *Relay
	sid, target, token string
	access             delegation.Access
	caps               sessionauth.Capabilities
	done               chan struct{}
	once               sync.Once
	mu                 sync.Mutex
	closers            []func()
}

func (r *Relay) beginAccessLease(sid, target string, access delegation.Access, token string, caps sessionauth.Capabilities) *accessLease {
	l := &accessLease{r: r, sid: sid, target: target, token: token, access: access, caps: caps, done: make(chan struct{})}
	r.leaseMu.Lock()
	if r.leases == nil {
		r.leases = make(map[string]*accessLease)
	}
	r.leases[sid] = l
	r.leaseMu.Unlock()
	owner, _, _ := strings.Cut(target, "/")
	if !r.accountsEnabled(access.Namespace, owner) {
		l.close()
		return l
	}
	if !access.Delegated {
		// Revalidate token and cross-namespace share after registering in r.leases
		// so a revocation concurrent with dialing cannot leave a stale lease live.
		if !l.authorityValid() {
			l.close()
			return l
		}
		interval := r.leaseRecheckInterval
		if interval <= 0 {
			interval = defaultLeaseRecheckInterval
		}
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-l.done:
					return
				case <-ticker.C:
					if l.closed() || !l.authorityValid() || l.closed() {
						l.close()
						return
					}
				}
			}
		}()
		return l
	}
	// Expiry must not wait on slow DB or upstream revalidation.
	deadline := time.AfterFunc(time.Until(access.ExpiresAt), l.close)
	go func() {
		defer deadline.Stop()
		ticker := time.NewTicker(delegationRecheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-l.done:
				return
			case <-ticker.C:
				if !l.valid() {
					l.close()
					return
				}
			}
		}
	}()
	return l
}

// closeLeasesByTokenHash closes every active lease whose credential ID or raw
// token SHA-256 hash matches tokenHash (handles PostgreSQL numeric IDs vs hashes).
func (r *Relay) closeLeasesByTokenHash(tokenHash string) {
	if tokenHash == "" {
		return
	}
	var held []*accessLease
	r.leaseMu.Lock()
	for _, l := range r.leases {
		if l.access.CredentialID == tokenHash || (l.token != "" && upstream.HashToken(l.token) == tokenHash) {
			held = append(held, l)
		}
	}
	r.leaseMu.Unlock()
	for _, l := range held {
		l.close()
	}
}

// An admin revocation by row ID carries no token hash. Check the affected
// namespace's live leases immediately on both primary and satellite nodes.
func (r *Relay) closeRevokedTokenLeases(namespace string) {
	var held []*accessLease
	r.leaseMu.Lock()
	for _, l := range r.leases {
		if l.access.Namespace == namespace {
			held = append(held, l)
		}
	}
	r.leaseMu.Unlock()
	for _, l := range held {
		if a, ok := ResolveAccess(r.ts, l.token); !ok || a.Namespace != namespace || a.Delegated != l.access.Delegated {
			l.close()
		}
	}
}

func (l *accessLease) closed() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

func (l *accessLease) valid() bool {
	return !l.closed() && l.credentialValid() && !l.closed()
}

// closeRevokedShares terminates grantee sessions whose ACL grant was revoked
// (or downgraded from Manage while holding Console capabilities).
func (r *Relay) closeRevokedShares(owners ...string) {
	if r.acl == nil {
		return
	}
	var held []*accessLease
	r.leaseMu.Lock()
	for _, l := range r.leases {
		owner, _, _ := strings.Cut(l.target, "/")
		caller := l.access.Namespace
		if caller != owner && (r.portalNS == "" || caller != r.portalNS) && slices.Contains(owners, owner) {
			held = append(held, l)
		}
	}
	r.leaseMu.Unlock()
	for _, l := range held {
		owner, device, _ := strings.Cut(l.target, "/")
		grant, ok := r.acl.ACLGrant(l.access.Namespace, owner, device)
		if !ok || !grant.Manage && l.caps.Has(sessionauth.Console) {
			l.close()
		}
	}
}

// credentialValid revalidates the credential even after normal peer EOF so
// buffered HTTP queue bytes can still drain if the credential remains valid.
// authorityValid performs a full check of account status, bearer token
// validity, and cross-namespace share/manage grants. Used once at lease
// publication (closing dial-vs-revoke races) and on the periodic background
// lease ticker (bounding exposure if a satellite misses an invalidation push),
// without breaking per-packet HTTP workspace rejection responses.
func (l *accessLease) authorityValid() bool {
	owner, device, _ := strings.Cut(l.target, "/")
	if !l.r.accountsEnabled(l.access.Namespace, owner) {
		return false
	}
	if l.access.Delegated {
		return l.credentialValid()
	}
	if l.token != "" && l.r.ts != nil {
		a, ok := ResolveAccess(l.r.ts, l.token)
		if !ok || a.Delegated || a.Namespace != l.access.Namespace {
			return false
		}
	}
	if l.access.Namespace != owner && (l.r.portalNS == "" || l.access.Namespace != l.r.portalNS) {
		if l.r.acl == nil {
			return false
		}
		grant, ok := l.r.acl.ACLGrant(l.access.Namespace, owner, device)
		if !ok || (!grant.Manage && l.caps.Has(sessionauth.Console)) {
			return false
		}
	}
	return true
}

// credentialValid revalidates the credential even after normal peer EOF so
// buffered HTTP queue bytes can still drain if the credential remains valid.
func (l *accessLease) credentialValid() bool {
	owner, _, _ := strings.Cut(l.target, "/")
	if !l.r.accountsEnabled(l.access.Namespace, owner) {
		return false
	}
	if !l.access.Delegated {
		return true
	}
	a, ok := ResolveAccess(l.r.ts, l.token)
	return ok && a.Delegated && a.GrantID == l.access.GrantID &&
		a.CredentialID == l.access.CredentialID && a.ControllerFingerprint == l.access.ControllerFingerprint && a.Allows(l.target)
}

func (l *accessLease) addCloser(f func()) {
	l.mu.Lock()
	if l.closed() {
		l.mu.Unlock()
		f()
		return
	}
	l.closers = append(l.closers, f)
	l.mu.Unlock()
}

func (l *accessLease) close() {
	l.once.Do(func() {
		l.mu.Lock()
		close(l.done)
		closers := l.closers
		l.closers = nil
		l.mu.Unlock()
		l.r.leaseMu.Lock()
		if l.r.leases[l.sid] == l {
			delete(l.r.leases, l.sid)
		}
		l.r.leaseMu.Unlock()
		for _, f := range closers {
			f()
		}
	})
}

func (r *Relay) lookupLease(sid string) *accessLease {
	r.leaseMu.Lock()
	defer r.leaseMu.Unlock()
	return r.leases[sid]
}

// handleAgentWorkspaceCheck revalidates both the relay credential and current
// device sharing rights for reused channels.
func (r *Relay) handleAgentWorkspaceCheck(w http.ResponseWriter, req *http.Request) {
	if !requireMethod(w, req, http.MethodGet) {
		return
	}
	ns, device, ok := r.authAgentInstance(w, req)
	if !ok {
		return
	}
	l := r.lookupLease(req.URL.Query().Get("session"))
	if l == nil || l.target != ns+"/"+device || l.access.Delegated || l.closed() {
		http.Error(w, "workspace access inactive", http.StatusForbidden)
		return
	}
	a, ok := ResolveAccess(r.ts, l.token)
	if !ok || a.Delegated || a.Namespace != l.access.Namespace {
		http.Error(w, "workspace access inactive", http.StatusForbidden)
		return
	}
	key, auth, _, allowed := r.dialAccessAllowed(a, l.target)
	if !allowed || key != l.target || !auth.Capabilities.Has(sessionauth.UseCapabilities) {
		http.Error(w, "workspace access inactive", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentDelegationCheck lets an agent revalidate a delegated grant after a
// potentially long policy approval.
func (r *Relay) handleAgentDelegationCheck(w http.ResponseWriter, req *http.Request) {
	if !requireMethod(w, req, http.MethodGet) {
		return
	}
	ns, device, ok := r.authAgentInstance(w, req)
	if !ok {
		return
	}
	q := req.URL.Query()
	l := r.lookupLease(q.Get("session"))
	if l == nil || !l.access.Delegated || l.target != ns+"/"+device || l.access.GrantID != q.Get("grant") ||
		l.access.ControllerFingerprint != q.Get("controller_fp") && l.access.ExecOnly == "" || !l.valid() {
		http.Error(w, "delegation inactive", http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
