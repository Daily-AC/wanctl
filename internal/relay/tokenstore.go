package relay

import (
	"strings"
	"time"

	"wanctl/internal/delegation"
)

// TokenStore resolves an access/registration token to its namespace.
type TokenStore interface {
	Resolve(token string) (namespace string, ok bool)
}

// restrictedToken identifies delegated/scoped credentials that namespace-only
// lookups must refuse by prefix.
func restrictedToken(token string) bool {
	return strings.HasPrefix(token, "wfd_") || strings.HasPrefix(token, delegation.ScopedTokenPrefix)
}

// ResolveAccess preserves device scope when a store supports delegation. Legacy
// Resolve must never accept restricted credentials.
func ResolveAccess(store TokenStore, token string) (delegation.Access, bool) {
	if scoped, ok := store.(interface {
		ResolveAccess(string) (delegation.Access, bool)
	}); ok {
		a, valid := scoped.ResolveAccess(token)
		if !valid || a.Namespace == "" {
			return delegation.Access{}, false
		}
		if restrictedToken(token) && !a.Delegated {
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
	if restrictedToken(token) {
		return delegation.Access{}, false
	}
	ns, ok := store.Resolve(token)
	return delegation.Access{Namespace: ns, CredentialID: HashToken(token)}, ok
}

type envTokenStore map[string]string

// EnvTokenStore builds a static store from "token:ns,token:ns".
func EnvTokenStore(spec string) TokenStore {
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
	if restrictedToken(token) {
		return "", false
	}
	ns, ok := m[token]
	return ns, ok
}
