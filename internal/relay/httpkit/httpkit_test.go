package httpkit

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequireMethodAndSecret(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/", nil)
	if RequireMethod(rec, req, http.MethodGet, http.MethodPost) {
		t.Fatal("DELETE allowed")
	}
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, POST" {
		t.Fatalf("got %d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	if !RequireMethod(rec, req, http.MethodGet) {
		t.Fatal("GET rejected")
	}

	rec = httptest.NewRecorder()
	if RequireSecret(rec, req, "") || rec.Code != http.StatusForbidden {
		t.Fatalf("empty secret must fail closed, got %d", rec.Code)
	}
	req.Header.Set("X-Admin-Secret", "s3cr3t")
	rec = httptest.NewRecorder()
	if !RequireSecret(rec, req, "s3cr3t") {
		t.Fatal("valid secret rejected")
	}
}

func TestJSONAndQueryHelpers(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/?name=%20alice%20", strings.NewReader(`{"namespace":" acme "}`))
	var peeked map[string]string
	if err := PeekJSONBody(req, &peeked); err != nil || peeked["namespace"] != " acme " {
		t.Fatalf("peek failed: %v %v", peeked, err)
	}
	rec := httptest.NewRecorder()
	ns, ok := DecodeNamespace(rec, req)
	if !ok || ns != "acme" {
		t.Fatalf("DecodeNamespace = %q %v", ns, ok)
	}
	rec = httptest.NewRecorder()
	name, ok := RequireQueryParam(rec, req, "name")
	if !ok || name != "alice" {
		t.Fatalf("RequireQueryParam = %q %v", name, ok)
	}

	rec = httptest.NewRecorder()
	reqBig := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":"1234567890"}`))
	var dst map[string]string
	if err := DecodeJSONLimited(rec, reqBig, 5, &dst); err == nil {
		t.Fatal("expected limit error")
	}
	if err := PeekJSONBody(&http.Request{}, &dst); !errors.Is(err, io.EOF) {
		t.Fatalf("nil body err = %v, want EOF", err)
	}
}

func TestWriteHelpersAndStore(t *testing.T) {
	type iface interface{ Ping() }
	rec := httptest.NewRecorder()
	if _, ok := RequireStore[iface](rec, "nope", "unavailable"); ok || rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("RequireStore = %v %d", ok, rec.Code)
	}

	rec = httptest.NewRecorder()
	WriteJSONNoStore(rec, map[string]int{"x": 1})
	if rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"x":1`) {
		t.Fatalf("unexpected response: %v %q", rec.Header(), rec.Body.String())
	}

	rec = httptest.NewRecorder()
	WriteErrorToken(rec, http.StatusConflict, "busy")
	if rec.Code != http.StatusConflict || rec.Body.String() != "busy" {
		t.Fatalf("WriteErrorToken = %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	WriteJSONOrError(rec, nil, errors.New("boom"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("WriteJSONOrError err = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	WriteStatusOrError(rec, http.StatusNoContent, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("WriteStatusOrError = %d", rec.Code)
	}
}

func TestPublicOriginAndQueryParam(t *testing.T) {
	t.Setenv("WANCTL_PUBLIC_ORIGIN", "https://relay.example.com/")
	if got := PublicOrigin(); got != "https://relay.example.com" {
		t.Fatalf("PublicOrigin = %q", got)
	}
	t.Setenv("WANCTL_PUBLIC_ORIGIN", "ftp://bad.example.com")
	if got := PublicOrigin(); got != "" {
		t.Fatalf("invalid scheme accepted: %q", got)
	}

	cases := []struct {
		raw, key, want string
		ok             bool
	}{
		{"session=abc&role=agent&seq=42", "role", "agent", true},
		{"a=1&b=hello+world%21", "b", "hello world!", true},
		{"bad;k=1&k=2", "k", "2", true},
		{"flag&x=1", "flag", "", true},
		{"k=%ZZ&k=ok", "k", "ok", true},
		{"a=1", "missing", "", false},
	}
	for _, tc := range cases {
		got, ok := QueryParam(tc.raw, tc.key)
		if got != tc.want || ok != tc.ok {
			t.Errorf("QueryParam(%q,%q) = (%q,%v), want (%q,%v)", tc.raw, tc.key, got, ok, tc.want, tc.ok)
		}
	}
}
