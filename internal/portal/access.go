package portal

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Access requests: applicants authenticate on their GitHub principal alone
// (subject always comes from the session, never the body); queue reads and
// decisions are admin-only.
const accessNoteMax = 200 // mirrors relay.accessNoteMax

type accessStatus struct {
	Status    string     `json:"status"`
	CanApply  bool       `json:"can_apply"`
	RetryAt   *time.Time `json:"retry_at,omitempty"`
	EmailHint string     `json:"email_hint,omitempty"`
}

func (s *Server) accessStatusFor(p *principal) (accessStatus, error) {
	out := accessStatus{Status: "none", CanApply: true}
	err := adminDecodeGet(s.adminReq, "access status", "/admin/access-requests/status",
		url.Values{"provider": {p.Provider}, "subject": {p.Subject}}, &out)
	return out, err
}

func (s *Server) handleAccessRequest(w http.ResponseWriter, r *http.Request) {
	if !s.oauthEnabled() {
		http.NotFound(w, r)
		return
	}
	p := s.principalFrom(r)
	if p == nil {
		http.Error(w, "not signed in", http.StatusUnauthorized)
		return
	}
	switch _, _, status, _ := s.resolveNamespace(p); status {
	case resolveOK, resolveNeedsEmail:
		http.Error(w, "already admitted", http.StatusConflict)
		return
	case resolveDisabled:
		http.Error(w, accountDisabledBody, http.StatusForbidden)
		return
	}
	if s.emailGate() {
		c, err := s.contactFor(p)
		if err != nil {
			http.Error(w, "relay unreachable", http.StatusBadGateway)
			return
		}
		if c.confirmed() == "" {
			http.Error(w, emailRequiredBody, http.StatusForbidden)
			return
		}
	}
	var in struct {
		Note string `json:"note"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&in)
	}
	s.proxyAdmin(w, http.MethodPost, "/admin/access-requests", nil, map[string]string{
		"provider": p.Provider,
		"subject":  p.Subject,
		"login":    p.Login,
		"note":     strings.TrimSpace(in.Note),
	})
}

func (s *Server) handleAccessRequests(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); ok {
		s.proxyAdmin(w, http.MethodGet, "/admin/access-requests", nil, nil)
	}
}

func (s *Server) handleAccessDecide(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	var in struct {
		ID       int    `json:"id"`
		Decision string `json:"decision"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&in)
	}
	decision := strings.TrimSpace(in.Decision)
	resp, err := s.adminReq(http.MethodPost, "/admin/access-requests/decide", nil, map[string]any{
		"id": in.ID, "decision": decision, "decided_by": ns,
	})
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && strings.EqualFold(decision, "approved") && s.mailEnabled() {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			http.Error(w, "relay response incomplete", http.StatusBadGateway)
			return
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var request struct {
			ID     int    `json:"id"`
			Login  string `json:"login"`
			Email  string `json:"email"`
			Status string `json:"status"`
		}
		if json.Unmarshal(body, &request) == nil && request.Status == "approved" && request.Email != "" {
			origin := s.requestOrigin(r)
			go func() {
				message, err := approvalMail(request.Login, origin)
				if err == nil {
					err = s.mail.Send(request.Email, message)
				}
				if err != nil {
					log.Printf("portal: approval mail request %d: %s", request.ID, mailError(err, request.Email))
					return
				}
				log.Printf("portal: approval mail for %s sent (request %d)", request.Login, request.ID)
			}()
		}
	}
	copyResp(w, resp)
}
