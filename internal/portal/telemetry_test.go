package portal

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/metrics"
)

func TestAdminMetricsAuthMethodAndProxy(t *testing.T) {
	var relayHits atomic.Int64
	s := newTestPortal(func(w http.ResponseWriter, r *http.Request) {
		relayHits.Add(1)
		if r.URL.Path != "/admin/metrics" || r.Header.Get("X-Admin-Secret") != "x" {
			http.NotFound(w, r)
			return
		}
		since := r.URL.Query().Get("since")
		format := r.URL.Query().Get("format")
		if format == "prometheus" {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
			_, _ = w.Write([]byte("# HELP wanctl_sessions_total Total sessions\nwanctl_sessions_total{since=\"" + since + "\"} 7\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"since":        since,
			"format":       format,
			"total_events": 42,
		})
	})
	h := s.Handler()

	// Missing secret -> 403 before relay.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/metrics?since=24h", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing secret = %d, want 403", rec.Code)
	}

	// Wrong secret -> 403 before relay.
	req := httptest.NewRequest(http.MethodGet, "/admin/metrics?since=24h", nil)
	req.Header.Set("X-Admin-Secret", "y")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong secret = %d, want 403", rec.Code)
	}
	if relayHits.Load() != 0 {
		t.Fatalf("unauthorized requests hit relay %d times", relayHits.Load())
	}

	// Non-GET -> 405 with Allow: GET (note securityMiddleware also enforces GET on non-mutation paths).
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequest(method, "https://portal.test/admin/metrics", nil)
		req.Header.Set("X-Admin-Secret", "x")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /admin/metrics = %d, want 405", method, rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != http.MethodGet {
			t.Fatalf("%s /admin/metrics Allow = %q, want GET", method, got)
		}
	}

	// Direct handler call with non-GET also enforces 405.
	directReq := httptest.NewRequest(http.MethodPost, "/admin/metrics", nil)
	directReq.Header.Set("X-Admin-Secret", "x")
	directRec := httptest.NewRecorder()
	s.handleAdminMetrics(directRec, directReq)
	if directRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct POST /admin/metrics = %d, want 405", directRec.Code)
	}

	// JSON format proxy.
	req = httptest.NewRequest(http.MethodGet, "/admin/metrics?since=24h&format=json", nil)
	req.Header.Set("X-Admin-Secret", "x")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/metrics json = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("json Content-Type = %q", ct)
	}
	var jsonOut map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &jsonOut); err != nil {
		t.Fatalf("invalid json response: %v", err)
	}
	if jsonOut["since"] != "24h" || jsonOut["format"] != "json" || jsonOut["total_events"] != float64(42) {
		t.Fatalf("unexpected json body: %+v", jsonOut)
	}

	// Prometheus text format proxy.
	req = httptest.NewRequest(http.MethodGet, "/admin/metrics?since=1h&format=prometheus", nil)
	req.Header.Set("X-Admin-Secret", "x")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/metrics prometheus = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("prometheus Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), `wanctl_sessions_total{since="1h"} 7`) {
		t.Fatalf("unexpected prometheus body: %q", rec.Body.String())
	}

	// Empty AdminSecret on server -> 403 even with empty header.
	noSec := New(Config{RelayAdminURL: "https://relay.test", AdminSecret: ""})
	rec = httptest.NewRecorder()
	noSec.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/metrics", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("empty server adminSecret = %d, want 403", rec.Code)
	}

	// Unwired relay URL with configured secret -> 503.
	unwired := New(Config{RelayAdminURL: "", AdminSecret: "x"})
	req = httptest.NewRequest(http.MethodGet, "/admin/metrics", nil)
	req.Header.Set("X-Admin-Secret", "x")
	rec = httptest.NewRecorder()
	unwired.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired relay = %d, want 503", rec.Code)
	}

	// Relay unreachable -> 502.
	down := New(Config{RelayAdminURL: "https://relay.test", AdminSecret: "x"})
	down.hc = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
	req = httptest.NewRequest(http.MethodGet, "/admin/metrics", nil)
	req.Header.Set("X-Admin-Secret", "x")
	rec = httptest.NewRecorder()
	down.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unreachable relay = %d, want 502", rec.Code)
	}
}

func TestTelemetryPrefGetPostCSRFAndValidation(t *testing.T) {
	var prefCalls atomic.Int64
	var posted map[string]any
	enabled := false
	updatedAt := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

	s := newTestPortal(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/resolve-user":
			_ = json.NewEncoder(w).Encode(map[string]string{"namespace": "bob"})
		case "/admin/telemetry-pref":
			prefCalls.Add(1)
			if r.Header.Get("X-Admin-Secret") != "x" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if r.Method == http.MethodGet {
				if gotNS := r.URL.Query().Get("namespace"); gotNS != "bob" {
					t.Errorf("GET /admin/telemetry-pref namespace = %q, want bob", gotNS)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"enabled":    enabled,
					"updated_at": updatedAt,
				})
				return
			}
			if r.Method == http.MethodPost {
				posted = nil
				if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
					t.Fatal(err)
				}
				if b, ok := posted["enabled"].(bool); ok {
					enabled = b
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"enabled":    enabled,
					"updated_at": updatedAt,
				})
				return
			}
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	})
	h := s.Handler()
	csrf := csrfCookie(t, h)

	// Unauthenticated GET -> 401.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://portal.test/api/telemetry/pref", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/telemetry/pref = %d, want 401", rec.Code)
	}

	// Authenticated GET -> scoped to bob's namespace (ignoring any caller query param).
	req := httptest.NewRequest(http.MethodGet, "https://portal.test/api/telemetry/pref?namespace=alice", nil)
	req.Header.Set("X-User", "bob@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/telemetry/pref = %d: %s", rec.Code, rec.Body.String())
	}
	var gotPref struct {
		Enabled   bool      `json:"enabled"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gotPref); err != nil {
		t.Fatal(err)
	}
	if gotPref.Enabled {
		t.Fatalf("initial enabled = true, want false")
	}

	// POST missing CSRF -> 403 before relay.
	beforeCalls := prefCalls.Load()
	req = httptest.NewRequest(http.MethodPost, "https://portal.test/api/telemetry/pref", strings.NewReader(`{"enabled":true}`))
	req.Header.Set("Origin", "https://portal.test")
	req.Header.Set("X-User", "bob@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || prefCalls.Load() != beforeCalls {
		t.Fatalf("missing CSRF = %d, relay calls = %d", rec.Code, prefCalls.Load()-beforeCalls)
	}

	// POST invalid payloads -> 400 before reaching /admin/telemetry-pref.
	badBodies := []string{
		`{`,
		`{}`,
		`{"enabled":null}`,
		`{"enabled":"true"}`,
		`{"namespace":"alice","enabled":true}`,
		`{"Enabled":true}`,
		`{"enabled":true,"extra":1}`,
	}
	for _, body := range badBodies {
		before := prefCalls.Load()
		req = httptest.NewRequest(http.MethodPost, "https://portal.test/api/telemetry/pref", strings.NewReader(body))
		req.Header.Set("Origin", "https://portal.test")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf.Value)
		req.Header.Set("X-User", "bob@example.com")
		req.AddCookie(csrf)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s = %d, want 400: %s", body, rec.Code, rec.Body.String())
		}
		if prefCalls.Load() != before {
			t.Errorf("bad POST %s hit /admin/telemetry-pref", body)
		}
	}

	// Valid POST -> proxies {"namespace":"bob","enabled":true} to relay.
	req = httptest.NewRequest(http.MethodPost, "https://portal.test/api/telemetry/pref", strings.NewReader(`{"enabled":true}`))
	req.Header.Set("Origin", "https://portal.test")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf.Value)
	req.Header.Set("X-User", "bob@example.com")
	req.AddCookie(csrf)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid POST /api/telemetry/pref = %d: %s", rec.Code, rec.Body.String())
	}
	if posted["namespace"] != "bob" || posted["enabled"] != true {
		t.Fatalf("relay received %+v, want namespace=bob enabled=true", posted)
	}
}

func TestTelemetrySummaryNamespaceScopingAndMethodGuard(t *testing.T) {
	var seenQuery string
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	wantSummary := metrics.StatsSummary{
		Since:                 now.Add(-24 * time.Hour),
		Until:                 now,
		TotalEvents:           18,
		SessionCount:          10,
		SessionOK:             9,
		SessionErr:            1,
		TransferCount:         4,
		BytesRaw:              4096,
		BytesWire:             2048,
		CompressionSavingsPct: 50.0,
		DialMS:                metrics.LatencySummary{Count: 10, P50MS: 12, P95MS: 34, MaxMS: 40},
		FirstByteMS:           metrics.LatencySummary{Count: 10, P50MS: 22, P95MS: 55, MaxMS: 70},
		HedgeSent:             4,
		HedgeWon:              2,
		HedgeWinRatePct:       50.0,
		LANAttempted:          5,
		LANOK:                 4,
		LANSuccessRatePct:     80.0,
	}

	s := newTestPortal(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/resolve-user":
			_ = json.NewEncoder(w).Encode(map[string]string{"namespace": "carol"})
		case "/admin/metrics/summary":
			seenQuery = r.URL.RawQuery
			if gotNS := r.URL.Query().Get("namespace"); gotNS != "carol" {
				t.Errorf("summary namespace = %q, want carol", gotNS)
			}
			_ = json.NewEncoder(w).Encode(wantSummary)
		default:
			http.NotFound(w, r)
		}
	})
	h := s.Handler()
	csrf := csrfCookie(t, h)

	// Unauthenticated -> 401.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://portal.test/api/telemetry/summary", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/telemetry/summary = %d, want 401", rec.Code)
	}

	// POST -> 405 Method Not Allowed.
	req := httptest.NewRequest(http.MethodPost, "https://portal.test/api/telemetry/summary", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://portal.test")
	req.Header.Set("X-CSRF-Token", csrf.Value)
	req.Header.Set("X-User", "carol@example.com")
	req.AddCookie(csrf)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/telemetry/summary = %d, want 405", rec.Code)
	}

	// Default since=24h when omitted.
	req = httptest.NewRequest(http.MethodGet, "https://portal.test/api/telemetry/summary", nil)
	req.Header.Set("X-User", "carol@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/telemetry/summary = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(seenQuery, "namespace=carol") || !strings.Contains(seenQuery, "since=24h") {
		t.Fatalf("unexpected relay summary query: %q", seenQuery)
	}

	// Caller cannot override namespace via query parameter.
	req = httptest.NewRequest(http.MethodGet, "https://portal.test/api/telemetry/summary?namespace=alice&since=6h", nil)
	req.Header.Set("X-User", "carol@example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/telemetry/summary?since=6h = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(seenQuery, "namespace=carol") || !strings.Contains(seenQuery, "since=6h") || strings.Contains(seenQuery, "alice") {
		t.Fatalf("namespace scoping failed, relay query = %q", seenQuery)
	}

	var got metrics.StatsSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.SessionCount != 10 || got.HedgeWinRatePct != 50.0 || got.LANSuccessRatePct != 80.0 {
		t.Fatalf("unexpected summary payload: %+v", got)
	}
}

func TestWebTelemetrySectionAndScriptWiring(t *testing.T) {
	html := readWeb(t, "web/index.html")
	for _, want := range []string{
		`data-s="telemetry"`,
		`id="telSw"`,
		`id="telRefresh"`,
		`metrics.jsonl`,
		`OFF`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("web/index.html missing %q", want)
		}
	}

	js := readWeb(t, "web/app.js")
	for _, want := range []string{
		`/api/telemetry/pref`,
		`/api/telemetry/summary?since=24h`,
		`telemetry: loadTelemetry`,
		`#telSw`,
		`#telRefresh`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("web/app.js missing %q", want)
		}
	}
}
