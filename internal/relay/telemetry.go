package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"wanctl/internal/limits"
	"wanctl/internal/metrics"
	"wanctl/internal/relayhttp"
)

const (
	telemetrySweepInterval     = time.Hour
	telemetryRetentionEvents   = 7 * 24 * time.Hour
	telemetryRetentionHourly   = 90 * 24 * time.Hour
	telemetryMaxSinceWindow    = 365 * 24 * time.Hour
	telemetryUpstreamTimeout   = 10 * time.Second
	telemetrySweepQueryTimeout = 10 * time.Second
)

// TelemetryPref represents a namespace's cloud telemetry upload preference.
type TelemetryPref struct {
	Enabled   bool       `json:"enabled"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// TelemetryGroupStats summarizes counts and volumes for one event group.
type TelemetryGroupStats struct {
	Count        int64 `json:"count"`
	OKCount      int64 `json:"ok_count"`
	BytesRaw     int64 `json:"bytes_raw,omitempty"`
	BytesWire    int64 `json:"bytes_wire,omitempty"`
	DurationMS   int64 `json:"duration_ms,omitempty"`
	HedgeSent    int64 `json:"hedge_sent,omitempty"`
	HedgeWon     int64 `json:"hedge_won,omitempty"`
	LANAttempted int64 `json:"lan_attempted,omitempty"`
	LANOK        int64 `json:"lan_ok,omitempty"`
}

// TelemetryPathStats summarizes counts and transfer volumes for one transport path.
type TelemetryPathStats struct {
	Count      int64 `json:"count"`
	OKCount    int64 `json:"ok_count"`
	BytesRaw   int64 `json:"bytes_raw,omitempty"`
	BytesWire  int64 `json:"bytes_wire,omitempty"`
	DurationMS int64 `json:"duration_ms,omitempty"`
}

// TelemetryRelayStats summarizes routing metrics for one logical relay node.
type TelemetryRelayStats struct {
	Count        int64 `json:"count"`
	OKCount      int64 `json:"ok_count"`
	LANAttempted int64 `json:"lan_attempted,omitempty"`
	LANOK        int64 `json:"lan_ok,omitempty"`
}

// TelemetryHourlyBucket holds one hour's aggregated counters across a window.
type TelemetryHourlyBucket struct {
	BucketHour time.Time `json:"bucket_hour"`
	Count      int64     `json:"count"`
	OKCount    int64     `json:"ok_count"`
	BytesRaw   int64     `json:"bytes_raw,omitempty"`
	BytesWire  int64     `json:"bytes_wire,omitempty"`
	DurationMS int64     `json:"duration_ms,omitempty"`
}

// TelemetryMetricsReport is returned by GET /admin/metrics?format=json.
// It embeds metrics.StatsSummary so summary consumers and portal cards share
// exact field names alongside fleet breakdown maps.
type TelemetryMetricsReport struct {
	metrics.StatsSummary
	Namespace        string                         `json:"namespace,omitempty"`
	ActiveNamespaces int                            `json:"active_namespaces"`
	ByGroup          map[string]TelemetryGroupStats `json:"by_group,omitempty"`
	ByPath           map[string]TelemetryPathStats  `json:"by_path,omitempty"`
	ByRelay          map[string]TelemetryRelayStats `json:"by_relay,omitempty"`
	Series           []TelemetryHourlyBucket        `json:"series,omitempty"`
}

// TelemetryStore is an optional interface implemented by PGStore (and test
// doubles) so static-token and mocked AdminStore test doubles stay untouched.
type TelemetryStore interface {
	IngestTelemetry(ctx context.Context, namespace, deviceID string, events []metrics.Event) (inserted int, err error)
	GetTelemetryPref(ctx context.Context, namespace string) (TelemetryPref, bool, error)
	SetTelemetryPref(ctx context.Context, namespace string, enabled bool, updatedAt time.Time, force bool) (TelemetryPref, error)
	QueryTelemetryMetrics(ctx context.Context, namespace string, since, now time.Time) (TelemetryMetricsReport, error)
	SweepTelemetryRetention(ctx context.Context, now time.Time) (eventsDeleted, hourlyDeleted int64, err error)
}

// SetUpstreamRelay configures the upstream relay URL and admin secret used by
// DB-less satellites to forward /u/telemetry-pref and /metrics/ingest.
func (r *Relay) SetUpstreamRelay(upstreamURL, adminSecret string) {
	r.upstreamURL = strings.TrimRight(strings.TrimSpace(upstreamURL), "/")
	r.upstreamSecret = adminSecret
	r.upstreamSet = true
}

func (r *Relay) upstreamTarget() (string, string) {
	if r.upstreamSet {
		return r.upstreamURL, r.upstreamSecret
	}
	u := strings.TrimRight(strings.TrimSpace(os.Getenv("WANCTL_UPSTREAM_RELAY")), "/")
	if u == "" {
		return "", ""
	}
	sec := r.adminSecret
	if sec == "" {
		sec = os.Getenv("WANCTL_ADMIN_SECRET")
	}
	return u, sec
}

// ParseTelemetrySince parses a query window such as "24h", "30m", "7d", or "90d".
func ParseTelemetrySince(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 24 * time.Hour, nil
	}
	var d time.Duration
	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "D") {
		numStr := strings.TrimSpace(s[:len(s)-1])
		days, err := strconv.Atoi(numStr)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid since duration %q", raw)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		d, err = time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("invalid since duration %q", raw)
		}
	}
	if d <= 0 || d > telemetryMaxSinceWindow {
		return 0, fmt.Errorf("since duration %q out of range", raw)
	}
	return d, nil
}

func decodeStrictIngestPayload(w http.ResponseWriter, req *http.Request, allowNamespace bool) (namespace, deviceID string, events []metrics.Event, status int, msg string) {
	dec := json.NewDecoder(req.Body)
	dec.DisallowUnknownFields()

	var rawEvents []json.RawMessage
	if allowNamespace {
		var body struct {
			Namespace string            `json:"namespace"`
			DeviceID  string            `json:"device_id,omitempty"`
			Events    []json.RawMessage `json:"events"`
		}
		if err := dec.Decode(&body); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				return "", "", nil, http.StatusRequestEntityTooLarge, "request body too large"
			}
			return "", "", nil, http.StatusBadRequest, "invalid JSON body: " + err.Error()
		}
		namespace = strings.TrimSpace(body.Namespace)
		if namespace == "" {
			return "", "", nil, http.StatusBadRequest, "namespace is required"
		}
		deviceID = strings.TrimSpace(body.DeviceID)
		rawEvents = body.Events
	} else {
		var body struct {
			DeviceID string            `json:"device_id,omitempty"`
			Events   []json.RawMessage `json:"events"`
		}
		if err := dec.Decode(&body); err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				return "", "", nil, http.StatusRequestEntityTooLarge, "request body too large"
			}
			return "", "", nil, http.StatusBadRequest, "invalid JSON body: " + err.Error()
		}
		deviceID = strings.TrimSpace(body.DeviceID)
		rawEvents = body.Events
	}

	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return "", "", nil, http.StatusBadRequest, "trailing JSON tokens"
	}
	if rawEvents == nil {
		return "", "", nil, http.StatusBadRequest, "events array is required"
	}
	if len(rawEvents) > metrics.MaxBatchEvents {
		return "", "", nil, http.StatusBadRequest, fmt.Sprintf("batch exceeds %d events (%d)", metrics.MaxBatchEvents, len(rawEvents))
	}
	if deviceID != "" && (len(deviceID) > 128 || metrics.HasForbiddenContent(deviceID)) {
		return "", "", nil, http.StatusBadRequest, "invalid device_id"
	}

	events = make([]metrics.Event, 0, len(rawEvents))
	for i, raw := range rawEvents {
		ev, err := metrics.DecodeStrictEvent(raw)
		if err != nil {
			return "", "", nil, http.StatusBadRequest, fmt.Sprintf("event[%d]: %v", i, err)
		}
		events = append(events, ev)
	}
	if err := metrics.ValidateBatch(events); err != nil {
		return "", "", nil, http.StatusBadRequest, err.Error()
	}
	return namespace, deviceID, events, 0, ""
}

func metricsIngestPOST(w http.ResponseWriter, req *http.Request) bool {
	if req.Method == http.MethodHead {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(relayhttp.LANMetricsHeader, "1")
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	return requireMethod(w, req, http.MethodPost, http.MethodHead)
}

func (r *Relay) handleMetricsIngest(w http.ResponseWriter, req *http.Request) {
	ns, ok := r.auth(w, req)
	if !ok {
		writeErrorToken(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.portalNS != "" && ns == r.portalNS {
		writeErrorToken(w, http.StatusForbidden, "forbidden")
		return
	}
	if !metricsIngestPOST(w, req) {
		return
	}

	_, deviceID, events, errStatus, errMsg := decodeStrictIngestPayload(w, req, false)
	if errStatus != 0 {
		http.Error(w, errMsg, errStatus)
		return
	}

	if r.admin == nil {
		upURL, upSecret := r.upstreamTarget()
		if upURL == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		r.forwardUpstreamIngest(req.Context(), w, upURL, upSecret, ns, deviceID, events)
		return
	}

	store, ok := requireStore[TelemetryStore](w, r.admin, "telemetry store is not configured")
	if !ok {
		return
	}
	inserted, err := store.IngestTelemetry(req.Context(), ns, deviceID, events)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	r.maybeSweepTelemetry(store)
	writeJSON(w, map[string]int{"accepted": len(events), "inserted": inserted})
}

func (r *Relay) adminMetricsIngest(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !metricsIngestPOST(w, req) {
		return
	}
	store, ok := requireStore[TelemetryStore](w, r.admin, "telemetry store is not configured")
	if !ok {
		return
	}
	ns, deviceID, events, errStatus, errMsg := decodeStrictIngestPayload(w, req, true)
	if errStatus != 0 {
		http.Error(w, errMsg, errStatus)
		return
	}
	inserted, err := store.IngestTelemetry(req.Context(), ns, deviceID, events)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	r.maybeSweepTelemetry(store)
	writeJSON(w, map[string]int{"accepted": len(events), "inserted": inserted})
}

func (r *Relay) forwardUpstreamIngest(ctx context.Context, w http.ResponseWriter, upURL, upSecret, ns, deviceID string, events []metrics.Event) {
	var support relayhttp.LANMetricsSupport
	endpoint := upURL + "/admin/metrics/ingest"
	auth := http.Header{"X-Admin-Secret": {upSecret}}
	client := r.upstreamHTTPClient()
	events = metrics.ForIngest(events, func() bool {
		return support.Check(ctx, client, endpoint, auth)
	})
	payload := metrics.IngestRequest{Namespace: ns, DeviceID: deviceID, Events: events}
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if int64(len(raw)) > limits.RelayMetricsBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	fwdCtx, cancel := context.WithTimeout(ctx, telemetryUpstreamTimeout)
	defer cancel()
	resp, err := support.Post(fwdCtx, client, endpoint, auth, raw, payload.LegacyJSON)
	if err != nil {
		http.Error(w, "upstream relay unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	relayUpstreamResponse(w, resp)
}

func (r *Relay) userTelemetryPref(w http.ResponseWriter, req *http.Request) {
	ns, ok := r.auth(w, req)
	if !ok {
		writeErrorToken(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.portalNS != "" && ns == r.portalNS {
		writeErrorToken(w, http.StatusForbidden, "forbidden")
		return
	}
	if !requireMethod(w, req, http.MethodGet, http.MethodPost) {
		return
	}

	w.Header().Set(relayhttp.LANMetricsHeader, "1")
	if r.admin == nil {
		upURL, upSecret := r.upstreamTarget()
		if upURL == "" {
			http.Error(w, "Postgres admin store is not configured", http.StatusServiceUnavailable)
			return
		}
		r.forwardUpstreamTelemetryPref(w, req, upURL, upSecret, ns)
		return
	}

	store, ok := requireStore[TelemetryStore](w, r.admin, "telemetry store is not configured")
	if !ok {
		return
	}
	switch req.Method {
	case http.MethodGet:
		pref, _, err := store.GetTelemetryPref(req.Context(), ns)
		writeJSONOrError(w, pref, err)
	case http.MethodPost:
		var body struct {
			Enabled   *bool      `json:"enabled"`
			UpdatedAt *time.Time `json:"updated_at,omitempty"`
		}
		if !decodeJSON(w, req, &body) || body.Enabled == nil {
			if body.Enabled == nil {
				http.Error(w, "enabled is required", http.StatusBadRequest)
			}
			return
		}
		r.applyTelemetryPref(req.Context(), w, store, ns, *body.Enabled, body.UpdatedAt)
	}
}

func (r *Relay) forwardUpstreamTelemetryPref(w http.ResponseWriter, req *http.Request, upURL, upSecret, ns string) {
	fwdCtx, cancel := context.WithTimeout(req.Context(), telemetryUpstreamTimeout)
	defer cancel()

	var fwdReq *http.Request
	var err error
	switch req.Method {
	case http.MethodGet:
		target := upURL + "/admin/telemetry-pref?namespace=" + url.QueryEscape(ns)
		fwdReq, err = http.NewRequestWithContext(fwdCtx, http.MethodGet, target, nil)
	case http.MethodPost:
		var body struct {
			Enabled   *bool      `json:"enabled"`
			UpdatedAt *time.Time `json:"updated_at,omitempty"`
		}
		if !decodeJSON(w, req, &body) {
			return
		}
		if body.Enabled == nil {
			http.Error(w, "enabled is required", http.StatusBadRequest)
			return
		}
		raw, mErr := json.Marshal(struct {
			Namespace string     `json:"namespace"`
			Enabled   bool       `json:"enabled"`
			UpdatedAt *time.Time `json:"updated_at,omitempty"`
		}{
			Namespace: ns,
			Enabled:   *body.Enabled,
			UpdatedAt: body.UpdatedAt,
		})
		if mErr != nil {
			http.Error(w, mErr.Error(), http.StatusInternalServerError)
			return
		}
		fwdReq, err = http.NewRequestWithContext(fwdCtx, http.MethodPost, upURL+"/admin/telemetry-pref", bytes.NewReader(raw))
		if err == nil {
			fwdReq.Header.Set("Content-Type", "application/json")
		}
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	fwdReq.Header.Set("X-Admin-Secret", upSecret)

	resp, err := r.upstreamHTTPClient().Do(fwdReq)
	if err != nil {
		http.Error(w, "upstream relay unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	relayUpstreamResponse(w, resp)
}

func (r *Relay) adminTelemetryPref(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet, http.MethodPost) {
		return
	}
	store, ok := requireStore[TelemetryStore](w, r.admin, "telemetry store is not configured")
	if !ok {
		return
	}
	switch req.Method {
	case http.MethodGet:
		ns, ok := requireQueryParam(w, req, "namespace")
		if !ok {
			return
		}
		pref, _, err := store.GetTelemetryPref(req.Context(), ns)
		writeJSONOrError(w, pref, err)
	case http.MethodPost:
		var body struct {
			Namespace string     `json:"namespace"`
			Enabled   *bool      `json:"enabled"`
			UpdatedAt *time.Time `json:"updated_at,omitempty"`
		}
		if !decodeJSON(w, req, &body) {
			return
		}
		ns := strings.TrimSpace(body.Namespace)
		if ns == "" || body.Enabled == nil {
			http.Error(w, "namespace and enabled are required", http.StatusBadRequest)
			return
		}
		r.applyTelemetryPref(req.Context(), w, store, ns, *body.Enabled, body.UpdatedAt)
	}
}

func (r *Relay) applyTelemetryPref(ctx context.Context, w http.ResponseWriter, store TelemetryStore, ns string, enabled bool, updatedAt *time.Time) {
	now := r.now().UTC()
	ts := now
	force := true
	if updatedAt != nil && !updatedAt.IsZero() {
		ts = updatedAt.UTC()
		force = false
		if maxFuture := now.Add(time.Minute); ts.After(maxFuture) {
			ts = maxFuture
		}
	}
	pref, err := store.SetTelemetryPref(ctx, ns, enabled, ts, force)
	if errors.Is(err, ErrNoSuchUser) {
		writeErrorToken(w, http.StatusNotFound, ErrNoSuchUser.Error())
		return
	}
	writeJSONOrError(w, pref, err)
}

func (r *Relay) adminMetrics(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	store, ok := requireStore[TelemetryStore](w, r.admin, "telemetry store is not configured")
	if !ok {
		return
	}
	sinceDur, err := ParseTelemetrySince(req.URL.Query().Get("since"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	format := strings.ToLower(strings.TrimSpace(req.URL.Query().Get("format")))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "prometheus" {
		http.Error(w, "invalid format: must be json or prometheus", http.StatusBadRequest)
		return
	}
	ns := strings.TrimSpace(req.URL.Query().Get("namespace"))
	now := r.now().UTC()
	report, err := store.QueryTelemetryMetrics(req.Context(), ns, now.Add(-sinceDur), now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if format == "prometheus" {
		writePrometheusMetrics(w, report)
		return
	}
	writeJSON(w, report)
}

func (r *Relay) adminMetricsSummary(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	store, ok := requireStore[TelemetryStore](w, r.admin, "telemetry store is not configured")
	if !ok {
		return
	}
	ns, ok := requireQueryParam(w, req, "namespace")
	if !ok {
		return
	}
	sinceDur, err := ParseTelemetrySince(req.URL.Query().Get("since"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	now := r.now().UTC()
	report, err := store.QueryTelemetryMetrics(req.Context(), ns, now.Add(-sinceDur), now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, report.StatsSummary)
}

func writePrometheusMetrics(w http.ResponseWriter, report TelemetryMetricsReport) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var b strings.Builder

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_events_total Total telemetry events in query window.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_events_total gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_events_total %d\n", report.TotalEvents)

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_active_namespaces Distinct namespaces reporting telemetry in query window.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_active_namespaces gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_active_namespaces %d\n", report.ActiveNamespaces)

	if len(report.ByGroup) > 0 {
		fmt.Fprintf(&b, "# HELP wanctl_telemetry_group_events_total Telemetry events by group.\n")
		fmt.Fprintf(&b, "# TYPE wanctl_telemetry_group_events_total gauge\n")
		groups := make([]string, 0, len(report.ByGroup))
		for g := range report.ByGroup {
			groups = append(groups, g)
		}
		sort.Strings(groups)
		for _, g := range groups {
			st := report.ByGroup[g]
			fmt.Fprintf(&b, "wanctl_telemetry_group_events_total{group=%q,status=\"ok\"} %d\n", g, st.OKCount)
			fmt.Fprintf(&b, "wanctl_telemetry_group_events_total{group=%q,status=\"err\"} %d\n", g, st.Count-st.OKCount)
		}
	}

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_sessions_total Session events by status.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_sessions_total gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_sessions_total{status=\"ok\"} %d\n", report.SessionOK)
	fmt.Fprintf(&b, "wanctl_telemetry_sessions_total{status=\"err\"} %d\n", report.SessionErr)

	if len(report.ByPath) > 0 {
		fmt.Fprintf(&b, "# HELP wanctl_telemetry_path_events_total Telemetry events by transport path.\n")
		fmt.Fprintf(&b, "# TYPE wanctl_telemetry_path_events_total gauge\n")
		paths := make([]string, 0, len(report.ByPath))
		for p := range report.ByPath {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			st := report.ByPath[p]
			fmt.Fprintf(&b, "wanctl_telemetry_path_events_total{path=%q} %d\n", p, st.Count)
		}
	}

	if len(report.ByRelay) > 0 {
		fmt.Fprintf(&b, "# HELP wanctl_telemetry_relay_events_total Routing events by relay node ID.\n")
		fmt.Fprintf(&b, "# TYPE wanctl_telemetry_relay_events_total gauge\n")
		relays := make([]string, 0, len(report.ByRelay))
		for id := range report.ByRelay {
			relays = append(relays, id)
		}
		sort.Strings(relays)
		for _, id := range relays {
			st := report.ByRelay[id]
			fmt.Fprintf(&b, "wanctl_telemetry_relay_events_total{relay_id=%q} %d\n", id, st.Count)
		}
	}

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_transfer_bytes_raw_total Raw transfer bytes.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_transfer_bytes_raw_total gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_transfer_bytes_raw_total %d\n", report.BytesRaw)

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_transfer_bytes_wire_total Wire transfer bytes.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_transfer_bytes_wire_total gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_transfer_bytes_wire_total %d\n", report.BytesWire)

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_transfer_duration_ms_total Total transfer duration in milliseconds.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_transfer_duration_ms_total gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_transfer_duration_ms_total %d\n", report.TransferDurationMS)

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_hedge_total Hedged transfer counters.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_hedge_total gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_hedge_total{outcome=\"sent\"} %d\n", report.HedgeSent)
	fmt.Fprintf(&b, "wanctl_telemetry_hedge_total{outcome=\"won\"} %d\n", report.HedgeWon)

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_lan_attempts_total LAN direct connection attempts.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_lan_attempts_total gauge\n")
	fmt.Fprintf(&b, "wanctl_telemetry_lan_attempts_total{status=\"ok\"} %d\n", report.LANOK)
	fmt.Fprintf(&b, "wanctl_telemetry_lan_attempts_total{status=\"fail\"} %d\n", report.LANAttempted-report.LANOK)

	fmt.Fprintf(&b, "# HELP wanctl_telemetry_latency_ms Summary latency percentiles in milliseconds.\n")
	fmt.Fprintf(&b, "# TYPE wanctl_telemetry_latency_ms gauge\n")
	writeLatencyMetric := func(metric string, s metrics.LatencySummary) {
		fmt.Fprintf(&b, "wanctl_telemetry_latency_ms{metric=%q,quantile=\"0.5\"} %d\n", metric, s.P50MS)
		fmt.Fprintf(&b, "wanctl_telemetry_latency_ms{metric=%q,quantile=\"0.95\"} %d\n", metric, s.P95MS)
		fmt.Fprintf(&b, "wanctl_telemetry_latency_ms{metric=%q,quantile=\"max\"} %d\n", metric, s.MaxMS)
	}
	writeLatencyMetric("dial", report.DialMS)
	writeLatencyMetric("tls", report.TLSMS)
	writeLatencyMetric("first_byte", report.FirstByteMS)
	writeLatencyMetric("p50_chunk", report.P50ChunkMS)
	writeLatencyMetric("p95_chunk", report.P95ChunkMS)

	if len(report.ErrorBreakdown) > 0 {
		fmt.Fprintf(&b, "# HELP wanctl_telemetry_errors_total Session errors by bounded error code.\n")
		fmt.Fprintf(&b, "# TYPE wanctl_telemetry_errors_total gauge\n")
		codes := make([]string, 0, len(report.ErrorBreakdown))
		for c := range report.ErrorBreakdown {
			codes = append(codes, c)
		}
		sort.Strings(codes)
		for _, c := range codes {
			fmt.Fprintf(&b, "wanctl_telemetry_errors_total{err_code=%q} %d\n", c, report.ErrorBreakdown[c])
		}
	}

	_, _ = io.WriteString(w, b.String())
}

func relayUpstreamResponse(w http.ResponseWriter, resp *http.Response) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, limits.RelayMetricsBodyBytes+1))
	if err != nil {
		http.Error(w, "upstream read error", http.StatusBadGateway)
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (r *Relay) upstreamHTTPClient() *http.Client {
	if r.upstreamClient != nil {
		return r.upstreamClient
	}
	return &http.Client{Timeout: telemetryUpstreamTimeout}
}

func (r *Relay) maybeSweepTelemetry(store TelemetryStore) {
	now := r.now().UTC()
	nowUnix := now.UnixNano()
	last := r.telemetryLastSweep.Load()
	if last != 0 && nowUnix-last < int64(telemetrySweepInterval) {
		return
	}
	if !r.telemetryLastSweep.CompareAndSwap(last, nowUnix) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), telemetrySweepQueryTimeout)
	defer cancel()
	if _, _, err := store.SweepTelemetryRetention(ctx, now); err != nil {
		log.Printf("relay: telemetry retention sweep failed: %v", err)
	}
}

func (r *Relay) startTelemetrySweeper() {
	r.telemetrySweepOnce.Do(func() {
		go func() {
			delay := telemetrySweepJitter(time.Minute, 5*time.Minute)
			timer := time.NewTimer(delay)
			defer timer.Stop()
			for {
				select {
				case <-r.telemetrySweepStop:
					return
				case <-timer.C:
					if store := r.telemetryStore; store != nil {
						now := r.now().UTC()
						r.telemetryLastSweep.Store(now.UnixNano())
						ctx, cancel := context.WithTimeout(context.Background(), telemetrySweepQueryTimeout)
						if _, _, err := store.SweepTelemetryRetention(ctx, now); err != nil {
							log.Printf("relay: telemetry retention sweep failed: %v", err)
						}
						cancel()
					}
					timer.Reset(telemetrySweepJitter(55*time.Minute, 65*time.Minute))
				}
			}
		}()
	})
}

// Close stops background telemetry sweepers started by the Relay.
func (r *Relay) Close() {
	r.telemetryStopOnce.Do(func() {
		close(r.telemetrySweepStop)
	})
}

func telemetrySweepJitter(minD, maxD time.Duration) time.Duration {
	if maxD <= minD {
		return minD
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return minD
	}
	span := uint64(maxD - minD)
	offset := binary.LittleEndian.Uint64(b[:]) % span
	return minD + time.Duration(offset)
}
