// Package upstream implements relay token-store abstractions, static/chained
// stores, delegation-aware access resolution, and the caching satellite client.
package upstream

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"wanctl/internal/delegation"
)

// TokenStore resolves an access/registration token to its namespace.
type TokenStore interface {
	Resolve(token string) (namespace string, ok bool)
}

// HashToken returns the canonical SHA-256 hex stored form of a raw token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// RestrictedToken identifies delegated/scoped credentials that namespace-only
// lookups must refuse by prefix.
func RestrictedToken(token string) bool {
	return strings.HasPrefix(token, "wfd_") || strings.HasPrefix(token, delegation.ScopedTokenPrefix)
}

// ResolveAccess preserves device scope when a store supports delegation.
// Legacy Resolve must never accept restricted credentials.
func ResolveAccess(store TokenStore, token string) (delegation.Access, bool) {
	if scoped, ok := store.(interface {
		ResolveAccess(string) (delegation.Access, bool)
	}); ok {
		a, valid := scoped.ResolveAccess(token)
		if !valid || a.Namespace == "" {
			return delegation.Access{}, false
		}
		if RestrictedToken(token) && !a.Delegated {
			return delegation.Access{}, false
		}
		if (a.ExecOnly != "") != strings.HasPrefix(token, delegation.ScopedTokenPrefix) {
			return delegation.Access{}, false
		}
		if a.CredentialID == "" {
			a.CredentialID = HashToken(token)
		}
		// Scoped tokens have no controller binding; all other delegations require one.
		if a.Delegated && (a.GrantID == "" || (a.ControllerFingerprint == "" && a.ExecOnly == "") || len(a.Devices) == 0 || a.ExpiresAt.IsZero() || !time.Now().Before(a.ExpiresAt)) {
			return delegation.Access{}, false
		}
		if a.ExecOnly != "" && (!a.Delegated || len(a.Devices) != 1) {
			return delegation.Access{}, false
		}
		return a, true
	}
	if RestrictedToken(token) {
		return delegation.Access{}, false
	}
	ns, ok := store.Resolve(token)
	return delegation.Access{Namespace: ns, CredentialID: HashToken(token)}, ok
}

type envTokenStore map[string]string

// Env builds a static TokenStore from "token:ns,token:ns".
func Env(spec string) TokenStore {
	m := envTokenStore{}
	for _, pair := range strings.Split(spec, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		if i := strings.LastIndex(pair, ":"); i > 0 {
			m[pair[:i]] = pair[i+1:]
		}
	}
	return m
}

func (m envTokenStore) Resolve(token string) (string, bool) {
	if RestrictedToken(token) {
		return "", false
	}
	ns, ok := m[token]
	return ns, ok
}

// Chain tries each TokenStore in order and returns the first hit.
type Chain []TokenStore

func (c Chain) Resolve(token string) (string, bool) {
	for _, ts := range c {
		if ns, ok := ts.Resolve(token); ok {
			return ns, ok
		}
	}
	return "", false
}

func (c Chain) ResolveAccess(token string) (delegation.Access, bool) {
	for _, ts := range c {
		if access, ok := ResolveAccess(ts, token); ok {
			return access, true
		}
	}
	return delegation.Access{}, false
}

// Store resolves tokens via another relay's admin API (/admin/tokens/resolve
// and /admin/tokens/inspect) with TTL caching for non-delegated credentials.
type Store struct {
	url    string
	secret string
	hc     *http.Client

	mu            sync.Mutex
	gen           uint64
	cache         map[string]entry
	disabledCache map[string]disabledEntry
	aclCache      map[aclCacheKey]aclEntry
}

type entry struct {
	ns     string
	ok     bool
	expiry time.Time
}

type disabledEntry struct {
	at     *time.Time
	found  bool
	expiry time.Time
}

type aclCacheKey struct {
	callerNS string
	targetNS string
	device   string
}

type aclEntry struct {
	allowed bool
	manage  bool
	expiry  time.Time
}

const (
	hitTTL  = 15 * time.Second
	missTTL = 30 * time.Second
)

// New builds a Store resolving against upstreamURL with secret.
func New(upstreamURL, secret string) *Store {
	return &Store{
		url:           strings.TrimRight(upstreamURL, "/"),
		secret:        secret,
		hc:            &http.Client{Timeout: 5 * time.Second},
		cache:         map[string]entry{},
		disabledCache: map[string]disabledEntry{},
		aclCache:      map[aclCacheKey]aclEntry{},
	}
}

func (u *Store) postAdmin(path, token string) (*http.Response, error) {
	body, _ := json.Marshal(map[string]string{"token": token})
	req, err := http.NewRequest(http.MethodPost, u.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Admin-Secret", u.secret)
	req.Header.Set("Content-Type", "application/json")
	return u.hc.Do(req)
}

func (u *Store) cacheGetGen(token string) (entry, bool, uint64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e, hit := u.cache[token]
	return e, hit && time.Now().Before(e.expiry), u.gen
}

func (u *Store) cachePutIfGen(token, ns string, ok bool, ttl time.Duration, gen uint64) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.gen != gen {
		return false
	}
	u.cache[token] = entry{ns: ns, ok: ok, expiry: time.Now().Add(ttl)}
	return true
}

func (u *Store) cacheDelete(token string) {
	u.mu.Lock()
	delete(u.cache, token)
	u.mu.Unlock()
}

// Resolve implements TokenStore.
func (u *Store) Resolve(token string) (string, bool) {
	if RestrictedToken(token) {
		return "", false
	}
	for attempt := range 2 {
		e, hit, gen := u.cacheGetGen(token)
		if hit {
			return e.ns, e.ok
		}
		resp, err := u.postAdmin("/admin/tokens/resolve", token)
		if err != nil {
			return "", false // fail closed without caching transient errors
		}
		ns, ok := "", false
		if resp.StatusCode == http.StatusForbidden {
			resp.Body.Close()
			u.cacheDelete(token)
			return "", false
		}
		if resp.StatusCode == http.StatusOK {
			var out struct{ Namespace string }
			if json.NewDecoder(resp.Body).Decode(&out) == nil && out.Namespace != "" {
				ns, ok = out.Namespace, true
			}
		} else if resp.StatusCode != http.StatusNotFound {
			resp.Body.Close()
			return "", false // 403/5xx: fail closed without caching
		}
		resp.Body.Close()

		ttl := missTTL
		if ok {
			ttl = hitTTL
		}
		if u.cachePutIfGen(token, ns, ok, ttl, gen) {
			return ns, ok
		}
		if !ok {
			return "", false
		}
		if attempt == 1 {
			return "", false // fail closed if invalidated twice across retries
		}
	}
	return "", false
}

// ResolveAccess resolves full or delegated credentials via /admin/tokens/inspect.
// Delegated grants are never cached so revocation propagates via session leases.
func (u *Store) ResolveAccess(token string) (delegation.Access, bool) {
	for attempt := range 2 {
		e, hit, gen := u.cacheGetGen(token)
		if hit && e.ok {
			return delegation.Access{Namespace: e.ns, CredentialID: HashToken(token)}, true
		}
		resp, err := u.postAdmin("/admin/tokens/inspect", token)
		if err != nil {
			return delegation.Access{}, false
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			if RestrictedToken(token) {
				return delegation.Access{}, false
			}
			// Pre-delegation upstream has no /inspect route; fall back for full tokens only.
			ns, ok := u.Resolve(token)
			return delegation.Access{Namespace: ns, CredentialID: HashToken(token)}, ok
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			if resp.StatusCode == http.StatusForbidden {
				u.cacheDelete(token)
			}
			return delegation.Access{}, false
		}
		var a delegation.Access
		decErr := json.NewDecoder(resp.Body).Decode(&a)
		resp.Body.Close()
		if decErr != nil || a.Namespace == "" {
			return delegation.Access{}, false
		}
		if a.CredentialID == "" {
			a.CredentialID = HashToken(token)
		}
		if !a.Delegated {
			if !u.cachePutIfGen(token, a.Namespace, true, hitTTL, gen) {
				if attempt == 0 {
					continue
				}
				return delegation.Access{}, false
			}
		} else {
			u.mu.Lock()
			changed := u.gen != gen
			u.mu.Unlock()
			if changed {
				if attempt == 0 {
					continue
				}
				return delegation.Access{}, false
			}
		}
		return a, true
	}
	return delegation.Access{}, false
}
