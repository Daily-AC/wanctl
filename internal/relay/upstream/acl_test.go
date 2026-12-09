package upstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/protocol"
)

func TestStoreInvalidateAccountDisabledAndACL(t *testing.T) {
	var disabled atomic.Bool
	var aclCalls, disableCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Admin-Secret") != "sec" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/admin/tokens/resolve":
			var in struct{ Token string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if disabled.Load() || in.Token != "tok1" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"namespace": "alice"})
		case "/admin/tokens/inspect":
			var in struct{ Token string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if disabled.Load() && in.Token == "tok1" {
				http.Error(w, "account-disabled", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/admin/users/disable":
			disableCalls.Add(1)
			ns := r.URL.Query().Get("namespace")
			if ns != "alice" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var at *time.Time
			if disabled.Load() {
				now := time.Now().UTC()
				at = &now
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"namespace": ns, "disabled": disabled.Load(), "disabled_at": at})
		case "/admin/acl/check":
			aclCalls.Add(1)
			var req protocol.NodeACLCheckRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			allowed := req.CallerNamespace == "bob" && req.TargetNamespace == "alice" && req.Device == "box"
			_ = json.NewEncoder(w).Encode(protocol.NodeACLCheckResponse{Allowed: allowed, Manage: allowed})
		case "/admin/nodes/register-device":
			var req protocol.NodeRegisterDeviceRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(protocol.NodeRegisterDeviceResponse{Created: true})
		case "/admin/devices/resolve-target":
			_ = json.NewEncoder(w).Encode(protocol.NodeResolveTargetResponse{Device: "dev-uuid", Found: true})
		case "/admin/nodes/resolve":
			_ = json.NewEncoder(w).Encode(protocol.NodeResolveResponse{Target: "alice/dev-uuid", NodeID: "ls", NodeURL: "https://ls.example"})
		}
	}))
	defer srv.Close()

	s := New(srv.URL, "sec")

	if ns, ok := s.Resolve("tok1"); !ok || ns != "alice" {
		t.Fatalf("Resolve(tok1) = %q %v", ns, ok)
	}
	if at, found, err := s.AccountDisabled("alice"); err != nil || !found || at != nil {
		t.Fatalf("AccountDisabled(alice) = %v %v %v", at, found, err)
	}
	if manage, ok := s.ACLGrant("bob", "alice", "box"); !ok || !manage {
		t.Fatalf("ACLGrant = %v %v", manage, ok)
	}
	if manage, ok := s.ACLGrant("bob", "alice", "box"); !ok || !manage || aclCalls.Load() != 1 {
		t.Fatalf("expected cached ACL hit, calls=%d", aclCalls.Load())
	}

	// Disable account and push invalidation.
	disabled.Store(true)
	s.Invalidate("alice", "")
	if _, ok := s.Resolve("tok1"); ok {
		t.Fatal("Resolve(tok1) should fail after Invalidate + disable")
	}
	if !s.TokenAccountDisabled("tok1") {
		t.Fatal("TokenAccountDisabled(tok1) = false, want true")
	}
	if at, found, err := s.AccountDisabled("alice"); err != nil || !found || at == nil {
		t.Fatalf("AccountDisabled(alice) after disable = %v %v %v", at, found, err)
	}
	if disableCalls.Load() != 2 {
		t.Fatalf("expected cache bypass after Invalidate, disableCalls=%d", disableCalls.Load())
	}

	// Verify RegisterDevice, ResolveTarget, ResolveNode proxies.
	created, err := s.RegisterDevice(protocol.NodeRegisterDeviceRequest{Namespace: "alice", DeviceID: "dev-uuid", Device: "dev-uuid"})
	if err != nil || !created {
		t.Fatalf("RegisterDevice = %v %v", created, err)
	}
	dev, found, err := s.ResolveTarget("alice", "box")
	if err != nil || !found || dev != "dev-uuid" {
		t.Fatalf("ResolveTarget = %q %v %v", dev, found, err)
	}
	res, code, _, err := s.ResolveNode(protocol.NodeResolveRequest{CallerNamespace: "bob", Target: "alice/box"})
	if err != nil || code != http.StatusOK || res.NodeID != "ls" {
		t.Fatalf("ResolveNode = %+v code=%d err=%v", res, code, err)
	}
}

func TestAccountDisabledFailsClosedOnGeneric503(t *testing.T) {
	var code atomic.Int32
	code.Store(http.StatusServiceUnavailable)
	var body atomic.Value
	body.Store("<html>503 Service Temporarily Unavailable</html>")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := int(code.Load())
		if st == http.StatusOK {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body.Load().(string)))
			return
		}
		http.Error(w, body.Load().(string), st)
	}))
	defer srv.Close()

	s := New(srv.URL, "sec")
	if _, _, err := s.AccountDisabled("alice"); err == nil {
		t.Fatal("AccountDisabled must fail closed on generic HTTP 503")
	}

	// Substring-wrapped 503 from a proxy must also fail closed (exact match required).
	body.Store("proxy wrapper: this admin store cannot disable accounts")
	if _, _, err := s.AccountDisabled("alice"); err == nil {
		t.Fatal("AccountDisabled must fail closed on non-exact 503 body")
	}

	// Empty 200 or JSON missing `disabled` must fail closed.
	code.Store(http.StatusOK)
	for _, payload := range []string{"", "{}"} {
		body.Store(payload)
		if _, _, err := s.AccountDisabled("alice"); err == nil {
			t.Fatalf("AccountDisabled(%q) must fail closed when disabled field is absent", payload)
		}
	}

	code.Store(http.StatusServiceUnavailable)
	body.Store("this admin store cannot disable accounts")
	at, found, err := s.AccountDisabled("alice")
	if err != nil || found || at != nil {
		t.Fatalf("explicit unsupported 503 = (%v, %v, %v), want (nil, false, nil)", at, found, err)
	}
}

func TestStoreInvalidatePreventsStaleCacheWriteback(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
			_ = json.NewEncoder(w).Encode(protocol.NodeACLCheckResponse{Allowed: true, Manage: true})
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.NodeACLCheckResponse{Allowed: false, Manage: false})
	}))
	defer srv.Close()

	s := New(srv.URL, "sec")
	var inflightManage, inflightOK bool
	done := make(chan struct{})
	go func() {
		inflightManage, inflightOK = s.ACLGrant("bob", "alice", "box")
		close(done)
	}()
	<-entered
	// Invalidate arrives while the first upstream ACL query is in flight.
	s.Invalidate("alice", "")
	close(release)
	<-done

	// Even the in-flight call itself must re-query and refuse the stale pre-invalidation allow.
	if inflightOK || inflightManage {
		t.Fatalf("in-flight ACL call returned stale pre-invalidation allow: manage=%v ok=%v", inflightManage, inflightOK)
	}
	// And subsequent calls must not see any stale cached entry.
	if manage, ok := s.ACLGrant("bob", "alice", "box"); ok || manage {
		t.Fatalf("stale pre-invalidation ACL cached: manage=%v ok=%v, want false/false", manage, ok)
	}
}
