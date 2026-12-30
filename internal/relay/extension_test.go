package relay

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wanctl/internal/delegation"
	"wanctl/internal/sessionauth"
)

func TestOnlyOwnerControllerReceivesExtensionRole(t *testing.T) {
	r := New(EnvTokenStore(""))
	defer r.Close()
	r.SetPortalNS("portal")
	owner := delegation.Access{Namespace: "alice"}
	portal := delegation.Access{Namespace: "portal"}
	delegated := testTransportGrant()
	scoped := delegated
	scoped.ExecOnly = "example"
	for _, tc := range []struct {
		caller delegation.Access
		target string
		want   string
	}{
		{owner, "alice/allowed", "controller"},
		{portal, "alice/allowed", ""},
		{portal, "portal/allowed", ""},
		{delegated, "alice/allowed", ""},
		{scoped, "alice/allowed", ""},
	} {
		_, auth, _, ok := r.dialAccessAllowed(tc.caller, tc.target)
		if !ok || auth.ExtensionSource != tc.want {
			t.Fatalf("target %s: dial=%t role=%q, want %q", tc.target, ok, auth.ExtensionSource, tc.want)
		}
	}
}

type revokingAdmin struct {
	AdminStore
	store *transportGrantStore
}

func (a revokingAdmin) RevokeToken(string, int) error {
	a.store.revoke("expired")
	return nil
}

func TestPrimaryTokenRevokeClosesOnlyAffectedLease(t *testing.T) {
	owner := delegation.Access{Namespace: "alice"}
	store := &transportGrantStore{grants: map[string]delegation.Access{"expired": owner, "kept": owner}}
	r := New(store)
	defer r.Close()
	secret := rand.Text() + rand.Text()
	r.SetAdminSecret(secret)
	r.SetAdmin(revokingAdmin{store: store})
	expired := r.beginAccessLease("one", "alice/lab", owner, "expired", sessionauth.FullCapabilities)
	defer expired.close()
	kept := r.beginAccessLease("two", "alice/lab", owner, "kept", sessionauth.FullCapabilities)
	defer kept.close()
	if expired.closed() || kept.closed() {
		t.Fatal("test requires two live owner leases")
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/tokens/revoke", strings.NewReader(`{"namespace":"alice","id":1}`))
	req.Header.Set("X-Admin-Secret", secret)
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !expired.closed() || kept.closed() {
		t.Fatalf("status=%d revoked=%t sibling=%t", rec.Code, expired.closed(), kept.closed())
	}
}
