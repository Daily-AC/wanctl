package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/httpstream"
	"wanctl/internal/limits"
	"wanctl/internal/metrics"
)

type memTelemetryStore struct {
	mu       sync.Mutex
	events   map[string]metrics.Event // key: ns + "/" + event_id
	prefs    map[string]TelemetryPref
	users    map[string]bool
	sweeps   int
	lastNow  time.Time
	contacts []ConfirmedContactRecipient
}

func newMemTelemetryStore(users ...string) *memTelemetryStore {
	u := map[string]bool{}
	for _, ns := range users {
		u[ns] = true
	}
	return &memTelemetryStore{
		events: map[string]metrics.Event{},
		prefs:  map[string]TelemetryPref{},
		users:  u,
	}
}

// Embed AdminStore so existing AdminStore methods remain decoupled.
type memTelemetryAdmin struct {
	AdminStore
	*memTelemetryStore
}

func (m *memTelemetryStore) IngestTelemetry(_ context.Context, namespace, _ string, events []metrics.Event) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inserted := 0
	for _, ev := range events {
		k := namespace + "/" + ev.ID
		if _, exists := m.events[k]; exists {
			continue
		}
		m.events[k] = ev
		inserted++
	}
	return inserted, nil
}

func (m *memTelemetryStore) GetTelemetryPref(_ context.Context, namespace string) (TelemetryPref, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.prefs[namespace]
	return p, ok, nil
}

func (m *memTelemetryStore) SetTelemetryPref(_ context.Context, namespace string, enabled bool, updatedAt time.Time, force bool) (TelemetryPref, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.users[namespace] {
		return TelemetryPref{}, ErrNoSuchUser
	}
	cur := m.prefs[namespace]
	if force || cur.UpdatedAt == nil || !updatedAt.Before(*cur.UpdatedAt) {
		ts := updatedAt.UTC()
		cur = TelemetryPref{Enabled: enabled, UpdatedAt: &ts}
		m.prefs[namespace] = cur
	}
	return cur, nil
}

func (m *memTelemetryStore) QueryTelemetryMetrics(_ context.Context, namespace string, since, now time.Time) (TelemetryMetricsReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var filtered []metrics.Event
	nsSet := map[string]bool{}
	byGroup := map[string]TelemetryGroupStats{}
	byPath := map[string]TelemetryPathStats{}
	byRelay := map[string]TelemetryRelayStats{}

	for k, ev := range m.events {
		evNS, _, _ := strings.Cut(k, "/")
		if namespace != "" && evNS != namespace {
			continue
		}
		ts := ev.TS.UTC()
		if ts.Before(since.UTC()) || ts.After(now.UTC()) {
			continue
		}
		nsSet[evNS] = true
		filtered = append(filtered, ev)

		gs := byGroup[ev.Group]
		gs.Count++
		if ev.IsOK() {
			gs.OKCount++
		}
		if ev.Group == metrics.GroupTransfer && ev.Transfer != nil {
			gs.BytesRaw += ev.Transfer.BytesRaw
			gs.BytesWire += ev.Transfer.BytesWire
			gs.DurationMS += ev.Transfer.DurationMS
			gs.HedgeSent += int64(ev.Transfer.HedgeSent)
			gs.HedgeWon += int64(ev.Transfer.HedgeWon)
		}
		if ev.Group == metrics.GroupRouting && ev.Routing != nil && ev.Routing.LANAttempted {
			gs.LANAttempted++
			if ev.Routing.LANOK {
				gs.LANOK++
			}
		}
		byGroup[ev.Group] = gs

		if p := ev.Path(); p != "" {
			ps := byPath[p]
			ps.Count++
			if ev.IsOK() {
				ps.OKCount++
			}
			if ev.Group == metrics.GroupTransfer && ev.Transfer != nil {
				ps.BytesRaw += ev.Transfer.BytesRaw
				ps.BytesWire += ev.Transfer.BytesWire
				ps.DurationMS += ev.Transfer.DurationMS
			}
			byPath[p] = ps
		}
		if rid := ev.RelayID(); rid != "" {
			rs := byRelay[rid]
			rs.Count++
			if ev.IsOK() {
				rs.OKCount++
			}
			if ev.Routing != nil && ev.Routing.LANAttempted {
				rs.LANAttempted++
				if ev.Routing.LANOK {
					rs.LANOK++
				}
			}
			byRelay[rid] = rs
		}
	}

	return TelemetryMetricsReport{
		StatsSummary:     metrics.ComputeStats(filtered, since, now),
		Namespace:        namespace,
		ActiveNamespaces: len(nsSet),
		ByGroup:          byGroup,
		ByPath:           byPath,
		ByRelay:          byRelay,
	}, nil
}

func (m *memTelemetryStore) SweepTelemetryRetention(_ context.Context, now time.Time) (int64, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweeps++
	m.lastNow = now
	cutoff := now.UTC().Add(-telemetryRetentionEvents)
	var deleted int64
	for k, ev := range m.events {
		if ev.TS.UTC().Before(cutoff) {
			delete(m.events, k)
			deleted++
		}
	}
	return deleted, 0, nil
}

func (m *memTelemetryStore) ListConfirmedContactEmails() ([]ConfirmedContactRecipient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ConfirmedContactRecipient, len(m.contacts))
	copy(out, m.contacts)
	return out, nil
}

func makeSampleTelemetryEvents(base time.Time) []metrics.Event {
	ok := true
	return []metrics.Event{
		{
			ID: "ev-sess-1", TS: base.Add(-10 * time.Minute), Group: metrics.GroupSession,
			Role: metrics.RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.32.0",
			Session: &metrics.SessionEvent{
				Path: metrics.PathRelayHTTP, ProxyUsed: false, PoolHit: false,
				ResolveMS: 12, DialMS: 45, TLSMS: 65, FirstByteMS: 120,
			},
		},
		{
			ID: "ev-sess-2", TS: base.Add(-9 * time.Minute), Group: metrics.GroupSession,
			Role: metrics.RoleClient, OS: "linux", Arch: "amd64", Ver: "v0.32.0",
			Session: &metrics.SessionEvent{
				Path: metrics.PathRelayWS, ProxyUsed: false, PoolHit: false,
				ResolveMS: 8, DialMS: 90, TLSMS: 110, FirstByteMS: 200,
				ErrStage: metrics.ErrStageRPC, ErrCode: "timeout",
			},
		},
		{
			ID: "ev-xfer-1", TS: base.Add(-8 * time.Minute), Group: metrics.GroupTransfer,
			Role: metrics.RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.32.0",
			Transfer: &metrics.TransferEvent{
				Dir: metrics.DirDown, Path: metrics.PathRelayHTTP,
				BytesRaw: 8_000_000, BytesWire: 4_000_000, Compressed: true,
				DurationMS: 2000, ChunkMin: 262144, ChunkMax: 1048576, ChunkCount: 16,
				P50ChunkMS: 100, P95ChunkMS: 250, MaxChunkMS: 300,
				RetryCount: 1, HedgeSent: 2, HedgeWon: 1, LaneResets: 0,
			},
		},
		{
			ID: "ev-life-1", TS: base.Add(-7 * time.Minute), Group: metrics.GroupLifecycle,
			Role: metrics.RoleAgent, OS: "linux", Arch: "amd64", Ver: "v0.32.0",
			Lifecycle: &metrics.LifecycleEvent{
				ReconnectReason: "eof", OfflineDurationMS: 1500,
				UpdateFrom: "v0.31.0", UpdateTo: "v0.32.0", UpdateOK: &ok,
				RSSMB: 24.5, Goroutines: 18,
			},
		},
		{
			ID: "ev-route-1", TS: base.Add(-6 * time.Minute), Group: metrics.GroupRouting,
			Role: metrics.RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.32.0",
			Routing: &metrics.RoutingEvent{
				RelayID: "tchk", ProbeRTTMS: 38, LANAttempted: true, LANOK: true, LANProbeMS: 15,
			},
		},
	}
}

func TestBodyCapForTelemetryAndDiag(t *testing.T) {
	if got := bodyCapFor("/metrics/ingest"); got != limits.RelayMetricsBodyBytes {
		t.Fatalf("bodyCapFor(/metrics/ingest) = %d, want %d", got, limits.RelayMetricsBodyBytes)
	}
	if got := bodyCapFor("/admin/metrics/ingest"); got != limits.RelayMetricsBodyBytes {
		t.Fatalf("bodyCapFor(/admin/metrics/ingest) = %d, want %d", got, limits.RelayMetricsBodyBytes)
	}
	if got := bodyCapFor("/diag/up"); got != diagMaxBytes+4096 {
		t.Fatalf("bodyCapFor(/diag/up) = %d, want %d", got, diagMaxBytes+4096)
	}
}

func TestMetricsIngestAuthStrictValidationAndIdempotency(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clk := httpstream.NewSimClock(base)
	store := newMemTelemetryStore("alice")
	r := New(EnvTokenStore("tok-alice:alice,tok-portal:portal"))
	r.SetClock(clk)
	r.SetPortalNS("portal")
	r.SetAdminSecret("secret")
	r.SetAdmin(&memTelemetryAdmin{memTelemetryStore: store})
	defer r.Close()

	h := r.Handler()
	postIngest := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/metrics/ingest", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Auth & method checks.
	if rec := postIngest("", `{"events":[]}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}
	if rec := postIngest("wfd_delegated", `{"events":[]}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("delegated token status = %d, want 401", rec.Code)
	}
	if rec := postIngest("wfs_scoped", `{"events":[]}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("scoped token status = %d, want 401", rec.Code)
	}
	if rec := postIngest("tok-portal", `{"events":[]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("portal ns status = %d, want 403", rec.Code)
	}
	getReq := httptest.NewRequest(http.MethodGet, "/metrics/ingest", nil)
	getReq.Header.Set("Authorization", "Bearer tok-alice")
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /metrics/ingest status = %d, want 405", getRec.Code)
	}

	// Strict validation rejects missing events, unknown fields, forbidden content/IPs, >200 events.
	badPayloads := []struct {
		name string
		body string
	}{
		{"missing events", `{}`},
		{"unknown outer field", `{"events":[],"extra":1}`},
		{"unknown inner field", `{"events":[{"id":"e1","ts":"2026-12-07T11:50:00Z","group":"session","role":"client","os":"darwin","arch":"arm64","ver":"v0.32.0","session":{"path":"relay-http","secret":"leak"}}]}`},
		{"embedded ipv4 in err_code", `{"events":[{"id":"e1","ts":"2026-12-07T11:50:00Z","group":"session","role":"client","os":"darwin","arch":"arm64","ver":"v0.32.0","session":{"path":"relay-http","err_stage":"dial","err_code":"192.168.1.5"}}]}`},
		{"ip in relay_id", `{"events":[{"id":"e1","ts":"2026-12-07T11:50:00Z","group":"routing","role":"client","os":"darwin","arch":"arm64","ver":"v0.32.0","routing":{"relay_id":"10.0.0.1","probe_rtt_ms":10}}]}`},
		{"forbidden token prefix", `{"events":[{"id":"e1","ts":"2026-12-07T11:50:00Z","group":"session","role":"client","os":"darwin","arch":"arm64","ver":"wanctl_abc","session":{"path":"relay-http"}}]}`},
		{"forbidden device_id path", `{"device_id":"/etc/passwd","events":[]}`},
	}
	for _, tc := range badPayloads {
		if rec := postIngest("tok-alice", tc.body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d (%s), want 400", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 201 events exceeds MaxBatchEvents (200).
	overBatch := make([]metrics.Event, metrics.MaxBatchEvents+1)
	for i := range overBatch {
		overBatch[i] = metrics.Event{
			ID: "ev-over-" + string(rune('a'+i%26)) + "-" + string(rune('0'+i/26)),
			TS: base, Group: metrics.GroupLifecycle, Role: metrics.RoleAgent,
			OS: "linux", Arch: "amd64", Ver: "v0.32.0",
			Lifecycle: &metrics.LifecycleEvent{Goroutines: 5},
		}
	}
	rawOver, _ := json.Marshal(map[string]any{"events": overBatch})
	if rec := postIngest("tok-alice", string(rawOver)); rec.Code != http.StatusBadRequest {
		t.Fatalf("201 events status = %d, want 400", rec.Code)
	}

	// Body > 256 KiB triggers 413 Request Entity Too Large.
	oversized := `{"device_id":"d1","events":[],"pad":"` + strings.Repeat("x", int(limits.RelayMetricsBodyBytes)) + `"}`
	if rec := postIngest("tok-alice", oversized); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", rec.Code)
	}

	// Valid batch ingest + idempotent retry + throttled sweep.
	sample := makeSampleTelemetryEvents(base)
	rawSample, _ := json.Marshal(map[string]any{"device_id": "dev-1", "events": sample})
	rec := postIngest("tok-alice", string(rawSample))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid ingest status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var res struct {
		Accepted int `json:"accepted"`
		Inserted int `json:"inserted"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Accepted != len(sample) || res.Inserted != len(sample) {
		t.Fatalf("ingest resp = %+v, want accepted=%d inserted=%d", res, len(sample), len(sample))
	}
	if store.sweeps != 1 {
		t.Fatalf("initial sweep count = %d, want 1", store.sweeps)
	}

	// Retry same events: inserted must be 0, and throttled sweep must not re-run yet.
	clk.Advance(10 * time.Minute)
	rec2 := postIngest("tok-alice", string(rawSample))
	if rec2.Code != http.StatusOK {
		t.Fatalf("retry ingest status = %d, want 200", rec2.Code)
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Accepted != len(sample) || res.Inserted != 0 {
		t.Fatalf("retry resp = %+v, want accepted=%d inserted=0", res, len(sample))
	}
	if store.sweeps != 1 {
		t.Fatalf("throttled sweep re-ran early: count = %d, want 1", store.sweeps)
	}

	// Advance >= 1 hour: next ingest triggers retention sweep again.
	clk.Advance(time.Hour)
	rec3 := postIngest("tok-alice", `{"events":[]}`)
	if rec3.Code != http.StatusOK {
		t.Fatalf("empty ingest status = %d, want 200", rec3.Code)
	}
	if store.sweeps != 2 {
		t.Fatalf("sweep count after 1h = %d, want 2", store.sweeps)
	}
}

func TestMetricsIngestSatelliteAndNoDB(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	sample := makeSampleTelemetryEvents(base)
	sample[len(sample)-1].Routing.LANDetail = &metrics.LANDetail{TicketMS: 10, DirectMS: 5, DialAttempts: 1, AckOK: true}
	rawSample, _ := json.Marshal(map[string]any{"device_id": "dev-sat", "events": sample})

	// 1. DB-less without upstream returns 204 No Content.
	satNoUp := New(EnvTokenStore("tok-alice:alice"))
	satNoUp.SetUpstreamRelay("", "")
	defer satNoUp.Close()
	req := httptest.NewRequest(http.MethodPost, "/metrics/ingest", bytes.NewReader(rawSample))
	req.Header.Set("Authorization", "Bearer tok-alice")
	rec := httptest.NewRecorder()
	satNoUp.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DB-less no-upstream status = %d, want 204", rec.Code)
	}

	// 2. DB-less satellite forwards to upstream /admin/metrics/ingest with X-Admin-Secret.
	upStore := newMemTelemetryStore("alice")
	up := New(EnvTokenStore("tok-alice:alice"))
	// Keep the fixed sample inside the upstream's seven-day retention window.
	up.SetClock(httpstream.NewSimClock(base))
	up.SetAdminSecret("shared-secret")
	up.SetAdmin(&memTelemetryAdmin{memTelemetryStore: upStore})
	defer up.Close()
	upSrv := httptest.NewServer(up.Handler())
	defer upSrv.Close()

	sat := New(EnvTokenStore("tok-alice:alice"))
	sat.SetUpstreamRelay(upSrv.URL, "shared-secret")
	defer sat.Close()

	req2 := httptest.NewRequest(http.MethodPost, "/metrics/ingest", bytes.NewReader(rawSample))
	req2.Header.Set("Authorization", "Bearer tok-alice")
	rec2 := httptest.NewRecorder()
	sat.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("satellite forward status = %d (%s), want 200", rec2.Code, rec2.Body.String())
	}
	if len(upStore.events) != len(sample) {
		t.Fatalf("upstream stored %d events, want %d", len(upStore.events), len(sample))
	}

	if got := upStore.events["alice/ev-route-1"].Routing; got == nil || got.LANDetail == nil || !got.LANDetail.AckOK {
		t.Fatal("capable upstream lost extended routing data")
	}

	// A satellite that accepts details locally must strip them when forwarding
	// to a strict legacy primary, including a primary that rejects HEAD.
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(req.Body)
		if err != nil || bytes.Contains(raw, []byte("lan_detail")) || !bytes.Contains(raw, []byte("ev-route-1")) {
			t.Error("legacy upstream did not receive a compatible event")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer legacy.Close()
	sat.SetUpstreamRelay(legacy.URL, "shared-secret")
	reqLegacy := httptest.NewRequest(http.MethodPost, "/metrics/ingest", bytes.NewReader(rawSample))
	reqLegacy.Header.Set("Authorization", "Bearer tok-alice")
	recLegacy := httptest.NewRecorder()
	sat.Handler().ServeHTTP(recLegacy, reqLegacy)
	if recLegacy.Code != http.StatusAccepted {
		t.Fatalf("legacy upstream status=%d", recLegacy.Code)
	}

	// 3. DB-less satellite returns 204 if upstream returns 404 (older v0.31.0 upstream).
	oldUp := httptest.NewServer(http.NotFoundHandler())
	defer oldUp.Close()
	satOld := New(EnvTokenStore("tok-alice:alice"))
	satOld.SetUpstreamRelay(oldUp.URL, "shared-secret")
	defer satOld.Close()

	req3 := httptest.NewRequest(http.MethodPost, "/metrics/ingest", bytes.NewReader(rawSample))
	req3.Header.Set("Authorization", "Bearer tok-alice")
	rec3 := httptest.NewRecorder()
	satOld.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusNoContent {
		t.Fatalf("satellite old-upstream status = %d, want 204", rec3.Code)
	}
}

func TestTelemetryPrefEndpointsAndSatelliteForwarding(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clk := httpstream.NewSimClock(base)
	store := newMemTelemetryStore("alice")
	r := New(EnvTokenStore("tok-alice:alice,tok-portal:portal"))
	r.SetClock(clk)
	r.SetPortalNS("portal")
	r.SetAdminSecret("adm-sec")
	r.SetAdmin(&memTelemetryAdmin{memTelemetryStore: store})
	defer r.Close()
	h := r.Handler()

	// Unauthenticated / portal rejection.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/u/telemetry-pref", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /u/telemetry-pref = %d, want 401", rec.Code)
	}
	reqPortal := httptest.NewRequest(http.MethodGet, "/u/telemetry-pref", nil)
	reqPortal.Header.Set("Authorization", "Bearer tok-portal")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqPortal)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("portal GET /u/telemetry-pref = %d, want 403", rec.Code)
	}

	// Initial GET defaults to enabled=false, updated_at omitted.
	reqGet := httptest.NewRequest(http.MethodGet, "/u/telemetry-pref", nil)
	reqGet.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /u/telemetry-pref = %d, want 200", rec.Code)
	}
	var pref TelemetryPref
	if err := json.Unmarshal(rec.Body.Bytes(), &pref); err != nil {
		t.Fatal(err)
	}
	if pref.Enabled || pref.UpdatedAt != nil {
		t.Fatalf("initial pref = %+v, want enabled=false updated_at=nil", pref)
	}

	// User POST enables telemetry.
	reqPost := httptest.NewRequest(http.MethodPost, "/u/telemetry-pref", strings.NewReader(`{"enabled":true}`))
	reqPost.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqPost)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /u/telemetry-pref = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pref); err != nil {
		t.Fatal(err)
	}
	if !pref.Enabled || pref.UpdatedAt == nil || !pref.UpdatedAt.Equal(base) {
		t.Fatalf("after enable pref = %+v, want enabled=true at %v", pref, base)
	}

	// Portal/admin toggles OFF later -> newest wins.
	clk.Advance(time.Minute)
	reqAdm := httptest.NewRequest(http.MethodPost, "/admin/telemetry-pref", strings.NewReader(`{"namespace":"alice","enabled":false}`))
	reqAdm.Header.Set("X-Admin-Secret", "adm-sec")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqAdm)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/telemetry-pref = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pref); err != nil {
		t.Fatal(err)
	}
	if pref.Enabled || pref.UpdatedAt == nil || !pref.UpdatedAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("after admin disable pref = %+v", pref)
	}

	// Older offline CLI timestamp MUST NOT override newer portal OFF state.
	olderBody, _ := json.Marshal(map[string]any{
		"enabled":    true,
		"updated_at": base.Add(10 * time.Second),
	})
	reqStale := httptest.NewRequest(http.MethodPost, "/u/telemetry-pref", bytes.NewReader(olderBody))
	reqStale.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqStale)
	if rec.Code != http.StatusOK {
		t.Fatalf("stale POST /u/telemetry-pref = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pref); err != nil {
		t.Fatal(err)
	}
	if pref.Enabled {
		t.Fatalf("stale offline timestamp overrode newer portal OFF state: %+v", pref)
	}

	// Satellite forwarding for /u/telemetry-pref when r.admin == nil.
	upSrv := httptest.NewServer(h)
	defer upSrv.Close()
	sat := New(EnvTokenStore("tok-alice:alice"))
	sat.SetUpstreamRelay(upSrv.URL, "adm-sec")
	defer sat.Close()

	satPost := httptest.NewRequest(http.MethodPost, "/u/telemetry-pref", strings.NewReader(`{"enabled":true}`))
	satPost.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	sat.Handler().ServeHTTP(rec, satPost)
	if rec.Code != http.StatusOK {
		t.Fatalf("satellite POST /u/telemetry-pref = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	satGet := httptest.NewRequest(http.MethodGet, "/u/telemetry-pref", nil)
	satGet.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	sat.Handler().ServeHTTP(rec, satGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("satellite GET /u/telemetry-pref = %d, want 200", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pref); err != nil || !pref.Enabled {
		t.Fatalf("satellite GET pref = %+v (err=%v), want enabled=true", pref, err)
	}

	// DB-less without upstream returns 503.
	satNoUp := New(EnvTokenStore("tok-alice:alice"))
	satNoUp.SetUpstreamRelay("", "")
	defer satNoUp.Close()
	reqNoUp := httptest.NewRequest(http.MethodGet, "/u/telemetry-pref", nil)
	reqNoUp.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	satNoUp.Handler().ServeHTTP(rec, reqNoUp)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("DB-less no-upstream /u/telemetry-pref = %d, want 503", rec.Code)
	}
}

func TestAdminMetricsJSONPrometheusAndSummary(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clk := httpstream.NewSimClock(base)
	store := newMemTelemetryStore("alice", "bob")
	_, _ = store.IngestTelemetry(context.Background(), "alice", "d1", makeSampleTelemetryEvents(base))
	_, _ = store.IngestTelemetry(context.Background(), "bob", "d2", []metrics.Event{
		{
			ID: "bob-1", TS: base.Add(-5 * time.Minute), Group: metrics.GroupSession,
			Role: metrics.RoleClient, OS: "windows", Arch: "amd64", Ver: "v0.32.0",
			Session: &metrics.SessionEvent{Path: metrics.PathLAN, DialMS: 12, TLSMS: 20, FirstByteMS: 30},
		},
	})

	r := New(EnvTokenStore("tok:alice"))
	r.SetClock(clk)
	r.SetAdminSecret("adm-sec")
	r.SetAdmin(&memTelemetryAdmin{memTelemetryStore: store})
	defer r.Close()
	h := r.Handler()

	// Auth & validation checks.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/metrics", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauth /admin/metrics = %d, want 403", rec.Code)
	}

	for _, badURL := range []string{"/admin/metrics?format=xml", "/admin/metrics?since=bad", "/admin/metrics?since=-1h", "/admin/metrics/summary"} {
		req := httptest.NewRequest(http.MethodGet, badURL, nil)
		req.Header.Set("X-Admin-Secret", "adm-sec")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", badURL, rec.Code)
		}
	}

	// Fleet JSON report.
	reqJSON := httptest.NewRequest(http.MethodGet, "/admin/metrics?since=24h&format=json", nil)
	reqJSON.Header.Set("X-Admin-Secret", "adm-sec")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqJSON)
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/metrics json = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var report TelemetryMetricsReport
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.TotalEvents != 6 || report.ActiveNamespaces != 2 || report.SessionCount != 3 || report.SessionOK != 2 || report.SessionErr != 1 {
		t.Fatalf("unexpected fleet report: %+v", report)
	}
	if report.BytesRaw != 8_000_000 || report.BytesWire != 4_000_000 || report.HedgeSent != 2 || report.HedgeWon != 1 || report.LANOK != 1 {
		t.Fatalf("unexpected transfer/routing stats: %+v", report.StatsSummary)
	}

	// Prometheus text format.
	reqProm := httptest.NewRequest(http.MethodGet, "/admin/metrics?since=7d&format=prometheus", nil)
	reqProm.Header.Set("X-Admin-Secret", "adm-sec")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqProm)
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/metrics prometheus = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("prometheus Content-Type = %q", ct)
	}
	body := rec.Body.String()
	for _, needle := range []string{
		"wanctl_telemetry_events_total 6",
		"wanctl_telemetry_active_namespaces 2",
		`wanctl_telemetry_sessions_total{status="ok"} 2`,
		"wanctl_telemetry_transfer_bytes_raw_total 8000000",
		`wanctl_telemetry_errors_total{err_code="timeout"} 1`,
	} {
		if !strings.Contains(body, needle) {
			t.Fatalf("prometheus output missing %q:\n%s", needle, body)
		}
	}

	// Namespace-scoped summary.
	reqSum := httptest.NewRequest(http.MethodGet, "/admin/metrics/summary?namespace=bob&since=24h", nil)
	reqSum.Header.Set("X-Admin-Secret", "adm-sec")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqSum)
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/metrics/summary = %d, want 200", rec.Code)
	}
	var sum metrics.StatsSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if sum.TotalEvents != 1 || sum.SessionCount != 1 || sum.SessionOK != 1 {
		t.Fatalf("bob summary = %+v, want 1 session ok", sum)
	}
}

func TestAdminConfirmedContactEmailsEndpoint(t *testing.T) {
	store := newMemTelemetryStore("alice")
	store.contacts = []ConfirmedContactRecipient{
		{Namespace: "alice", Provider: "github", Subject: "1", Name: "Alice", Address: "alice@example.com"},
	}
	r := New(EnvTokenStore("tok:alice"))
	r.SetAdminSecret("adm-sec")
	r.SetAdmin(&memTelemetryAdmin{memTelemetryStore: store})
	defer r.Close()
	h := r.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/contact-emails/confirmed", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauth /admin/contact-emails/confirmed = %d, want 403", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/contact-emails/confirmed", nil)
	req.Header.Set("X-Admin-Secret", "adm-sec")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/admin/contact-emails/confirmed = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var out struct {
		Recipients []ConfirmedContactRecipient `json:"recipients"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Recipients) != 1 || out.Recipients[0].Address != "alice@example.com" {
		t.Fatalf("recipients = %+v", out.Recipients)
	}
}

func TestDiagUpAndDownEndpoints(t *testing.T) {
	r := New(EnvTokenStore("tok-alice:alice"))
	defer r.Close()
	h := r.Handler()

	// Unauthenticated checks.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/diag/up", strings.NewReader("abc")))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST /diag/up = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/diag/down?bytes=64", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /diag/down = %d, want 401", rec.Code)
	}

	// Valid /diag/up up to 2 MiB.
	payload := bytes.Repeat([]byte("A"), 64<<10)
	reqUp := httptest.NewRequest(http.MethodPost, "/diag/up", bytes.NewReader(payload))
	reqUp.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqUp)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /diag/up = %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var upOut struct {
		Bytes int64 `json:"bytes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &upOut); err != nil || upOut.Bytes != int64(len(payload)) {
		t.Fatalf("diag/up resp = %+v (err=%v), want bytes=%d", upOut, err, len(payload))
	}

	// /diag/up rejects > 2 MiB.
	tooBig := bytes.Repeat([]byte("B"), int(diagMaxBytes)+1)
	reqBig := httptest.NewRequest(http.MethodPost, "/diag/up", bytes.NewReader(tooBig))
	reqBig.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqBig)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized /diag/up = %d, want 413", rec.Code)
	}

	// /diag/down default, clamped, deterministic, and invalid bytes.
	reqBad := httptest.NewRequest(http.MethodGet, "/diag/down?bytes=abc", nil)
	reqBad.Header.Set("Authorization", "Bearer tok-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqBad)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid bytes /diag/down = %d, want 400", rec.Code)
	}

	getDown := func(q string) []byte {
		req := httptest.NewRequest(http.MethodGet, "/diag/down"+q, nil)
		req.Header.Set("Authorization", "Bearer tok-alice")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /diag/down%s = %d, want 200", q, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		b, err := io.ReadAll(rec.Body)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		return b
	}

	if got := getDown(""); int64(len(got)) != diagDefaultDownBytes {
		t.Fatalf("default /diag/down len = %d, want %d", len(got), diagDefaultDownBytes)
	}
	if got := getDown("?bytes=0"); len(got) != 1 {
		t.Fatalf("clamped min /diag/down len = %d, want 1", len(got))
	}
	if got := getDown("?bytes=99999999"); int64(len(got)) != diagMaxBytes {
		t.Fatalf("clamped max /diag/down len = %d, want %d", len(got), diagMaxBytes)
	}
	a := getDown("?bytes=4096")
	b := getDown("?bytes=4096")
	if !bytes.Equal(a, b) {
		t.Fatalf("/diag/down bytes are not deterministic")
	}
}

func TestSatelliteMixedReplicaLANTelemetry(t *testing.T) {
	sample := makeSampleTelemetryEvents(time.Now())
	sample[len(sample)-1].Routing.LANDetail = &metrics.LANDetail{TicketMS: 10, DirectMS: 5, DialAttempts: 1, AckOK: true}
	var posts atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/admin/metrics/ingest" || req.Header.Get("X-Admin-Secret") != "fixture" {
			t.Error("lost upstream request path or authentication")
		}
		if req.Method == http.MethodHead {
			w.Header().Set("X-Wanctl-LAN-Metrics", "1")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		n := posts.Add(1)
		var body struct {
			Namespace string          `json:"namespace"`
			DeviceID  string          `json:"device_id"`
			Events    []metrics.Event `json:"events"`
		}
		if req.Method != http.MethodPost || json.NewDecoder(req.Body).Decode(&body) != nil || body.Namespace != "owner" || body.DeviceID != "box" || len(body.Events) != len(sample) {
			t.Error("changed upstream envelope")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for i, ev := range body.Events {
			if ev.ID != sample[i].ID {
				t.Error("lost event ID on retry")
			}
		}
		route := body.Events[len(sample)-1].Routing
		if route == nil || (route.LANDetail != nil) != (n == 1) {
			t.Error("wrong LAN payload for upstream version")
		}
		if n == 1 {
			http.Error(w, `event[4]: json: unknown field "lan_detail"`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"accepted":5}`)
	}))
	defer up.Close()
	r := New(EnvTokenStore("synthetic:owner"))
	defer r.Close()
	r.SetUpstreamRelay(up.URL, "fixture")
	raw, _ := json.Marshal(map[string]any{"device_id": "box", "events": sample})
	req := httptest.NewRequest(http.MethodPost, "/metrics/ingest", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer synthetic")
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if posts.Load() != 2 || rec.Code != http.StatusAccepted || rec.Body.String() != `{"accepted":5}` || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("upstream posts=%d status=%d", posts.Load(), rec.Code)
	}
}
