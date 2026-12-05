package portal

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

// handleApprovalPhone reads (GET) or sets (POST {device}; empty withdraws) the
// signed-in owner's approval phone (ADR 0015).
func (s *Server) handleApprovalPhone(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ns, ok := s.requireNS(w, r)
		if !ok {
			return
		}
		device, err := s.storedApprovalPhone(ns)
		if err != nil {
			http.Error(w, "relay unreachable", http.StatusBadGateway)
			return
		}
		online := false
		if phone := s.phoneSupervisor(); phone != nil && device != "" {
			if watched, up := phone.status(ns); watched == device {
				online = up
			}
		}
		writeJSON(w, map[string]any{"device": device, "online": online})
	case http.MethodPost:
		s.handleApprovalPhoneWrite(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleApprovalPhoneWrite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Device string `json:"device"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	var ns string
	if body.Device == "" {
		var ok bool
		if ns, ok = s.requireNS(w, r); !ok {
			return
		}
	} else {
		var ok bool
		if ns, ok = s.requireDeviceOwner(w, r, body.Device); !ok {
			return
		}
		phone := s.phoneSupervisor()
		if phone == nil {
			http.Error(w, "portal console not wired (set WANCTL_RELAY, WANCTL_PORTAL_TOKEN)", http.StatusServiceUnavailable)
			return
		}
		if err := phone.testPush(r.Context(), ns, body.Device, body.Device); err != nil {
			if errors.Is(err, errPhoneIncapable) {
				http.Error(w, "approval_phone_incapable", http.StatusUnprocessableEntity)
				return
			}
			http.Error(w, "approval_phone_unreachable", http.StatusConflict)
			return
		}
	}
	if status := s.proxyAdmin(w, http.MethodPost, "/admin/approval-phone", nil, map[string]any{
		"namespace": ns, "device": body.Device,
	}); status >= 200 && status < 300 {
		if phone := s.phoneSupervisor(); phone != nil {
			phone.triggerReconcile()
		}
	}
}

func (s *Server) phoneSupervisor() *phoneSupervisor {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	return s.phone
}

func (s *Server) storedApprovalPhone(ns string) (string, error) {
	var out struct {
		Device string `json:"device"`
	}
	err := adminDecodeGet(s.adminReq, "read approval phone", "/admin/approval-phone", url.Values{"namespace": {ns}}, &out)
	return out.Device, err
}
