package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
	"wanctl/internal/policy"
	"wanctl/internal/relay"
)

func TestTelemetryOffAndEnvOverrideSendZeroRequests(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "off")

	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMetric(metrics.Event{
		Group: metrics.GroupSession,
		Role:  metrics.RoleClient,
		Ver:   "v0.32.0",
		Session: &metrics.SessionEvent{
			Path:   metrics.PathRelayHTTP,
			DialMS: 12,
		},
	}); err != nil {
		t.Fatal(err)
	}

	var prefHits, ingestHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/u/telemetry-pref":
			prefHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"enabled":    true,
				"updated_at": time.Now().UTC(),
			})
		case "/metrics/ingest":
			ingestHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Even with local config set to on, WANCTL_TELEMETRY=off must suppress both
	// /u/telemetry-pref polling and /metrics/ingest uploads.
	if err := config.SaveTelemetryPref(true, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	uploaded, err := FlushMetrics(context.Background(), srv.Client(), srv.URL, "tok", "dev-1")
	if err != nil {
		t.Fatalf("FlushMetrics: %v", err)
	}
	if uploaded != 0 {
		t.Fatalf("uploaded = %d, want 0", uploaded)
	}
	if prefHits.Load() != 0 {
		t.Fatalf("prefHits = %d, want 0 when WANCTL_TELEMETRY=off", prefHits.Load())
	}
	if ingestHits.Load() != 0 {
		t.Fatalf("ingestHits = %d, want 0 when WANCTL_TELEMETRY=off", ingestHits.Load())
	}

	// Default unset state with server off/unconfigured also sends 0 ingest requests.
	t.Setenv("WANCTL_TELEMETRY", "")
	_ = config.RemoveSetting("telemetry")
	srvOff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/u/telemetry-pref":
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false})
		case "/metrics/ingest":
			ingestHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srvOff.Close()
	uploaded, err = FlushMetrics(context.Background(), srvOff.Client(), srvOff.URL, "tok", "dev-1")
	if err != nil {
		t.Fatalf("FlushMetrics default: %v", err)
	}
	if uploaded != 0 || ingestHits.Load() != 0 {
		t.Fatalf("default off uploaded=%d ingestHits=%d, want 0", uploaded, ingestHits.Load())
	}
}

func TestTelemetryReconciliationPortalOverrideAndBatching(t *testing.T) {
	t.Run("Portal OFF overrides older CLI ON and stops ingest", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")

		tOld := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		tNew := tOld.Add(time.Minute)
		if err := config.SaveTelemetryPref(true, tOld); err != nil {
			t.Fatal(err)
		}
		store, err := eventlog.OpenMetrics()
		if err != nil {
			t.Fatal(err)
		}
		_ = store.AppendMetric(metrics.Event{
			Group:   metrics.GroupSession,
			Role:    metrics.RoleClient,
			Ver:     "v0.32.0",
			Session: &metrics.SessionEvent{Path: metrics.PathRelayHTTP, DialMS: 10},
		})

		var ingestHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/u/telemetry-pref":
				_ = json.NewEncoder(w).Encode(TelemetryPrefPayload{Enabled: false, UpdatedAt: tNew})
			case "/metrics/ingest":
				ingestHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		uploaded, err := FlushMetrics(context.Background(), srv.Client(), srv.URL, "tok", "dev-1")
		if err != nil {
			t.Fatalf("FlushMetrics: %v", err)
		}
		if uploaded != 0 || ingestHits.Load() != 0 {
			t.Fatalf("uploaded=%d ingestHits=%d, want 0", uploaded, ingestHits.Load())
		}
		if config.TelemetryEnabled() {
			t.Fatal("expected local telemetry to reconcile to off")
		}
	})

	t.Run("Newer CLI ON pushes pref and uploads >200 events in bounded batches", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")

		tRemote := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		tLocal := tRemote.Add(2 * time.Minute)
		if err := config.SaveTelemetryPref(true, tLocal); err != nil {
			t.Fatal(err)
		}

		store, err := eventlog.OpenMetrics()
		if err != nil {
			t.Fatal(err)
		}
		const totalEvents = 235
		for i := 0; i < totalEvents; i++ {
			if err := store.AppendMetric(metrics.Event{
				ID:    "ev-" + strconv.Itoa(i),
				TS:    tLocal.Add(time.Duration(i) * time.Millisecond),
				Group: metrics.GroupTransfer,
				Role:  metrics.RoleClient,
				Ver:   "v0.32.0",
				Transfer: &metrics.TransferEvent{
					Dir:        metrics.DirDown,
					Path:       metrics.PathRelayHTTP,
					BytesRaw:   1024,
					BytesWire:  512,
					Compressed: true,
					DurationMS: 10,
				},
			}); err != nil {
				t.Fatal(err)
			}
		}

		var pushedPref atomic.Bool
		var batchSizes []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/u/telemetry-pref":
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(TelemetryPrefPayload{Enabled: false, UpdatedAt: tRemote})
					return
				}
				var p TelemetryPrefPayload
				if err := json.NewDecoder(r.Body).Decode(&p); err != nil || !p.Enabled {
					http.Error(w, "bad pref", http.StatusBadRequest)
					return
				}
				pushedPref.Store(true)
				w.WriteHeader(http.StatusOK)
			case "/metrics/ingest":
				var req metricsIngestRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				batchSizes = append(batchSizes, len(req.Events))
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		uploaded, err := FlushMetrics(context.Background(), srv.Client(), srv.URL, "tok", "dev-1")
		if err != nil {
			t.Fatalf("FlushMetrics: %v", err)
		}
		if !pushedPref.Load() {
			t.Fatal("expected newer local ON to push POST /u/telemetry-pref")
		}
		if uploaded != totalEvents {
			t.Fatalf("uploaded = %d, want %d", uploaded, totalEvents)
		}
		if len(batchSizes) != 2 || batchSizes[0] != 200 || batchSizes[1] != 35 {
			t.Fatalf("batchSizes = %v, want [200 35]", batchSizes)
		}
		pending, err := store.ReadPendingMetrics(10)
		if err != nil || len(pending) != 0 {
			t.Fatalf("pending after flush = %d (err=%v), want 0", len(pending), err)
		}
	})
}

func TestClientRecordsSessionPoolHitAndMiss(t *testing.T) {
	srv := httptest.NewServer(relay.New(relay.EnvTokenStore("tok:alice")).Handler())
	defer srv.Close()
	base := srv.URL

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "off")
	ag, err := agent.New(agent.Options{
		RelayURL:  base,
		Token:     "tok",
		Name:      "box",
		AutoYes:   true,
		Transport: "http",
		Mode:      policy.ModeBypass,
		Version:   "v0.32.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)
	time.Sleep(250 * time.Millisecond)

	cliDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", cliDir)
	t.Setenv("WANCTL_RELAY", base)
	t.Setenv("WANCTL_TOKEN", "tok")
	t.Setenv("WANCTL_TRANSPORT", "http")

	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	pool := NewSessionPool()
	defer pool.Close()
	c.UseSessionPool(pool)

	trustServer(t, c, "box")
	if _, err := c.Status(context.Background(), "box"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if _, err := c.Exec(context.Background(), ExecRequest{Target: "box", Command: "echo ok", OneShot: true}); err != nil {
		t.Fatalf("exec: %v", err)
	}

	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.ReadMetrics(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var sawMiss, sawHit bool
	for _, ev := range events {
		if ev.Group == metrics.GroupSession && ev.Role == metrics.RoleClient && ev.Session != nil {
			if ev.Session.PoolHit {
				sawHit = true
			} else {
				sawMiss = true
			}
		}
	}
	if !sawMiss || !sawHit {
		t.Fatalf("expected both pool miss (%v) and pool hit (%v) client session events; got %d events", sawMiss, sawHit, len(events))
	}
}

func TestRunDoctorStagedProbesAndSanitizedMetrics(t *testing.T) {
	cliDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", cliDir)
	t.Setenv("WANCTL_TELEMETRY", "off")

	var ingestHits, prefHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte("ok"))
		case "/diag/up":
			n, _ := io.Copy(io.Discard, r.Body)
			_ = json.NewEncoder(w).Encode(map[string]int64{"bytes": n})
		case "/diag/down":
			n, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
			if n <= 0 {
				n = 1024
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(make([]byte, n))
		case "/u/telemetry-pref":
			prefHits.Add(1)
		case "/metrics/ingest":
			ingestHits.Add(1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	report, err := RunDoctor(context.Background(), DoctorOptions{
		RelayURL:     srv.URL,
		Token:        "tok",
		ProbeBytes:   16 << 10,
		NewTransport: func() http.RoundTripper { return srv.Client().Transport },
	})
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if !report.DNS.OK || !report.TCP.OK || !report.Upload.OK || !report.SingleDownload.OK || !report.MultiDownload.OK {
		t.Fatalf("unexpected probe failure in report: %+v", report)
	}
	if report.MultiDownload.Streams != 4 {
		t.Fatalf("multi_download.streams = %d, want 4", report.MultiDownload.Streams)
	}
	if len(report.Diagnosis) == 0 {
		t.Fatal("expected non-empty diagnosis")
	}
	if prefHits.Load() != 0 || ingestHits.Load() != 0 {
		t.Fatalf("WANCTL_TELEMETRY=off sent pref=%d ingest=%d", prefHits.Load(), ingestHits.Load())
	}

	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatalf("read metrics.jsonl: %v", err)
	}
	if strings.Contains(string(raw), "127.0.0.1") {
		t.Fatalf("metrics.jsonl leaked raw IP address:\n%s", string(raw))
	}
	events, err := store.ReadMetrics(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var hasSession, hasRouting bool
	for _, ev := range events {
		if err := metrics.ValidateEvent(ev); err != nil {
			t.Fatalf("invalid metric event %+v: %v", ev, err)
		}
		if ev.Group == metrics.GroupSession {
			hasSession = true
		}
		if ev.Group == metrics.GroupRouting {
			hasRouting = true
		}
	}
	if !hasSession || !hasRouting {
		t.Fatalf("expected both session (%v) and routing (%v) events from doctor", hasSession, hasRouting)
	}
}

func TestLANMetricsUploadCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		supported bool
	}{
		{"legacy_pref", "", false}, {"current_pref", "", true},
		{"legacy_head", "on", false}, {"current_head", "on", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_TELEMETRY", tc.env)
			var head, pref, post atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.supported {
					w.Header().Set("X-Wanctl-LAN-Metrics", "1")
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/u/telemetry-pref":
					pref.Add(1)
					_ = json.NewEncoder(w).Encode(TelemetryPrefPayload{Enabled: true, UpdatedAt: time.Now().UTC()})
				case r.Method == http.MethodHead && r.URL.Path == "/metrics/ingest":
					head.Add(1)
					if !tc.supported {
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodPost && r.URL.Path == "/metrics/ingest":
					post.Add(1)
					var body metricsIngestRequest
					dec := json.NewDecoder(r.Body)
					dec.DisallowUnknownFields()
					if err := dec.Decode(&body); err != nil || len(body.Events) != 2 || body.Events[0].Routing == nil || body.Events[1].Session == nil {
						t.Error("mixed batch missing or malformed")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					routing := body.Events[0].Routing
					if (routing.LANDetail != nil) != tc.supported || routing.LANFallbackReason != "" || (tc.supported && routing.LANDetail.Failure != metrics.LANTicketRateLimited) {
						t.Error("wrong LAN detail projection")
					}
					w.WriteHeader(http.StatusOK)
				default:
					t.Error("unexpected telemetry request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer srv.Close()
			c := NewWith(nil, nil, srv.URL, "synthetic", "http")
			c.EnableTelemetry()
			var err error
			c.metricsStore, err = eventlog.OpenMetrics()
			if err != nil {
				t.Fatal(err)
			}
			c.RecordRouting(metrics.RoutingEvent{RelayID: "node", LANAttempted: true, LANDetail: &metrics.LANDetail{Failure: metrics.LANTicketRateLimited}})
			c.RecordSession(metrics.SessionEvent{Path: metrics.PathRelayHTTP})
			n, err := FlushMetrics(t.Context(), srv.Client(), srv.URL, "synthetic", "box")
			if err != nil || n != 2 || post.Load() != 1 || head.Load()+pref.Load() != 1 || (tc.env == "on") != (head.Load() == 1) {
				t.Fatalf("uploaded=%d posts=%d pref=%d head=%d err=%v", n, post.Load(), pref.Load(), head.Load(), err)
			}
			local, err := c.metricsStore.ReadMetrics(time.Time{})
			if err != nil || len(local) != 2 || local[0].Routing.LANDetail == nil {
				t.Fatal("upload lost local diagnostic detail")
			}
		})
	}
}

func TestClientMixedReplicaLANTelemetry(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "")
	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= metrics.MaxBatchEvents; i++ {
		if err := store.AppendMetric(metrics.Event{
			ID: "route-" + strconv.Itoa(i), Group: metrics.GroupRouting, Role: metrics.RoleClient,
			Routing: &metrics.RoutingEvent{RelayID: "node", LANAttempted: true, LANDetail: &metrics.LANDetail{Failure: metrics.LANTicketRateLimited}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/u/telemetry-pref" {
			w.Header().Set("X-Wanctl-LAN-Metrics", "1")
			_ = json.NewEncoder(w).Encode(TelemetryPrefPayload{Enabled: true, UpdatedAt: time.Now().UTC()})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/metrics/ingest" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("unexpected upload request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := posts.Add(1)
		var body metricsIngestRequest
		count, offset := metrics.MaxBatchEvents, 0
		if n == 3 {
			count, offset = 1, metrics.MaxBatchEvents
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.DeviceID != "box" || len(body.Events) != count {
			t.Error("unexpected event batch")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for i, e := range body.Events {
			if e.ID != "route-"+strconv.Itoa(i+offset) || e.Routing == nil || (e.Routing.LANDetail != nil) != (n == 1) {
				t.Error("changed event IDs, repeated detail, or skipped event")
				break
			}
		}
		if n == 1 {
			// The old replica can flush its rejection headers before the reason.
			w.WriteHeader(http.StatusBadRequest)
			w.(http.Flusher).Flush()
			time.Sleep(25 * time.Millisecond)
			_, _ = io.WriteString(w, "event[0]: json: unknown field \"lan_detail\"\n")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	n, err := flushMetricsWithStore(t.Context(), srv.Client(), srv.URL, "synthetic", "box", store)
	if err != nil || n != metrics.MaxBatchEvents+1 || posts.Load() != 3 {
		t.Fatalf("uploaded=%d posts=%d err=%v", n, posts.Load(), err)
	}
	if pending, err := store.ReadPendingMetrics(1); err != nil || len(pending) != 0 {
		t.Fatal("successful fallback did not advance cursor")
	}
	local, err := store.ReadMetrics(time.Time{})
	if err != nil || len(local) != n || local[0].Routing.LANDetail == nil {
		t.Fatal("legacy retry changed local events")
	}
}
