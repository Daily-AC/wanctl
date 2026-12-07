package portal

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"wanctl/internal/serverlog"
)

func (s *Server) handleAdminMetrics(w http.ResponseWriter, r *http.Request) {
	if s.adminSecret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Admin-Secret")), []byte(s.adminSecret)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireWired(w) {
		return
	}
	q := url.Values{}
	if since := strings.TrimSpace(r.URL.Query().Get("since")); since != "" {
		q.Set("since", since)
	}
	if format := strings.TrimSpace(r.URL.Query().Get("format")); format != "" {
		q.Set("format", format)
	}
	if ns := strings.TrimSpace(r.URL.Query().Get("namespace")); ns != "" {
		q.Set("namespace", ns)
	}
	resp, err := s.adminReq(http.MethodGet, "/admin/metrics", q, nil)
	if err != nil {
		http.Error(w, "relay unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, serverlog.MaxResponseBytes))
}

func (s *Server) handleTelemetryPref(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.proxyGet(w, ns, "/admin/telemetry-pref")
	case http.MethodPost:
		raw := map[string]json.RawMessage{}
		if r.Body != nil {
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				http.Error(w, "invalid JSON body", http.StatusBadRequest)
				return
			}
		}
		for k := range raw {
			if k != "enabled" {
				http.Error(w, fmt.Sprintf("unknown field %q", k), http.StatusBadRequest)
				return
			}
		}
		rawEnabled, hasEnabled := raw["enabled"]
		if !hasEnabled {
			http.Error(w, "missing enabled", http.StatusBadRequest)
			return
		}
		var enabled *bool
		if err := json.Unmarshal(rawEnabled, &enabled); err != nil || enabled == nil {
			http.Error(w, "enabled must be a boolean", http.StatusBadRequest)
			return
		}
		s.proxyAdmin(w, http.MethodPost, "/admin/telemetry-pref", nil, map[string]any{
			"namespace": ns,
			"enabled":   *enabled,
		})
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTelemetrySummary(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}
	since := strings.TrimSpace(r.URL.Query().Get("since"))
	if since == "" {
		since = "24h"
	}
	q := url.Values{
		"namespace": {ns},
		"since":     {since},
	}
	s.proxyAdmin(w, http.MethodGet, "/admin/metrics/summary", q, nil)
}
