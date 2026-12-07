package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
)

func TestConfigTelemetrySetSyncFlushAndUnset(t *testing.T) {
	t.Run("set telemetry=on syncs pref and flushes historical backlog", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")
		t.Setenv("WANCTL_TOKEN", "tok-test")

		store, err := eventlog.OpenMetrics()
		if err != nil {
			t.Fatal(err)
		}
		if err := store.AppendMetric(metrics.Event{
			ID:      "hist-1",
			TS:      time.Now().UTC().Add(-time.Minute),
			Group:   metrics.GroupSession,
			Role:    metrics.RoleClient,
			Ver:     "v0.32.0",
			Session: &metrics.SessionEvent{Path: metrics.PathRelayHTTP, DialMS: 18},
		}); err != nil {
			t.Fatal(err)
		}

		var prefPosts, ingestPosts atomic.Int32
		var ingestedIDs []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/u/telemetry-pref":
				if r.Method == http.MethodPost {
					prefPosts.Add(1)
					var body struct {
						Enabled   bool      `json:"enabled"`
						UpdatedAt time.Time `json:"updated_at"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Enabled || body.UpdatedAt.IsZero() {
						http.Error(w, "bad pref", http.StatusBadRequest)
						return
					}
					_ = json.NewEncoder(w).Encode(body)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true, "updated_at": time.Now().UTC()})
			case "/metrics/ingest":
				ingestPosts.Add(1)
				var req struct {
					DeviceID string          `json:"device_id"`
					Events   []metrics.Event `json:"events"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				for _, ev := range req.Events {
					ingestedIDs = append(ingestedIDs, ev.ID)
				}
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		t.Setenv("WANCTL_RELAY", srv.URL)

		if err := configSet([]string{"telemetry=on"}); err != nil {
			t.Fatalf("configSet telemetry=on: %v", err)
		}
		if prefPosts.Load() != 1 {
			t.Fatalf("prefPosts = %d, want 1", prefPosts.Load())
		}
		if ingestPosts.Load() != 1 || len(ingestedIDs) != 1 || ingestedIDs[0] != "hist-1" {
			t.Fatalf("ingestPosts=%d ingestedIDs=%v, want [hist-1]", ingestPosts.Load(), ingestedIDs)
		}
		pref, ok := config.StoredTelemetryPref()
		if !ok || !pref.Enabled || pref.UpdatedAt.IsZero() {
			t.Fatalf("StoredTelemetryPref = (%+v, %v)", pref, ok)
		}

		// Setting telemetry=off must sync pref=false and send zero ingest requests.
		if err := configSet([]string{"telemetry=off"}); err != nil {
			t.Fatalf("configSet telemetry=off: %v", err)
		}
		if prefPosts.Load() != 2 {
			t.Fatalf("prefPosts after off = %d, want 2", prefPosts.Load())
		}
		if ingestPosts.Load() != 1 {
			t.Fatalf("ingestPosts increased on telemetry=off: %d", ingestPosts.Load())
		}

		// Unset clears stored preference.
		if err := configUnset([]string{"telemetry"}); err != nil {
			t.Fatalf("configUnset telemetry: %v", err)
		}
		if _, ok := config.StoredTelemetryPref(); ok {
			t.Fatal("telemetry pref still present after unset")
		}
	})

	t.Run("set telemetry=on offline warns gracefully and keeps backlog queued", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")
		t.Setenv("WANCTL_TOKEN", "tok-test")
		t.Setenv("WANCTL_RELAY", "http://127.0.0.1:1")

		store, err := eventlog.OpenMetrics()
		if err != nil {
			t.Fatal(err)
		}
		_ = store.AppendMetric(metrics.Event{
			ID:      "offline-1",
			TS:      time.Now().UTC(),
			Group:   metrics.GroupSession,
			Role:    metrics.RoleClient,
			Ver:     "v0.32.0",
			Session: &metrics.SessionEvent{Path: metrics.PathRelayHTTP, DialMS: 10},
		})

		if err := configSet([]string{"telemetry=on"}); err != nil {
			t.Fatalf("offline configSet telemetry=on failed: %v", err)
		}
		pending, err := store.ReadPendingMetrics(10)
		if err != nil || len(pending) != 1 || pending[0].ID != "offline-1" {
			t.Fatalf("pending = %+v (err=%v), want [offline-1]", pending, err)
		}
	})

	t.Run("WANCTL_TELEMETRY=off blocks all telemetry HTTP calls", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "off")
		t.Setenv("WANCTL_TOKEN", "tok-test")

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		t.Setenv("WANCTL_RELAY", srv.URL)

		if err := configSet([]string{"telemetry=on"}); err != nil {
			t.Fatalf("configSet: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("HTTP hits = %d, want 0 under WANCTL_TELEMETRY=off", hits.Load())
		}
	})
}

func TestStatsRenderingAndCompare(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	events := []metrics.Event{
		// Baseline: 30h ago, v0.31.0
		{
			ID:    "b1",
			TS:    now.Add(-30 * time.Hour),
			Group: metrics.GroupSession,
			Role:  metrics.RoleClient,
			Ver:   "v0.31.0",
			Session: &metrics.SessionEvent{
				Path:        metrics.PathRelayHTTP,
				DialMS:      80,
				TLSMS:       60,
				FirstByteMS: 120,
				ErrStage:    metrics.ErrStageRPC,
				ErrCode:     "timeout",
			},
		},
		{
			ID:    "b2",
			TS:    now.Add(-29 * time.Hour),
			Group: metrics.GroupTransfer,
			Role:  metrics.RoleClient,
			Ver:   "v0.31.0",
			Transfer: &metrics.TransferEvent{
				Dir:        metrics.DirDown,
				Path:       metrics.PathRelayHTTP,
				BytesRaw:   1_000_000,
				BytesWire:  1_000_000,
				DurationMS: 1000,
				ChunkCount: 4,
				P50ChunkMS: 250,
				P95ChunkMS: 500,
			},
		},
		{
			ID:        "b3",
			TS:        now.Add(-28 * time.Hour),
			Group:     metrics.GroupLifecycle,
			Role:      metrics.RoleAgent,
			Ver:       "v0.31.0",
			Lifecycle: &metrics.LifecycleEvent{ReconnectReason: "eof"},
		},
		// Current: 2h ago, v0.32.0
		{
			ID:    "c1",
			TS:    now.Add(-2 * time.Hour),
			Group: metrics.GroupSession,
			Role:  metrics.RoleClient,
			Ver:   "v0.32.0",
			Session: &metrics.SessionEvent{
				Path:        metrics.PathRelayHTTP,
				DialMS:      20,
				TLSMS:       15,
				FirstByteMS: 35,
			},
		},
		{
			ID:    "c2",
			TS:    now.Add(-1 * time.Hour),
			Group: metrics.GroupTransfer,
			Role:  metrics.RoleClient,
			Ver:   "v0.32.0",
			Transfer: &metrics.TransferEvent{
				Dir:        metrics.DirDown,
				Path:       metrics.PathRelayHTTP,
				BytesRaw:   4_000_000,
				BytesWire:  1_000_000,
				Compressed: true,
				DurationMS: 1000,
				ChunkCount: 8,
				P50ChunkMS: 80,
				P95ChunkMS: 120,
				HedgeSent:  4,
				HedgeWon:   2,
			},
		},
		{
			ID:    "c3",
			TS:    now.Add(-30 * time.Minute),
			Group: metrics.GroupTransfer,
			Role:  metrics.RoleClient,
			Ver:   "v0.32.0",
			Transfer: &metrics.TransferEvent{
				Dir:        metrics.DirUp,
				Path:       metrics.PathRelayHTTP,
				BytesRaw:   2_000_000,
				BytesWire:  1_000_000,
				Compressed: true,
				DurationMS: 1000,
				ChunkCount: 4,
				P50ChunkMS: 100,
				P95ChunkMS: 150,
			},
		},
	}

	t.Run("summary table and json", func(t *testing.T) {
		var buf bytes.Buffer
		if err := renderStats(&buf, events, "24h", "", false, now); err != nil {
			t.Fatal(err)
		}
		out := buf.String()
		for _, want := range []string{"3.00 MB/s", "Upload:", "Download:", "saved 66.7%", "sent=4 won=2 win_rate=50.0%", "dial_ms", "p95_chunk_ms"} {
			if !strings.Contains(out, want) {
				t.Errorf("stats output missing %q:\n%s", want, out)
			}
		}

		buf.Reset()
		if err := renderStats(&buf, events, "24h", "", true, now); err != nil {
			t.Fatal(err)
		}
		var rep statsJSONReport
		if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal stats json: %v", err)
		}
		if rep.TransferCount != 2 || rep.HedgeSent != 4 || rep.HedgeWon != 2 {
			t.Fatalf("unexpected JSON stats: %+v", rep)
		}
		if rep.Upload == nil || rep.Download == nil {
			t.Fatalf("expected upload and download breakdown: %+v", rep)
		}
	})

	t.Run("compare duration and version", func(t *testing.T) {
		var buf bytes.Buffer
		if err := renderStats(&buf, events, "24h", "24h", false, now); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), "compare (current=24h vs duration=24h)") {
			t.Fatalf("unexpected duration compare header:\n%s", buf.String())
		}

		buf.Reset()
		if err := renderStats(&buf, events, "24h", "v0.31.0", true, now); err != nil {
			t.Fatal(err)
		}
		var cmp statsCompareJSONReport
		if err := json.Unmarshal(buf.Bytes(), &cmp); err != nil {
			t.Fatalf("unmarshal compare json: %v", err)
		}
		if cmp.Mode != "version" || cmp.Baseline.SessionErr != 1 || cmp.Current.SessionErr != 0 || cmp.SessionErrDelta != -1 {
			t.Fatalf("unexpected version compare: %+v", cmp)
		}
		if cmp.ThroughputDeltaMBps <= 0 {
			t.Fatalf("expected positive throughput delta, got %v", cmp.ThroughputDeltaMBps)
		}
	})
}

func TestDoctorReportRendering(t *testing.T) {
	var buf bytes.Buffer
	printDoctorReport(&buf, client.DoctorReport{
		Relay:    "https://relay.example.com",
		LoggedIn: true,
		DNS:      client.DNSProbeResult{OK: true, ResolveMS: 5, Family: "ipv4"},
		TCP:      client.TCPProbeResult{OK: true, DialMS: 12},
		TLS:      client.TLSProbeResult{OK: true, TLSMS: 22, Version: "TLS 1.3", ALPN: "h2", HTTPProto: "HTTP/2.0", FirstByteMS: 30},
		Proxy:    client.ProxyProbeResult{Active: false},
		Upload:   client.SpeedProbeResult{OK: true, Bytes: 1 << 20, DurationMS: 200, MBps: 5.24, Streams: 1},
		SingleDownload: client.SpeedProbeResult{
			OK: true, Bytes: 1 << 20, DurationMS: 1000, MBps: 1.05, Streams: 1,
		},
		MultiDownload: client.SpeedProbeResult{
			OK: true, Bytes: 1 << 20, DurationMS: 250, MBps: 4.19, Streams: 4,
		},
		Diagnosis: []string{"Single-stream download is throttled"},
		Healthy:   true,
	})
	out := buf.String()
	for _, want := range []string{"DNS resolution", "TCP connect", "TLS handshake", "ALPN", "Down (1 stream)", "Down (4-lane)", "Single-stream download is throttled"} {
		if !strings.Contains(strings.ToLower(out), strings.ToLower(want)) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
	_ = os.Stdout
	_ = context.Background
}
