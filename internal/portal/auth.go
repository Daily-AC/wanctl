package portal

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHub OAuth and SSO-header authentication. The two modes are mutually
// exclusive: when OAuth is enabled, identity headers are never consulted.
const (
	sessionCookieName   = "wanctl_session"
	stateCookieName     = "wanctl_oauth_state"
	sessionTTL          = 14 * 24 * time.Hour
	stateTTL            = 10 * time.Minute
	providerGitHub      = "github"
	providerHeader      = "header"
	pendingInviteBody   = "pending-invite"   // 403 contract with internal/relay
	accountDisabledBody = "account-disabled" // 403 contract with internal/relay
	accountDisabledPage = "This account has been disabled. Contact the operator of this wanctl instance.\n此账号已停用，请联系这台 wanctl 的运营方。"
)

type principal struct {
	Provider string `json:"provider"`
	Subject  string `json:"sub"`
	Login    string `json:"login"`
	Name     string `json:"name"`
	Expires  int64  `json:"exp"`
	Issued   int64  `json:"iat"`
}

func (s *Server) oauthEnabled() bool { return s.ghClientID != "" }

func (s *Server) principalFrom(r *http.Request) *principal {
	if s.oauthEnabled() {
		p, err := s.decodeSession(cookieValue(r, sessionCookieName))
		if err != nil {
			return nil
		}
		return p
	}
	if id := strings.TrimSpace(r.Header.Get(s.userHeader)); id != "" {
		return &principal{Provider: providerHeader, Subject: id, Login: id}
	}
	return nil
}

// --- signed cookies ---

func (s *Server) sign(payload []byte) []byte {
	mac := hmac.New(sha256.New, s.sessionKey)
	mac.Write(payload)
	return mac.Sum(nil)
}

func (s *Server) signToken(payload any, prefix string) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding
	return prefix + b64.EncodeToString(raw) + "." + b64.EncodeToString(s.sign(raw)), nil
}

func (s *Server) verifyToken(value, prefix string, out any) error {
	if prefix != "" {
		var ok bool
		if value, ok = strings.CutPrefix(value, prefix); !ok {
			return errors.New("malformed token")
		}
	}
	payloadPart, sigPart, ok := strings.Cut(value, ".")
	if !ok || strings.Contains(sigPart, ".") {
		return errors.New("malformed token")
	}
	b64 := base64.RawURLEncoding
	raw, err := b64.DecodeString(payloadPart)
	if err != nil {
		return errors.New("malformed token payload")
	}
	sig, err := b64.DecodeString(sigPart)
	if err != nil || !hmac.Equal(sig, s.sign(raw)) {
		return errors.New("token signature mismatch")
	}
	return json.Unmarshal(raw, out)
}

func (s *Server) encodeSession(p *principal) (string, error) {
	if len(s.sessionKey) == 0 {
		return "", errors.New("session secret not configured")
	}
	return s.signToken(p, "v1.")
}

func (s *Server) decodeSession(value string) (*principal, error) {
	if len(s.sessionKey) == 0 || value == "" {
		return nil, errors.New("no session")
	}
	var p principal
	if err := s.verifyToken(value, "v1.", &p); err != nil {
		return nil, err
	}
	if p.Expires <= time.Now().Unix() {
		return nil, errors.New("session expired")
	}
	if p.Provider != providerGitHub || p.Subject == "" || p.Login == "" {
		return nil, errors.New("session claims incomplete")
	}
	return &p, nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: value, Path: "/", MaxAge: maxAge,
		Secure: s.cookieSecure(r), HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) cookieSecure(r *http.Request) bool {
	if s.publicOrigin != "" || r.TLS != nil || r.URL.Scheme == "https" {
		return true
	}
	host := hostOnly(r.Host)
	return host != "localhost" && host != "127.0.0.1" && host != "::1"
}

// --- OAuth handlers ---

type oauthState struct {
	Nonce   string `json:"nonce"`
	Next    string `json:"next"`
	Expires int64  `json:"exp"`
}

// safeNext accepts only a local absolute path without control chars or
// backslashes (prevents open redirects, SEC-C-05).
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		return "/"
	}
	for _, c := range next {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "/"
		}
	}
	return next
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if !s.oauthEnabled() {
		http.NotFound(w, r)
		return
	}
	next := safeNext(r.URL.Query().Get("next"))
	if s.principalFrom(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.render(w, "login.html", map[string]any{
		"MailEnabled": s.mailEnabled(),
		"Host":        s.publicHost(r),
		"Start":       "/auth/github?next=" + url.QueryEscape(next),
	})
}

func (s *Server) handleAuthStart(w http.ResponseWriter, r *http.Request) {
	if !s.oauthEnabled() {
		http.NotFound(w, r)
		return
	}
	nonce := newCSRFToken()
	st := oauthState{Nonce: nonce, Next: safeNext(r.URL.Query().Get("next")), Expires: time.Now().Add(stateTTL).Unix()}
	val, _ := s.signToken(st, "")
	// SameSite=Lax is required so the cookie survives the cross-site redirect from GitHub.
	http.SetCookie(w, &http.Cookie{
		Name: stateCookieName, Value: val, Path: "/", MaxAge: int(stateTTL.Seconds()),
		Secure: s.cookieSecure(r), HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	q := url.Values{
		"client_id":    {s.ghClientID},
		"redirect_uri": {s.requestOrigin(r) + "/auth/callback"},
		"state":        {nonce},
	}
	http.Redirect(w, r, s.ghAuthBase+"/login/oauth/authorize?"+q.Encode(), http.StatusFound)
}

func (s *Server) readStateCookie(r *http.Request) (*oauthState, error) {
	var st oauthState
	if err := s.verifyToken(cookieValue(r, stateCookieName), "", &st); err != nil {
		return nil, err
	}
	if st.Expires <= time.Now().Unix() {
		return nil, errors.New("state expired")
	}
	return &st, nil
}

func (s *Server) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	if !s.oauthEnabled() {
		http.NotFound(w, r)
		return
	}
	st, err := s.readStateCookie(r)
	http.SetCookie(w, &http.Cookie{Name: stateCookieName, Value: "", Path: "/", MaxAge: -1})
	if err != nil {
		http.Error(w, "login state invalid; start again at /auth/login", http.StatusBadRequest)
		return
	}
	if got := r.URL.Query().Get("state"); got == "" || !hmac.Equal([]byte(got), []byte(st.Nonce)) {
		http.Error(w, "login state mismatch; start again at /auth/login", http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "GitHub declined the login: "+r.URL.Query().Get("error"), http.StatusBadRequest)
		return
	}
	gh, err := s.githubUserForCode(r, code)
	if err != nil {
		http.Error(w, "GitHub login failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	now := time.Now()
	p := &principal{
		Provider: providerGitHub, Subject: gh.subject, Login: gh.login, Name: gh.name,
		Issued: now.Unix(), Expires: now.Add(sessionTTL).Unix(),
	}
	sess, err := s.encodeSession(p)
	if err != nil {
		http.Error(w, "session error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.setSessionCookie(w, r, sess, int(sessionTTL.Seconds()))
	switch _, _, status, _ := s.resolveNamespace(p); status {
	case resolvePending:
		http.Redirect(w, r, pendingNext(st.Next), http.StatusSeeOther)
		return
	case resolveNeedsEmail:
		http.Redirect(w, r, emailNext(st.Next), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, st.Next, http.StatusSeeOther)
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	s.setSessionCookie(w, r, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

type githubUser struct {
	subject, login, name string
}

func (s *Server) githubUserForCode(r *http.Request, code string) (*githubUser, error) {
	form := url.Values{
		"client_id":     {s.ghClientID},
		"client_secret": {s.ghClientSecret},
		"code":          {code},
		"redirect_uri":  {s.requestOrigin(r) + "/auth/callback"},
	}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost,
		s.ghAuthBase+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := s.githubHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok); err != nil {
		return nil, fmt.Errorf("token exchange: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, errors.New("token exchange: " + orDefault(tok.Error, "no access token in response"))
	}
	req, _ = http.NewRequestWithContext(r.Context(), http.MethodGet, s.ghAPIBase+"/user", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err = s.githubHTTP().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /user: status %d", resp.StatusCode)
	}
	var u struct {
		ID    json.Number `json:"id"`
		Login string      `json:"login"`
		Name  string      `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&u); err != nil {
		return nil, err
	}
	if u.ID.String() == "" || u.Login == "" {
		return nil, errors.New("GitHub user response missing id/login")
	}
	return &githubUser{subject: u.ID.String(), login: u.Login, name: u.Name}, nil
}

func (s *Server) requestOrigin(r *http.Request) string {
	if s.publicOrigin != "" {
		return s.publicOrigin
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func hostOnly(hostport string) string {
	if i := strings.LastIndex(hostport, ":"); i >= 0 && !strings.HasSuffix(hostport, "]") {
		if !strings.Contains(hostport[i:], "]") {
			hostport = hostport[:i]
		}
	}
	return strings.Trim(hostport, "[]")
}

// --- namespace resolution ---

type resolveStatus int

const (
	resolveOK resolveStatus = iota
	resolveNeedsEmail
	resolvePending
	resolveConflict
	resolveDisabled
	resolveError
)

func (s *Server) resolveNamespace(p *principal) (ns, role string, status resolveStatus, detail string) {
	var body any
	if p.Provider == providerHeader {
		body = map[string]string{"identity": p.Subject}
	} else {
		body = map[string]string{"provider": p.Provider, "subject": p.Subject, "login": p.Login, "name": p.Name}
	}
	resp, err := s.adminReq(http.MethodPost, "/admin/resolve-user", nil, body)
	if err != nil {
		return "", "", resolveError, "relay unreachable: " + err.Error()
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var out struct {
			Namespace, Role string
			EmailConfirmed  bool `json:"email_confirmed"`
		}
		json.NewDecoder(resp.Body).Decode(&out)
		if out.Namespace == "" {
			return "", "", resolveError, "could not resolve namespace"
		}
		if s.emailGate() && !out.EmailConfirmed {
			return out.Namespace, out.Role, resolveNeedsEmail, ""
		}
		return out.Namespace, out.Role, resolveOK, ""
	case http.StatusForbidden:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		switch strings.TrimSpace(string(b)) {
		case pendingInviteBody:
			return "", "", resolvePending, ""
		case accountDisabledBody:
			return "", "", resolveDisabled, accountDisabledBody
		}
		return "", "", resolveError, "relay admin error"
	case http.StatusConflict:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", resolveConflict, orDefault(strings.TrimSpace(string(b)), "identity maps to an existing namespace")
	default:
		return "", "", resolveError, fmt.Sprintf("relay admin error (status %d)", resp.StatusCode)
	}
}

// pageAuth authenticates a browser page load, redirecting to login/email/pending as needed.
func (s *Server) pageAuth(w http.ResponseWriter, r *http.Request, next string) (string, bool) {
	if !s.requireWired(w) {
		return "", false
	}
	p := s.principalFrom(r)
	if p == nil {
		if s.oauthEnabled() {
			http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(safeNext(next)), http.StatusSeeOther)
		} else {
			http.Error(w, "no SSO identity header ("+s.userHeader+"); open /whoami to find the right header", http.StatusUnauthorized)
		}
		return "", false
	}
	ns, _, status, detail := s.resolveNamespace(p)
	switch status {
	case resolveOK:
		return ns, true
	case resolveNeedsEmail:
		http.Redirect(w, r, emailNext(next), http.StatusSeeOther)
	case resolvePending:
		http.Redirect(w, r, pendingNext(next), http.StatusSeeOther)
	case resolveConflict:
		http.Error(w, detail, http.StatusConflict)
	case resolveDisabled:
		http.Error(w, accountDisabledPage, http.StatusForbidden)
	default:
		http.Error(w, detail, http.StatusBadGateway)
	}
	return "", false
}

// --- pending / invite page ---

func pendingNext(next string) string {
	next = safeNext(next)
	if next == "/" {
		return "/pending"
	}
	return "/pending?next=" + url.QueryEscape(next)
}

func (s *Server) handlePending(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if !s.oauthEnabled() {
		http.NotFound(w, r)
		return
	}
	p := s.principalFrom(r)
	if p == nil {
		http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(pendingNext(next)), http.StatusSeeOther)
		return
	}
	switch _, _, status, _ := s.resolveNamespace(p); status {
	case resolveOK, resolveNeedsEmail:
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	case resolveDisabled:
		http.Error(w, accountDisabledPage, http.StatusForbidden)
		return
	}
	if s.atDoor(p) {
		http.Redirect(w, r, emailNext(pendingNext(next)), http.StatusSeeOther)
		return
	}
	state, retryDays, notify := "none", 0, ""
	if status, err := s.accessStatusFor(p); err == nil {
		if s.mailEnabled() && status.Status == "pending" {
			notify = status.EmailHint
		}
		if !status.CanApply {
			state = status.Status
		}
		if status.RetryAt != nil {
			if d := time.Until(*status.RetryAt); d > 0 {
				retryDays = int((d + 24*time.Hour - time.Second) / (24 * time.Hour))
			}
		}
	}
	s.render(w, "pending.html", map[string]any{
		"NotifyEmail": notify,
		"Avatar":      githubAvatarURL(p), "Initial": loginInitial(p.Login),
		"Next": next, "Login": p.Login, "Req": state, "RetryDays": retryDays, "NoteMax": accessNoteMax,
	})
}

func loginInitial(login string) string {
	for _, r := range login {
		return string(r)
	}
	return "?"
}
