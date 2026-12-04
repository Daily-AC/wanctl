package relay

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"wanctl/internal/delegation"
)

// UpstreamTokenStore resolves tokens via another relay's admin API
// (/admin/tokens/resolve and /admin/tokens/inspect) with in-memory caching for
// non-delegated credentials.
type UpstreamTokenStore struct {
	url    string
	secret string
	hc     *http.Client

	mu    sync.Mutex
	cache map[string]upstreamEntry
}

type upstreamEntry struct {
	ns     string
	ok     bool
	expiry time.Time
}

const (
	upstreamHitTTL  = 5 * time.Minute
	upstreamMissTTL = 30 * time.Second
)

// NewUpstreamTokenStore builds a store resolving against upstreamURL with secret.
func NewUpstreamTokenStore(upstreamURL, secret string) *UpstreamTokenStore {
	return &UpstreamTokenStore{
		url:    upstreamURL,
		secret: secret,
		hc:     &http.Client{Timeout: 5 * time.Second},
		cache:  map[string]upstreamEntry{},
	}
}

func (u *UpstreamTokenStore) postAdmin(path, token string) (*http.Response, error) {
	body, _ := json.Marshal(map[string]string{"token": token})
	req, err := http.NewRequest(http.MethodPost, u.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Admin-Secret", u.secret)
	req.Header.Set("Content-Type", "application/json")
	return u.hc.Do(req)
}

func (u *UpstreamTokenStore) cacheGet(token string) (upstreamEntry, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e, hit := u.cache[token]
	return e, hit && time.Now().Before(e.expiry)
}

func (u *UpstreamTokenStore) cachePut(token, ns string, ok bool, ttl time.Duration) {
	u.mu.Lock()
	u.cache[token] = upstreamEntry{ns: ns, ok: ok, expiry: time.Now().Add(ttl)}
	u.mu.Unlock()
}

// Resolve implements TokenStore.
func (u *UpstreamTokenStore) Resolve(token string) (string, bool) {
	if restrictedToken(token) {
		return "", false
	}
	if e, hit := u.cacheGet(token); hit {
		return e.ns, e.ok
	}
	resp, err := u.postAdmin("/admin/tokens/resolve", token)
	if err != nil {
		return "", false // fail closed without caching transient errors
	}
	defer resp.Body.Close()

	ns, ok := "", false
	if resp.StatusCode == http.StatusOK {
		var out struct{ Namespace string }
		if json.NewDecoder(resp.Body).Decode(&out) == nil && out.Namespace != "" {
			ns, ok = out.Namespace, true
		}
	} else if resp.StatusCode != http.StatusNotFound {
		return "", false // 403/5xx: fail closed without caching
	}

	ttl := upstreamMissTTL
	if ok {
		ttl = upstreamHitTTL
	}
	u.cachePut(token, ns, ok, ttl)
	return ns, ok
}

// ChainTokenStore tries each store in order and returns the first hit.
type ChainTokenStore []TokenStore

func (c ChainTokenStore) Resolve(token string) (string, bool) {
	for _, ts := range c {
		if ns, ok := ts.Resolve(token); ok {
			return ns, ok
		}
	}
	return "", false
}

func (c ChainTokenStore) ResolveAccess(token string) (delegation.Access, bool) {
	for _, ts := range c {
		if access, ok := ResolveAccess(ts, token); ok {
			return access, true
		}
	}
	return delegation.Access{}, false
}

// Delegated grants are never cached so revocation propagates via session leases.
func (u *UpstreamTokenStore) ResolveAccess(token string) (delegation.Access, bool) {
	if e, hit := u.cacheGet(token); hit && e.ok {
		return delegation.Access{Namespace: e.ns, CredentialID: HashToken(token)}, true
	}
	resp, err := u.postAdmin("/admin/tokens/inspect", token)
	if err != nil {
		return delegation.Access{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		if restrictedToken(token) {
			return delegation.Access{}, false
		}
		// Pre-delegation upstream has no /inspect route; fall back for full tokens only.
		ns, ok := u.Resolve(token)
		return delegation.Access{Namespace: ns, CredentialID: HashToken(token)}, ok
	}
	if resp.StatusCode != http.StatusOK {
		return delegation.Access{}, false
	}
	var a delegation.Access
	if json.NewDecoder(resp.Body).Decode(&a) != nil || a.Namespace == "" {
		return delegation.Access{}, false
	}
	if a.CredentialID == "" {
		a.CredentialID = HashToken(token)
	}
	if !a.Delegated {
		u.cachePut(token, a.Namespace, true, upstreamHitTTL)
	}
	return a, true
}
