package portal

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/transport"
)

// Kept outside web/ so handleAsset does not expose the unfilled template.
//
//go:embed webfetch-skill.md
var webFetchSkill []byte

const (
	skillRelayPlaceholder  = "@WANCTL_RELAY@"
	skillPortalPlaceholder = "@WANCTL_PORTAL@"
)

func requireGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return false
	}
	return true
}

// handleWebFetchSkill serves the credential-free Agent Skill Markdown from config alone.
func (s *Server) handleWebFetchSkill(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	if s.relayPublic == "" {
		http.NotFound(w, r)
		return
	}
	body := bytes.ReplaceAll(webFetchSkill, []byte(skillRelayPlaceholder), []byte(s.relayPublic))
	body = bytes.ReplaceAll(body, []byte(skillPortalPlaceholder), []byte(s.requestOrigin(r)))
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Write(body)
}

func (s *Server) handleWebFetchHelp(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	s.render(w, "webfetch-help.html", map[string]any{"Relay": s.relayPublic})
}

func (s *Server) handleWebFetchConnect(w http.ResponseWriter, r *http.Request) {
	if !requireGET(w, r) {
		return
	}
	ns, ok := s.pageAuth(w, r, "/webfetch/connect")
	if !ok {
		return
	}
	resp, err := s.hc.Get(s.relayURL + "/webfetch/v1?format=json")
	if err != nil {
		s.renderStatus(w, http.StatusServiceUnavailable, "webfetch-connect.html", map[string]any{"NS": ns})
		return
	}
	defer resp.Body.Close()
	var entry struct {
		Protocol string `json:"protocol"`
		Template string `json:"start_url_template"`
	}
	const suffix = "/webfetch/new/{client_nonce}"
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&entry) != nil ||
		entry.Protocol != "wanctl.webfetch.v1" || !strings.HasSuffix(entry.Template, suffix) {
		s.renderStatus(w, http.StatusServiceUnavailable, "webfetch-connect.html", map[string]any{"NS": ns})
		return
	}
	origin := strings.TrimSuffix(entry.Template, suffix)
	if relayPublicOrigin(origin) != origin {
		http.Error(w, "invalid WebFetch discovery origin", http.StatusBadGateway)
		return
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		http.Error(w, "cannot generate a fresh connection", http.StatusInternalServerError)
		return
	}
	startURL := origin + "/webfetch/new/" + hex.EncodeToString(nonce[:])
	s.render(w, "webfetch-connect.html", map[string]any{
		"NS": ns, "Relay": origin, "StartURL": startURL,
		"HelpURL": s.requestOrigin(r) + "/webfetch/help", "SkillURL": s.requestOrigin(r) + "/webfetch/skill",
	})
}

type delegationDevice = relayDevice

func validDelegationRequestID(id string) bool {
	if len(id) < 8 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *Server) delegationRequest(w http.ResponseWriter, ns, id string) (delegation.Request, bool) {
	out, status, err := s.loadDelegationRequest(ns, id)
	if err != nil {
		http.Error(w, err.Error(), status)
		return delegation.Request{}, false
	}
	return out, true
}

func (s *Server) loadDelegationRequest(ns, id string) (delegation.Request, int, error) {
	var out delegation.Request
	if !validDelegationRequestID(id) {
		return out, http.StatusBadRequest, errors.New("invalid request id")
	}
	resp, err := s.adminReq(http.MethodGet, "/admin/delegations/request", url.Values{"namespace": {ns}, "id": {id}}, nil)
	if err != nil {
		return out, http.StatusBadGateway, errors.New("relay unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return out, resp.StatusCode, errors.New(strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return out, http.StatusBadGateway, errors.New("invalid relay response")
	}
	// Once decided, only the owning namespace may read the grant.
	if out.Namespace != "" && out.Namespace != ns {
		return delegation.Request{}, http.StatusForbidden, errors.New("forbidden")
	}
	return out, http.StatusOK, nil
}

func (s *Server) delegationDevices(w http.ResponseWriter, ns string) ([]relayDevice, bool) {
	var out struct {
		Devices []relayDevice `json:"devices"`
	}
	if !s.adminGetJSON(w, "/admin/devices", url.Values{"namespace": {ns}}, &out) {
		return nil, false
	}
	owned := []relayDevice{}
	for _, d := range out.Devices {
		if d.ownedBy(ns) && transport.ValidFingerprint(d.Fingerprint) {
			owned = append(owned, d)
		}
	}
	return owned, true
}

func (s *Server) handleDelegationPage(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("request")
	if !validDelegationRequestID(id) {
		s.renderStatus(w, http.StatusBadRequest, "delegation-error.html", map[string]any{"Status": http.StatusBadRequest})
		return
	}
	ns, ok := s.pageAuth(w, r, "/webfetch/approve?"+url.Values{"request": {id}}.Encode())
	if !ok {
		return
	}
	req, statusCode, err := s.loadDelegationRequest(ns, id)
	if err != nil {
		// Never render another owner's grant or raw relay errors.
		s.renderStatus(w, statusCode, "delegation-error.html", map[string]any{"NS": ns, "Status": statusCode})
		return
	}
	pending := req.Status == "pending" && time.Now().Before(req.RequestExpiresAt)
	var devices []relayDevice
	if pending {
		if devices, ok = s.delegationDevices(w, ns); !ok {
			return
		}
	}
	status := req.Status
	if (req.Status == "pending" && !pending) || (req.Status == "approved" && req.ExpiresAt != nil && !time.Now().Before(*req.ExpiresAt)) {
		status = "expired"
	}
	s.render(w, "delegation.html", map[string]any{"NS": ns, "Request": req, "Devices": devices, "Pending": pending, "Status": status})
}

func (s *Server) handleDelegationRequest(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}
	if req, ok := s.delegationRequest(w, ns, r.URL.Query().Get("id")); ok {
		writeJSON(w, req)
	}
}

func (s *Server) handleDelegationApprove(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}
	var body struct {
		RequestID             string            `json:"request_id"`
		Devices               []string          `json:"devices"`
		Minutes               int               `json:"minutes"`
		Confirmed             bool              `json:"confirmed"`
		ControllerFingerprint string            `json:"controller_fingerprint"`
		DeviceFingerprints    map[string]string `json:"device_fingerprints"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Confirmed ||
		len(body.Devices) == 0 || len(body.Devices) > 16 || body.Minutes < 1 || body.Minutes > delegation.MaxGrantMinutes {
		http.Error(w, "select 1 to 16 devices, confirm identities and choose 1 to "+strconv.Itoa(delegation.MaxGrantMinutes)+" minutes", http.StatusBadRequest)
		return
	}
	req, ok := s.delegationRequest(w, ns, body.RequestID)
	if !ok {
		return
	}
	if req.Status != "pending" || !time.Now().Before(req.RequestExpiresAt) {
		http.Error(w, "request is no longer pending", http.StatusConflict)
		return
	}
	if req.ControllerFingerprint != body.ControllerFingerprint {
		http.Error(w, "controller identity changed; reload before confirming", http.StatusConflict)
		return
	}
	owned, ok := s.delegationDevices(w, ns)
	if !ok {
		return
	}
	fingerprints := make(map[string]string, len(owned))
	for _, d := range owned {
		fingerprints[d.Name] = d.Fingerprint
	}
	seen := map[string]bool{}
	for _, id := range body.Devices {
		if fingerprints[id] == "" || seen[id] {
			http.Error(w, "device not owned by you or selected twice", http.StatusForbidden)
			return
		}
		if body.DeviceFingerprints[id] != fingerprints[id] {
			http.Error(w, "device identity changed; reload before confirming", http.StatusConflict)
			return
		}
		seen[id] = true
	}
	s.proxyAdmin(w, http.MethodPost, "/admin/delegations/approve", nil, map[string]any{
		"namespace": ns, "request_id": body.RequestID, "devices": body.Devices, "minutes": body.Minutes,
		"controller_fingerprint": body.ControllerFingerprint, "device_fingerprints": body.DeviceFingerprints,
	})
}

func (s *Server) handleDelegationReject(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}
	var body struct {
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !validDelegationRequestID(body.RequestID) {
		http.Error(w, "invalid request id", http.StatusBadRequest)
		return
	}
	s.proxyAdmin(w, http.MethodPost, "/admin/delegations/reject", nil, map[string]string{"namespace": ns, "request_id": body.RequestID})
}
