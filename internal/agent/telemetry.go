package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/limits"
	"wanctl/internal/metrics"
	"wanctl/internal/relayhttp"
)

const (
	defaultTelemetrySyncInterval      = 5 * time.Minute
	defaultTelemetryHeartbeatInterval = 15 * time.Minute
)

var validAgentVerRE = regexp.MustCompile(`^[a-zA-Z0-9.+_-]{0,48}$`)

func sanitizeAgentVersion(v string) string {
	if v == "" || !validAgentVerRE.MatchString(v) || metrics.HasForbiddenContent(v) {
		return "dev"
	}
	return v
}

func (a *Agent) telemetryVersion() string {
	return sanitizeAgentVersion(a.opts.Version)
}

func (a *Agent) telemetryPath() string {
	if a.opts.Transport == "http" {
		return metrics.PathRelayHTTP
	}
	return metrics.PathRelayWS
}

func (a *Agent) getMetricsStore() *eventlog.MetricsStore {
	if a.metricsStore != nil {
		return a.metricsStore
	}
	store, err := eventlog.OpenMetrics()
	if err != nil {
		return nil
	}
	return store
}

func (a *Agent) recordMetric(ev metrics.Event) {
	store := a.getMetricsStore()
	if store == nil {
		return
	}
	if ev.Role == "" {
		ev.Role = metrics.RoleAgent
	}
	if ev.Ver == "" {
		ev.Ver = a.telemetryVersion()
	}
	_ = store.AppendMetric(ev)
}

// RecordLifecycle appends a sanitized lifecycle event to <config>/logs/metrics.jsonl.
func (a *Agent) RecordLifecycle(ev metrics.LifecycleEvent) {
	a.recordMetric(metrics.Event{
		Group:     metrics.GroupLifecycle,
		Role:      metrics.RoleAgent,
		Ver:       a.telemetryVersion(),
		Lifecycle: &ev,
	})
}

// RecordUpdate records a self-update outcome in <config>/logs/metrics.jsonl.
func (a *Agent) RecordUpdate(from, to string, ok bool) {
	a.RecordLifecycle(metrics.LifecycleEvent{
		UpdateFrom: sanitizeAgentVersion(from),
		UpdateTo:   sanitizeAgentVersion(to),
		UpdateOK:   &ok,
	})
}

func (a *Agent) recordStartupMetric() {
	a.RecordLifecycle(metrics.LifecycleEvent{
		ReconnectReason: "startup",
		RSSMB:           processRSSMB(),
		Goroutines:      runtime.NumGoroutine(),
	})
}

func (a *Agent) recordHeartbeatMetric() {
	a.RecordLifecycle(metrics.LifecycleEvent{
		RSSMB:      processRSSMB(),
		Goroutines: runtime.NumGoroutine(),
	})
}

func (a *Agent) recordAgentSession(ev metrics.SessionEvent) {
	a.recordMetric(metrics.Event{
		Group:   metrics.GroupSession,
		Role:    metrics.RoleAgent,
		Ver:     a.telemetryVersion(),
		Session: &ev,
	})
}

func processRSSMB() float64 {
	if runtime.GOOS == "linux" || runtime.GOOS == "android" {
		if raw, err := os.ReadFile("/proc/self/statm"); err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) >= 2 {
				if pages, perr := strconv.ParseInt(fields[1], 10, 64); perr == nil && pages > 0 {
					bytes := float64(pages) * float64(os.Getpagesize())
					return math.Round(bytes/(1024*1024)*100) / 100
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return math.Round(float64(ms.Sys)/(1024*1024)*100) / 100
}

type agentTelemetryPref struct {
	Enabled   bool      `json:"enabled"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type agentMetricsIngestReq struct {
	DeviceID string          `json:"device_id,omitempty"`
	Events   []metrics.Event `json:"events"`
}

func (a *Agent) telemetryClient() *http.Client {
	if a.telemetryHTTP != nil {
		return a.telemetryHTTP
	}
	return &http.Client{Transport: relayhttp.Shared(), Timeout: 10 * time.Second}
}

func (a *Agent) runTelemetryLoop(ctx context.Context) {
	syncInterval := a.telemetrySyncInterval
	if syncInterval <= 0 {
		syncInterval = defaultTelemetrySyncInterval
	}
	hbInterval := a.telemetryHeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = defaultTelemetryHeartbeatInterval
	}

	_ = a.syncAndUploadTelemetry(ctx)

	syncTicker := time.NewTicker(syncInterval)
	hbTicker := time.NewTicker(hbInterval)
	defer syncTicker.Stop()
	defer hbTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-hbTicker.C:
			a.recordHeartbeatMetric()
		case <-syncTicker.C:
			_ = a.syncAndUploadTelemetry(ctx)
		}
	}
}

func (a *Agent) syncAndUploadTelemetry(ctx context.Context) error {
	enabled := a.resolveEffectiveTelemetry(ctx)
	if !enabled {
		return nil
	}
	return a.uploadPendingMetrics(ctx)
}

func (a *Agent) resolveEffectiveTelemetry(ctx context.Context) bool {
	if env := os.Getenv("WANCTL_TELEMETRY"); env != "" {
		return env == "on"
	}
	if a.opts.RelayURL == "" || a.opts.Token == "" {
		return config.TelemetryEnabled()
	}
	base := httpBase(a.opts.RelayURL)
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/u/telemetry-pref", nil)
	if err != nil {
		return config.TelemetryEnabled()
	}
	admission.SetBearer(req, a.opts.Token)
	resp, err := a.telemetryClient().Do(req)
	if err != nil {
		return config.TelemetryEnabled()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return config.TelemetryEnabled()
	}
	var remote agentTelemetryPref
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&remote); err != nil {
		return config.TelemetryEnabled()
	}
	pref, pushRemote, err := config.ReconcileTelemetryPref(remote.Enabled, remote.UpdatedAt)
	if err != nil {
		return config.TelemetryEnabled()
	}
	if pushRemote {
		a.pushTelemetryPref(ctx, base, pref.Enabled, pref.UpdatedAt)
	}
	return pref.Enabled
}

func (a *Agent) pushTelemetryPref(ctx context.Context, base string, enabled bool, updatedAt time.Time) {
	payload := agentTelemetryPref{Enabled: enabled}
	if !updatedAt.IsZero() {
		payload.UpdatedAt = updatedAt.UTC()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/u/telemetry-pref", bytes.NewReader(raw))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	admission.SetBearer(req, a.opts.Token)
	resp, err := a.telemetryClient().Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
	}
}

func (a *Agent) uploadPendingMetrics(ctx context.Context) error {
	if a.opts.RelayURL == "" || a.opts.Token == "" {
		return fmt.Errorf("relay or token not configured")
	}
	store := a.getMetricsStore()
	if store == nil {
		return nil
	}
	base := httpBase(a.opts.RelayURL)
	hc := a.telemetryClient()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, err := store.ReadPendingMetrics(metrics.MaxBatchEvents)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		raw, fitted, err := encodeAgentIngestBatch(a.DeviceID(), batch)
		if err != nil {
			return err
		}
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/metrics/ingest", bytes.NewReader(raw))
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		admission.SetBearer(req, a.opts.Token)
		resp, err := hc.Do(req)
		cancel()
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("POST /metrics/ingest returned %s", resp.Status)
		}
		ids := make([]string, len(fitted))
		var maxTS time.Time
		for i, ev := range fitted {
			ids[i] = ev.ID
			if ev.TS.After(maxTS) {
				maxTS = ev.TS
			}
		}
		if err := store.MarkMetricsUploaded(ids, maxTS); err != nil {
			return err
		}
	}
}

func encodeAgentIngestBatch(deviceID string, batch []metrics.Event) ([]byte, []metrics.Event, error) {
	cur := batch
	for {
		raw, err := json.Marshal(agentMetricsIngestReq{DeviceID: deviceID, Events: cur})
		if err != nil {
			return nil, nil, err
		}
		if int64(len(raw)) <= limits.RelayMetricsBodyBytes || len(cur) <= 1 {
			if int64(len(raw)) > limits.RelayMetricsBodyBytes {
				return nil, nil, fmt.Errorf("single metric event exceeds %d bytes", limits.RelayMetricsBodyBytes)
			}
			return raw, cur, nil
		}
		cur = cur[:len(cur)/2]
	}
}

func classifyReconnectReason(err error) string {
	if err == nil {
		return ""
	}
	_, code := metrics.ClassifyError(err)
	if code == "" {
		return "unknown"
	}
	return code
}
