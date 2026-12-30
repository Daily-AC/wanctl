package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
	"wanctl/internal/policy"
)

func TestAgentTelemetryEnvOffNeverPollsOrUploads(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "off")
	if err := config.SaveTelemetryPref(true, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	var prefHits, ingestHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/u/telemetry-pref":
			prefHits.Add(1)
			_ = json.NewEncoder(w).Encode(agentTelemetryPref{Enabled: true, UpdatedAt: time.Now().UTC()})
		case "/metrics/ingest":
			ingestHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/h/poll":
			w.WriteHeader(http.StatusNoContent)
		case "/h/deregister":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ag, err := New(Options{
		RelayURL:  srv.URL,
		Token:     "tok",
		Name:      "box",
		Transport: "http",
		Mode:      policy.ModeBypass,
		Version:   "v0.32.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	ag.telemetryHTTP = srv.Client()
	ag.telemetrySyncInterval = 25 * time.Millisecond
	ag.telemetryHeartbeatInterval = 30 * time.Millisecond
	ag.httpPollBackoff = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()

	time.Sleep(120 * time.Millisecond)
	cancel()
	ag.Close()
	<-done

	if prefHits.Load() != 0 {
		t.Fatalf("prefHits = %d, want 0 when WANCTL_TELEMETRY=off", prefHits.Load())
	}
	if ingestHits.Load() != 0 {
		t.Fatalf("ingestHits = %d, want 0 when WANCTL_TELEMETRY=off", ingestHits.Load())
	}

	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.ReadMetrics(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var sawStartup, sawHB bool
	for _, ev := range events {
		if err := metrics.ValidateEvent(ev); err != nil {
			t.Fatalf("invalid metric event %+v: %v", ev, err)
		}
		if ev.Group == metrics.GroupLifecycle && ev.Lifecycle != nil {
			if ev.Lifecycle.ReconnectReason == "startup" {
				sawStartup = true
			}
			if ev.Lifecycle.ReconnectReason == "" && ev.Lifecycle.Goroutines > 0 {
				sawHB = true
			}
		}
	}
	if !sawStartup || !sawHB {
		t.Fatalf("expected startup (%v) and heartbeat (%v) lifecycle events", sawStartup, sawHB)
	}
}

func TestAgentTelemetryReconcileUploadAndReconnect(t *testing.T) {
	t.Run("Portal OFF overrides older local ON with zero ingest", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")

		tOld := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		tNew := tOld.Add(time.Minute)
		if err := config.SaveTelemetryPref(true, tOld); err != nil {
			t.Fatal(err)
		}

		var ingestHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/u/telemetry-pref":
				_ = json.NewEncoder(w).Encode(agentTelemetryPref{Enabled: false, UpdatedAt: tNew})
			case "/metrics/ingest":
				ingestHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		ag, err := New(Options{
			RelayURL:  srv.URL,
			Token:     "tok",
			Name:      "box",
			Transport: "http",
			Version:   "v0.32.0",
		})
		if err != nil {
			t.Fatal(err)
		}
		defer ag.Close()
		ag.telemetryHTTP = srv.Client()
		ag.recordStartupMetric()

		if err := ag.syncAndUploadTelemetry(context.Background()); err != nil {
			t.Fatalf("syncAndUploadTelemetry: %v", err)
		}
		if ingestHits.Load() != 0 {
			t.Fatalf("ingestHits = %d, want 0 after Portal OFF override", ingestHits.Load())
		}
		if config.TelemetryEnabled() {
			t.Fatal("expected local telemetry to reconcile to off")
		}
	})

	t.Run("HTTP poll recovery records reconnect and uploads when telemetry=on", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")
		if err := config.SaveTelemetryPref(true, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}

		var pollCount atomic.Int32
		var uploadedCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/u/telemetry-pref":
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(agentTelemetryPref{
						Enabled:   false,
						UpdatedAt: time.Now().UTC().Add(-time.Hour),
					})
					return
				}
				w.WriteHeader(http.StatusOK)
			case "/metrics/ingest":
				var req agentMetricsIngestReq
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				uploadedCount.Add(int32(len(req.Events)))
				w.WriteHeader(http.StatusOK)
			case "/h/poll":
				if pollCount.Add(1) == 1 {
					http.Error(w, "temporary unavailable", http.StatusBadGateway)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			case "/h/deregister":
				w.WriteHeader(http.StatusOK)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		ag, err := New(Options{
			RelayURL:  srv.URL,
			Token:     "tok",
			Name:      "box",
			Transport: "http",
			Version:   "v0.32.0",
		})
		if err != nil {
			t.Fatal(err)
		}
		ag.telemetryHTTP = srv.Client()
		ag.telemetrySyncInterval = 25 * time.Millisecond
		ag.telemetryHeartbeatInterval = time.Hour
		ag.httpPollBackoff = 15 * time.Millisecond
		ag.RecordUpdate("v0.31.0", "v0.32.0", true)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx) }()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			store, err := eventlog.OpenMetrics()
			if err == nil {
				evs, _ := store.ReadMetrics(time.Time{})
				var sawReconnect, sawUpdate bool
				for _, ev := range evs {
					if ev.Group == metrics.GroupLifecycle && ev.Lifecycle != nil {
						if ev.Lifecycle.ReconnectReason == "http_502" {
							sawReconnect = true
						}
						if ev.Lifecycle.UpdateOK != nil && *ev.Lifecycle.UpdateOK && ev.Lifecycle.UpdateFrom == "v0.31.0" {
							sawUpdate = true
						}
					}
				}
				if sawReconnect && sawUpdate && uploadedCount.Load() >= 2 {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}

		cancel()
		ag.Close()
		<-done

		store, err := eventlog.OpenMetrics()
		if err != nil {
			t.Fatal(err)
		}
		evs, err := store.ReadMetrics(time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		var sawReconnect, sawUpdate bool
		for _, ev := range evs {
			if ev.Group == metrics.GroupLifecycle && ev.Lifecycle != nil {
				if ev.Lifecycle.ReconnectReason == "http_502" {
					sawReconnect = true
				}
				if ev.Lifecycle.UpdateOK != nil && *ev.Lifecycle.UpdateOK && ev.Lifecycle.UpdateFrom == "v0.31.0" && ev.Lifecycle.UpdateTo == "v0.32.0" {
					sawUpdate = true
				}
			}
		}
		if !sawReconnect {
			t.Fatal("expected http_502 reconnect lifecycle event")
		}
		if !sawUpdate {
			t.Fatal("expected update lifecycle event")
		}
		if uploadedCount.Load() < 2 {
			t.Fatalf("uploadedCount = %d, want >= 2", uploadedCount.Load())
		}
	})
}

// The local agent can drain a CLI's events from their shared profile.
func TestAgentUploadsClientLANMetricsToLegacyRelay(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "on")
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		posts.Add(1)
		var batch agentMetricsIngestReq
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch.Events) != 1 || batch.Events[0].Routing == nil || batch.Events[0].Routing.LANDetail != nil {
			t.Error("agent sent incompatible routing data")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMetric(metrics.Event{Group: metrics.GroupRouting, Role: metrics.RoleClient, Routing: &metrics.RoutingEvent{
		RelayID: "node", LANAttempted: true, LANDetail: &metrics.LANDetail{Failure: metrics.LANTCPRefused, DialAttempts: 1, TCPFailures: 1},
	}}); err != nil {
		t.Fatal(err)
	}
	a := &Agent{opts: Options{RelayURL: srv.URL, Token: "synthetic", Name: "box"}, metricsStore: store, telemetryHTTP: srv.Client()}
	if err := a.syncAndUploadTelemetry(t.Context()); err != nil || posts.Load() != 1 {
		t.Fatalf("agent telemetry posts=%d err=%v", posts.Load(), err)
	}
}

func TestAgentMixedReplicaLANTelemetry(t *testing.T) {
	for _, secondStatus := range []int{http.StatusNoContent, http.StatusBadRequest} {
		t.Run(http.StatusText(secondStatus), func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_TELEMETRY", "on")
			store, err := eventlog.OpenMetrics()
			if err != nil {
				t.Fatal(err)
			}
			if err := store.AppendMetric(metrics.Event{ID: "cli-event", Group: metrics.GroupRouting, Role: metrics.RoleClient, Routing: &metrics.RoutingEvent{
				RelayID: "node", LANAttempted: true, LANDetail: &metrics.LANDetail{Failure: metrics.LANTicketRateLimited},
			}}); err != nil {
				t.Fatal(err)
			}
			var heads, posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					heads.Add(1)
					w.Header().Set("X-Wanctl-LAN-Metrics", "1")
					w.WriteHeader(http.StatusNoContent)
					return
				}
				n := posts.Add(1)
				var req agentMetricsIngestReq
				if r.Method != http.MethodPost || r.URL.Path != "/metrics/ingest" || r.Header.Get("Authorization") != "Bearer synthetic" ||
					json.NewDecoder(r.Body).Decode(&req) != nil || req.DeviceID != "box" || len(req.Events) != 1 || req.Events[0].ID != "cli-event" ||
					req.Events[0].Routing == nil || (req.Events[0].Routing.LANDetail != nil) != (n == 1) {
					t.Error("changed agent event, auth or projection")
				}
				if n == 1 || secondStatus == http.StatusBadRequest {
					http.Error(w, `event[0]: json: unknown field "lan_detail"`, http.StatusBadRequest)
					return
				}
				w.WriteHeader(secondStatus)
			}))
			defer srv.Close()
			a := &Agent{opts: Options{RelayURL: srv.URL, Token: "synthetic", Name: "box"}, metricsStore: store, telemetryHTTP: srv.Client()}
			err = a.syncAndUploadTelemetry(t.Context())
			rejected := secondStatus == http.StatusBadRequest
			if (err != nil) != rejected || heads.Load() != 1 || posts.Load() != 2 {
				t.Fatalf("heads=%d posts=%d err=%v", heads.Load(), posts.Load(), err)
			}
			pending, err := store.ReadPendingMetrics(1)
			if err != nil || (len(pending) != 0) != rejected {
				t.Fatal("upload cursor inconsistent with final result")
			}
		})
	}
}
