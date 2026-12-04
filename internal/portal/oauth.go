package portal

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Human consent leg of OAuth 2.1 for the hosted MCP endpoint (ADR 0008).
// Parameters are forwarded verbatim for relay-side validation.
var oauthAuthorizeParams = []string{
	"client_id", "redirect_uri", "response_type", "code_challenge",
	"code_challenge_method", "state", "scope", "resource",
}

const maxOAuthParam = 2048

func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	in := r.URL.Query()
	forward := map[string]string{}
	query := url.Values{}
	for _, name := range oauthAuthorizeParams {
		v := in.Get(name)
		if len(v) > maxOAuthParam {
			s.renderOAuthError(w, http.StatusBadRequest, name+" is too long")
			return
		}
		forward[name] = v
		if v != "" {
			query.Set(name, v)
		}
	}
	ns, ok := s.pageAuth(w, r, "/oauth/authorize?"+query.Encode())
	if !ok {
		return
	}
	resp, err := s.adminReq(http.MethodPost, "/admin/oauth/authorize-request", nil, forward)
	if err != nil {
		s.renderOAuthError(w, http.StatusBadGateway, "relay unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Show relay validation errors locally to avoid becoming an open redirect.
		s.renderOAuthError(w, http.StatusBadRequest, oauthErrorText(resp.Body))
		return
	}
	var out struct {
		RequestID   string `json:"request_id"`
		ClientName  string `json:"client_name"`
		RedirectURI string `json:"redirect_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.RequestID == "" {
		s.renderOAuthError(w, http.StatusBadGateway, "the relay returned an unreadable authorization request")
		return
	}
	s.render(w, "oauth.html", map[string]any{
		"NS":         ns,
		"ClientName": out.ClientName,
		"RequestID":  out.RequestID,
		"ClientHost": urlHost(out.RedirectURI, out.RedirectURI),
	})
}

func (s *Server) handleOAuthDecide(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}
	var body struct {
		RequestID string `json:"request_id"`
		Allow     bool   `json:"allow"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.RequestID == "" {
		http.Error(w, "request_id required", http.StatusBadRequest)
		return
	}
	path, payload := "/admin/oauth/deny", map[string]string{"request_id": body.RequestID}
	if body.Allow {
		path = "/admin/oauth/approve"
		payload["namespace"] = ns
	}
	s.proxyAdmin(w, http.MethodPost, path, nil, payload)
}

func (s *Server) renderOAuthError(w http.ResponseWriter, status int, detail string) {
	s.renderStatus(w, status, "oauth.html", map[string]any{"Error": detail})
}

func oauthErrorText(body io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(body, 4096))
	var e struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(b, &e) == nil && e.Description != "" {
		return e.Description
	}
	return orDefault(strings.TrimSpace(string(b)), "the relay refused this authorization request")
}
