package relay

import (
	"wanctl/internal/delegation"
	"wanctl/internal/relay/upstream"
)

// TokenStore resolves an access/registration token to its namespace.
type TokenStore = upstream.TokenStore

func restrictedToken(token string) bool { return upstream.RestrictedToken(token) }

// ResolveAccess preserves device scope when a store supports delegation. Legacy
// Resolve must never accept restricted credentials.
func ResolveAccess(store TokenStore, token string) (delegation.Access, bool) {
	return upstream.ResolveAccess(store, token)
}

// EnvTokenStore builds a static store from "token:ns,token:ns".
func EnvTokenStore(spec string) TokenStore { return upstream.Env(spec) }
