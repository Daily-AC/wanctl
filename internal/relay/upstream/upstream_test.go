package upstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/delegation"
)

func TestStoreResolveCacheAndRestricted(t *testing.T) {
	var resolveCalls, inspectCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Admin-Secret") != "sec" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch r.URL.Path {
		case "/admin/tokens/resolve":
			resolveCalls.Add(1)
			if in.Token == "good" {
				_ = json.NewEncoder(w).Encode(map[string]string{"namespace": "alice"})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/admin/tokens/inspect":
			inspectCalls.Add(1)
			if in.Token == "wfd_del" {
				_ = json.NewEncoder(w).Encode(delegation.Access{
					Namespace:             "alice",
					Delegated:             true,
					GrantID:               "g1",
					ControllerFingerprint: "fp1",
					Devices:               []delegation.Device{{Namespace: "alice", ID: "box"}},
					ExpiresAt:             time.Now().Add(time.Hour),
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s := New(srv.URL, "sec")
	if _, ok := s.Resolve("wfd_del"); ok || resolveCalls.Load() != 0 {
		t.Fatal("restricted token must be refused before HTTP call")
	}
	if ns, ok := s.Resolve("good"); !ok || ns != "alice" {
		t.Fatalf("Resolve(good) = %q %v", ns, ok)
	}
	if _, ok := s.Resolve("good"); !ok || resolveCalls.Load() != 1 {
		t.Fatalf("expected cached hit, calls=%d", resolveCalls.Load())
	}
	// Delegated credentials must never be cached.
	for range 2 {
		a, ok := ResolveAccess(s, "wfd_del")
		if !ok || !a.Delegated || a.Namespace != "alice" {
			t.Fatalf("ResolveAccess(wfd_del) = %+v %v", a, ok)
		}
	}
	if inspectCalls.Load() != 2 {
		t.Fatalf("delegated inspect cached: calls=%d", inspectCalls.Load())
	}
}

func TestEnvAndChainStores(t *testing.T) {
	c := Chain{Env("a:ns1, wfd_bad:ns1"), Env("b:ns2")}
	if _, ok := c.Resolve("wfd_bad"); ok {
		t.Fatal("Env must refuse restricted prefix")
	}
	if ns, ok := c.Resolve("b"); !ok || ns != "ns2" {
		t.Fatalf("Chain.Resolve = %q %v", ns, ok)
	}
	if a, ok := c.ResolveAccess("a"); !ok || a.Namespace != "ns1" || a.CredentialID != HashToken("a") {
		t.Fatalf("Chain.ResolveAccess = %+v %v", a, ok)
	}
}
