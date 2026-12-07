package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"sync"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/httpconn"
	"wanctl/internal/limits"
	"wanctl/internal/metrics"
	"wanctl/internal/relayhttp"
	"wanctl/internal/transport"
)

var (
	defaultTelemetryVerMu sync.RWMutex
	defaultTelemetryVer   = "dev"
	validTelemetryVerRE   = regexp.MustCompile(`^[a-zA-Z0-9.+_-]{0,48}$`)
)

// SetDefaultVersion sets the build version attached to client telemetry events
// constructed via New.
func SetDefaultVersion(v string) {
	defaultTelemetryVerMu.Lock()
	defer defaultTelemetryVerMu.Unlock()
	defaultTelemetryVer = sanitizeVersion(v)
}

func getDefaultVersion() string {
	defaultTelemetryVerMu.RLock()
	defer defaultTelemetryVerMu.RUnlock()
	return defaultTelemetryVer
}

func sanitizeVersion(v string) string {
	if v == "" || !validTelemetryVerRE.MatchString(v) || metrics.HasForbiddenContent(v) {
		return "dev"
	}
	return v
}

// SetVersion overrides the build version recorded on telemetry events for c.
func (c *Client) SetVersion(v string) {
	c.version = sanitizeVersion(v)
}

// EnableTelemetry enables local metrics.jsonl recording on a Client created
// with NewWith (New enables local recording automatically).
func (c *Client) EnableTelemetry() {
	c.recordLocalMetrics = true
}

func (c *Client) telemetryVersion() string {
	if c.version != "" {
		return sanitizeVersion(c.version)
	}
	return getDefaultVersion()
}

func (c *Client) telemetryPath() string {
	if c.transport == "http" {
		return metrics.PathRelayHTTP
	}
	return metrics.PathRelayWS
}

func (c *Client) proxyUsedForRelay() bool {
	return config.ProxyActiveFor(c.relayURL)
}

func (c *Client) recordMetricEvent(ev metrics.Event) {
	if !c.recordLocalMetrics {
		return
	}
	if ev.Role == "" {
		ev.Role = metrics.RoleClient
	}
	if ev.Ver == "" {
		ev.Ver = c.telemetryVersion()
	}
	store := c.metricsStore
	if store == nil {
		var err error
		store, err = eventlog.OpenMetrics()
		if err != nil {
			return
		}
	}
	_ = store.AppendMetric(ev)
}

// RecordSession appends a sanitized session event to <config>/logs/metrics.jsonl.
func (c *Client) RecordSession(ev metrics.SessionEvent) {
	c.recordMetricEvent(metrics.Event{
		Group:   metrics.GroupSession,
		Role:    metrics.RoleClient,
		Ver:     c.telemetryVersion(),
		Session: &ev,
	})
}

// RecordTransfer appends a sanitized transfer event to <config>/logs/metrics.jsonl.
func (c *Client) RecordTransfer(ev metrics.TransferEvent) {
	c.recordMetricEvent(metrics.Event{
		Group:    metrics.GroupTransfer,
		Role:     metrics.RoleClient,
		Ver:      c.telemetryVersion(),
		Transfer: &ev,
	})
}

type netConnUnwrapper interface {
	NetConn() net.Conn
}

func unwrapHTTPConn(conn any) net.Conn {
	if conn == nil {
		return nil
	}
	var nc net.Conn
	if u, ok := conn.(netConnUnwrapper); ok {
		nc = u.NetConn()
	} else if c, ok := conn.(net.Conn); ok {
		nc = c
	}
	if nc == nil {
		return nil
	}
	return unwrapTimedConn(nc)
}

func resetConnTransferStats(conn any) {
	if nc := unwrapHTTPConn(conn); nc != nil {
		httpconn.ResetTransferStats(nc)
	}
}

func applyConnTransferStats(conn any, dir string, ev *metrics.TransferEvent) {
	if ev == nil {
		return
	}
	if nc := unwrapHTTPConn(conn); nc != nil {
		httpconn.TakeTransferStatsForDir(nc, dir).ApplyTo(ev)
	}
}

func (c *Client) recordTransfer(ctx context.Context, conn any, dir string, bytesRaw, bytesWire int64, compressed bool, duration time.Duration) {
	c.recordTransferWithPath(ctx, conn, c.telemetryPath(), dir, bytesRaw, bytesWire, compressed, duration)
}

func (c *Client) recordTransferWithPath(ctx context.Context, conn any, path, dir string, bytesRaw, bytesWire int64, compressed bool, duration time.Duration) {
	if path == "" {
		path = c.telemetryPath()
	}
	ev := metrics.TransferEvent{
		Dir:        dir,
		Path:       path,
		BytesRaw:   bytesRaw,
		BytesWire:  bytesWire,
		Compressed: compressed,
		DurationMS: duration.Milliseconds(),
	}
	applyConnTransferStats(conn, dir, &ev)
	c.RecordTransfer(ev)
	c.FlushTelemetryBestEffort(ctx)
}

// RecordRouting appends a sanitized routing event to <config>/logs/metrics.jsonl.
func (c *Client) RecordRouting(ev metrics.RoutingEvent) {
	c.recordMetricEvent(metrics.Event{
		Group:   metrics.GroupRouting,
		Role:    metrics.RoleClient,
		Ver:     c.telemetryVersion(),
		Routing: &ev,
	})
}

// TelemetryPrefPayload is the wire shape for GET/POST /u/telemetry-pref.
type TelemetryPrefPayload struct {
	Enabled   bool      `json:"enabled"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

func telemetryHTTPClient(hc *http.Client, timeout time.Duration) *http.Client {
	if hc != nil {
		cp := *hc
		if cp.Timeout == 0 || cp.Timeout > timeout {
			cp.Timeout = timeout
		}
		return &cp
	}
	return &http.Client{Transport: relayhttp.Shared(), Timeout: timeout}
}

// SyncTelemetryPref checks WANCTL_TELEMETRY first (returning immediately with zero
// HTTP calls when set). Otherwise, if relayURL and token are configured, it queries
// GET /u/telemetry-pref, reconciles by newest updated_at, and pushes local state
// back if local is strictly newer.
func SyncTelemetryPref(ctx context.Context, hc *http.Client, relayURL, token string) (bool, error) {
	if env := os.Getenv("WANCTL_TELEMETRY"); env != "" {
		return env == "on", nil
	}
	if relayURL == "" || token == "" {
		return config.TelemetryEnabled(), nil
	}
	origin, err := config.RelayHTTPOrigin(relayURL)
	if err != nil {
		return config.TelemetryEnabled(), err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, origin+"/u/telemetry-pref", nil)
	if err != nil {
		return config.TelemetryEnabled(), err
	}
	admission.SetBearer(req, token)
	resp, err := telemetryHTTPClient(hc, 5*time.Second).Do(req)
	if err != nil {
		return config.TelemetryEnabled(), err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return config.TelemetryEnabled(), fmt.Errorf("GET /u/telemetry-pref returned %s", resp.Status)
	}
	var remote TelemetryPrefPayload
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&remote); err != nil {
		return config.TelemetryEnabled(), err
	}
	pref, pushRemote, err := config.ReconcileTelemetryPref(remote.Enabled, remote.UpdatedAt)
	if err != nil {
		return config.TelemetryEnabled(), err
	}
	if pushRemote {
		_ = PushTelemetryPref(ctx, hc, relayURL, token, pref.Enabled, pref.UpdatedAt)
	}
	return pref.Enabled, nil
}

// PushTelemetryPref sends the user's telemetry preference to POST /u/telemetry-pref.
func PushTelemetryPref(ctx context.Context, hc *http.Client, relayURL, token string, enabled bool, updatedAt time.Time) error {
	if relayURL == "" || token == "" {
		return fmt.Errorf("not logged in or relay not configured")
	}
	origin, err := config.RelayHTTPOrigin(relayURL)
	if err != nil {
		return err
	}
	payload := TelemetryPrefPayload{Enabled: enabled}
	if !updatedAt.IsZero() {
		payload.UpdatedAt = updatedAt.UTC()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, origin+"/u/telemetry-pref", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	admission.SetBearer(req, token)
	resp, err := telemetryHTTPClient(hc, 5*time.Second).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if len(msg) > 0 {
			return fmt.Errorf("POST /u/telemetry-pref returned %s: %s", resp.Status, bytes.TrimSpace(msg))
		}
		return fmt.Errorf("POST /u/telemetry-pref returned %s", resp.Status)
	}
	return nil
}

type metricsIngestRequest struct {
	DeviceID string          `json:"device_id,omitempty"`
	Events   []metrics.Event `json:"events"`
}

// FlushMetrics reconciles telemetry preference (when WANCTL_TELEMETRY is unset)
// and, only if effective telemetry is on, uploads pending events from
// <config>/logs/metrics.jsonl in bounded batches to POST /metrics/ingest.
// When effective telemetry is off, zero HTTP requests are sent to /metrics/ingest.
func FlushMetrics(ctx context.Context, hc *http.Client, relayURL, token, deviceID string) (int, error) {
	return flushMetricsWithStore(ctx, hc, relayURL, token, deviceID, nil)
}

func flushMetricsWithStore(ctx context.Context, hc *http.Client, relayURL, token, deviceID string, store *eventlog.MetricsStore) (int, error) {
	if env := os.Getenv("WANCTL_TELEMETRY"); env != "" {
		if env != "on" {
			return 0, nil
		}
	} else {
		enabled, _ := SyncTelemetryPref(ctx, hc, relayURL, token)
		if !enabled {
			return 0, nil
		}
	}

	if relayURL == "" || token == "" {
		return 0, fmt.Errorf("not logged in or relay not configured")
	}
	origin, err := config.RelayHTTPOrigin(relayURL)
	if err != nil {
		return 0, err
	}
	if store == nil {
		store, err = eventlog.OpenMetrics()
		if err != nil {
			return 0, err
		}
	}

	client := telemetryHTTPClient(hc, 10*time.Second)
	uploaded := 0
	for {
		if err := ctx.Err(); err != nil {
			return uploaded, err
		}
		batch, err := store.ReadPendingMetrics(metrics.MaxBatchEvents)
		if err != nil {
			return uploaded, err
		}
		if len(batch) == 0 {
			return uploaded, nil
		}
		body, fitted, err := encodeIngestBatch(deviceID, batch)
		if err != nil {
			return uploaded, err
		}
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, origin+"/metrics/ingest", bytes.NewReader(body))
		if err != nil {
			cancel()
			return uploaded, err
		}
		req.Header.Set("Content-Type", "application/json")
		admission.SetBearer(req, token)
		resp, err := client.Do(req)
		cancel()
		if err != nil {
			return uploaded, err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return uploaded, fmt.Errorf("POST /metrics/ingest returned %s", resp.Status)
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
			return uploaded, err
		}
		uploaded += len(fitted)
	}
}

func encodeIngestBatch(deviceID string, batch []metrics.Event) ([]byte, []metrics.Event, error) {
	cur := batch
	for {
		raw, err := json.Marshal(metricsIngestRequest{DeviceID: deviceID, Events: cur})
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

// FlushTelemetry uploads pending local metrics if effective telemetry is enabled.
func (c *Client) FlushTelemetry(ctx context.Context) error {
	deviceID, _ := transport.LoadOrCreateDeviceID()
	_, err := flushMetricsWithStore(ctx, c.httpc, c.relayURL, c.token, deviceID, c.metricsStore)
	return err
}

// FlushTelemetryBestEffort performs a bounded, non-fatal telemetry flush after
// CLI client operations. When WANCTL_TELEMETRY=off it returns immediately with
// zero network traffic.
func (c *Client) FlushTelemetryBestEffort(ctx context.Context) {
	if env := os.Getenv("WANCTL_TELEMETRY"); env != "" && env != "on" {
		return
	}
	if !c.recordLocalMetrics {
		return
	}
	flushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = c.FlushTelemetry(flushCtx)
}
