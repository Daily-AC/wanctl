// Package portal is the web app humans use. It authenticates users via GitHub
// OAuth (self-hosted) or an SSO-injected header (behind a trusted proxy),
// resolves a namespace, and proxies operations to the relay's admin API.
package portal

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/console"
	"wanctl/internal/serverlog"
	"wanctl/internal/transport"
)

//go:embed web
var assets embed.FS

//go:embed changelog/*.md
var changelogFS embed.FS

const (
	csrfCookieName     = "wanctl_csrf"
	csrfHeaderName     = "X-CSRF-Token"
	maxPortalBodyBytes = 1 << 20
)

// Config holds all parameters for New.
type Config struct {
	RelayAdminURL string // https://relay (admin /admin/* proxy target)
	AdminSecret   string
	UserHeader    string
	RelayDialURL  string // ws(s)://relay (controller dial target for console sessions)
	PortalToken   string // privileged token whose namespace == relay portalNS
	Transport     string // "ws" or "http"
	Identity      *transport.Identity
	Known         *transport.Store
	PublicOrigin  string // optional canonical origin when TLS terminates upstream
	SMTPAddr      string
	SMTPUser      string
	SMTPPassword  string
	MailFrom      string
	DebugWhoami   bool // diagnostic endpoint; never enable routinely

	// GitHub OAuth login: setting GitHubClientID switches to OAuth mode
	// (identity comes only from the signed session cookie; headers are ignored).
	GitHubTransport    http.RoundTripper
	GitHubClientID     string
	GitHubClientSecret string
	SessionSecret      string // HMAC key for session/state cookies; >=32 bytes
	GitHubAuthBase     string // default https://github.com
	GitHubAPIBase      string // default https://api.github.com
}

// Server is the portal web app.
type Server struct {
	installs  installStore
	waitMu    sync.Mutex
	waitCalls map[string]*waitingCall

	relayURL     string
	relayPublic  string // user-reachable relay origin for download links
	downloads    downloadsCache
	adminSecret  string
	userHeader   string
	hc           *http.Client
	ghc          *http.Client
	publicOrigin string
	debugWhoami  bool
	mail         mailSender
	skillURL     string
	transport    string
	logs         *serverlog.Buffer

	dialer *client.Client
	known  *transport.Store
	fp     string

	ghClientID     string
	ghClientSecret string
	sessionKey     []byte
	ghAuthBase     string
	ghAPIBase      string

	mu    sync.Mutex
	conns map[string]*deviceConn // key "ns/device"

	larkMu      sync.Mutex
	larkStarted bool
	larkRuntime *larkRuntime
	phone       *phoneSupervisor // approval phone workflow (ADR 0015)
}

// New configures the portal. With an empty relayURL/secret the server still
// starts so the UI works; data endpoints return 503 until configured.
func New(cfg Config) *Server {
	s := &Server{
		relayURL:       strings.TrimRight(cfg.RelayAdminURL, "/"),
		relayPublic:    relayPublicOrigin(cfg.RelayDialURL),
		adminSecret:    cfg.AdminSecret,
		userHeader:     orDefault(cfg.UserHeader, "X-Auth-Request-Email"),
		hc:             &http.Client{Timeout: 15 * time.Second},
		publicOrigin:   strings.TrimRight(cfg.PublicOrigin, "/"),
		debugWhoami:    cfg.DebugWhoami,
		skillURL:       relaySkillsURL(cfg.RelayDialURL),
		transport:      cfg.Transport,
		conns:          map[string]*deviceConn{},
		known:          cfg.Known,
		ghClientID:     cfg.GitHubClientID,
		ghClientSecret: cfg.GitHubClientSecret,
		sessionKey:     []byte(cfg.SessionSecret),
		ghAuthBase:     strings.TrimRight(orDefault(cfg.GitHubAuthBase, "https://github.com"), "/"),
		ghAPIBase:      strings.TrimRight(orDefault(cfg.GitHubAPIBase, "https://api.github.com"), "/"),
	}
	if cfg.SMTPAddr != "" && cfg.SMTPUser != "" && cfg.SMTPPassword != "" && cfg.MailFrom != "" {
		s.mail = &smtpSender{addr: cfg.SMTPAddr, user: cfg.SMTPUser, password: cfg.SMTPPassword, from: cfg.MailFrom}
	}
	if cfg.GitHubTransport != nil {
		s.ghc = &http.Client{Transport: cfg.GitHubTransport, Timeout: 15 * time.Second}
	}
	if cfg.Identity != nil {
		s.fp = cfg.Identity.Fingerprint
	}
	if cfg.Identity != nil && cfg.RelayDialURL != "" && cfg.PortalToken != "" {
		s.dialer = client.NewWith(cfg.Identity, cfg.Known, cfg.RelayDialURL, cfg.PortalToken, cfg.Transport)
		s.dialer.SetName("wanctl 门户")
	}
	return s
}

// SetLogBuffer installs the process-local service log buffer.
func (s *Server) SetLogBuffer(logs *serverlog.Buffer) { s.logs = logs }

// Handler returns the portal mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Unauthenticated liveness for container healthchecks and uptime probes.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/assets/", s.handleAsset)
	mux.HandleFunc("/manifest.webmanifest", s.handleManifest)
	mux.HandleFunc("/whoami", s.handleWhoami)
	mux.HandleFunc("/enroll", s.handleEnroll)
	mux.HandleFunc("/webfetch/approve", s.handleDelegationPage)
	mux.HandleFunc("/webfetch/connect", s.handleWebFetchConnect)
	mux.HandleFunc("/webfetch/help", s.handleWebFetchHelp)
	mux.HandleFunc("/webfetch/skill", s.handleWebFetchSkill)
	mux.HandleFunc("/api/delegations/request", s.handleDelegationRequest)
	mux.HandleFunc("/api/delegations/approve", s.handleDelegationApprove)
	mux.HandleFunc("/api/delegations/reject", s.handleDelegationReject)
	mux.HandleFunc("/oauth/authorize", s.handleOAuthAuthorize)
	mux.HandleFunc("/api/oauth/decide", s.handleOAuthDecide)
	mux.HandleFunc("/auth/login", s.handleAuthLogin)
	mux.HandleFunc("/auth/github", s.handleAuthStart)
	mux.HandleFunc("/auth/callback", s.handleAuthCallback)
	mux.HandleFunc("/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("/auth/request-access", s.handleAccessRequest)
	mux.HandleFunc("/auth/email", s.handleEmailPage)
	mux.HandleFunc("/auth/email/status", s.handleEmailStatus)
	mux.HandleFunc("/auth/email/send", s.handleEmailSend)
	mux.HandleFunc("/auth/email/cancel", s.handleEmailCancel)
	mux.HandleFunc("/auth/email/confirm", s.handleEmailConfirm)
	mux.HandleFunc("/pending", s.handlePending)
	mux.HandleFunc("/api/access-requests", s.handleAccessRequests)
	mux.HandleFunc("/api/access-requests/decide", s.handleAccessDecide)
	mux.HandleFunc("/skills", s.handleSkills)
	mux.HandleFunc("/api/instance", s.handleInstance)
	mux.HandleFunc("/api/me", s.handleMe)
	mux.HandleFunc("/api/tokens", s.nsReadWriteHandler("/admin/tokens", "/admin/tokens/issue", "label", "days"))
	mux.HandleFunc("/api/tokens/revoke", s.nsPostHandler("/admin/tokens/revoke", "id"))
	mux.HandleFunc("/api/devices", s.handleDevices)
	mux.HandleFunc("/api/devices/install", s.handleDeviceInstall)
	mux.HandleFunc("/api/pending", s.handleWaiting)
	mux.HandleFunc("/api/devices/alias", s.handleDeviceAlias)
	mux.HandleFunc("/api/devices/lark", s.handleDeviceLark)
	mux.HandleFunc("/api/approval-phone", s.handleApprovalPhone)
	mux.HandleFunc("/api/devices/notify", s.handleDeviceNotify)
	mux.HandleFunc("/api/notify", s.handleNotify)
	mux.HandleFunc("/api/notify/test", s.nsPostHandler("/admin/notify/test"))
	mux.HandleFunc("/api/namespaces", s.handleNamespaces)
	mux.HandleFunc("/api/friends", s.nsGetHandler("/admin/friends"))
	mux.HandleFunc("/api/friends/request", s.friendAction("request"))
	mux.HandleFunc("/api/friends/accept", s.friendAction("accept"))
	mux.HandleFunc("/api/friends/decline", s.friendAction("decline"))
	mux.HandleFunc("/api/friends/remove", s.friendAction("remove"))
	mux.HandleFunc("/api/invites", s.handleInvites)
	mux.HandleFunc("/api/invites/revoke", s.handleInviteRevoke)
	mux.HandleFunc("/api/users/lookup", s.handleUserLookup)
	mux.HandleFunc("/api/releases", s.handleReleases)
	mux.HandleFunc("/api/downloads", s.handleDownloads)
	mux.HandleFunc("/api/acl", s.nsReadWriteHandler("/admin/acl", "/admin/acl", "device", "grantee", "manage"))
	mux.HandleFunc("/api/acl/manage", s.nsPostHandler("/admin/acl/manage", "device", "grantee", "manage"))
	mux.HandleFunc("/api/acl/revoke", s.nsPostHandler("/admin/acl/revoke", "id"))
	mux.HandleFunc("/api/audit", s.nsGetHandler("/admin/audit"))
	mux.HandleFunc("/api/devices/console", s.handleDeviceConsole)
	mux.HandleFunc("/api/devices/decide", s.handleDeviceDecide)
	mux.HandleFunc("/api/devices/pair", s.handleDevicePair)
	mux.HandleFunc("/api/devices/adb-pair", s.handleDeviceADBPair)
	mux.HandleFunc("/api/devices/untrust", s.handleDeviceUntrust)
	mux.HandleFunc("/api/devices/remove", s.handleDeviceRemove)
	mux.HandleFunc("/api/devices/identity/accept", s.handleDeviceIdentityAccept)
	mux.HandleFunc("/api/devices/rules", s.handleDeviceRules)
	mux.HandleFunc("/api/devices/mode", s.handleDeviceMode)
	mux.HandleFunc("/api/devices/logs", s.handleDeviceLogs)
	mux.HandleFunc("/admin/logs", s.handleAdminLogs)
	mux.HandleFunc("/api/docs/tree", s.handleDocsTree)
	mux.HandleFunc("/api/docs/article/", s.handleDocsArticleGet)
	mux.HandleFunc("/api/docs/articles", s.docsAdminHandler("/admin/docs/articles", true))
	mux.HandleFunc("/api/docs/articles/delete", s.docsAdminHandler("/admin/docs/articles/delete", false))
	mux.HandleFunc("/api/docs/groups", s.docsAdminHandler("/admin/docs/groups", true))
	mux.HandleFunc("/api/docs/groups/delete", s.docsAdminHandler("/admin/docs/groups/delete", false))
	return s.securityMiddleware(mux)
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if s.adminSecret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Admin-Secret")), []byte(s.adminSecret)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q, err := serverlog.ParseQuery(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch q.Service {
	case "portal":
		if s.logs == nil {
			http.Error(w, "portal log buffer is not configured", http.StatusServiceUnavailable)
			return
		}
		serverlog.WriteJSON(w, s.logs.Read(q))
	case "relay":
		resp, err := s.adminReq(http.MethodGet, "/admin/logs", r.URL.Query(), nil)
		if err != nil {
			http.Error(w, "relay unreachable: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, serverlog.MaxResponseBytes))
	default:
		http.Error(w, "service must be portal or relay", http.StatusBadRequest)
	}
}

var mutationPaths = map[string]bool{
	"/api/devices/install":         true,
	"/api/delegations/approve":     true,
	"/api/delegations/reject":      true,
	"/api/oauth/decide":            true,
	"/api/tokens":                  true,
	"/api/tokens/revoke":           true,
	"/api/acl":                     true,
	"/api/acl/manage":              true,
	"/api/acl/revoke":              true,
	"/api/devices/decide":          true,
	"/api/devices/pair":            true,
	"/api/devices/adb-pair":        true,
	"/api/devices/untrust":         true,
	"/api/devices/remove":          true,
	"/api/devices/alias":           true,
	"/api/devices/identity/accept": true,
	"/api/devices/rules":           true,
	"/api/devices/mode":            true,
	"/api/devices/lark":            true,
	"/api/devices/notify":          true,
	"/api/approval-phone":          true,
	"/api/notify":                  true,
	"/api/notify/test":             true,
	"/api/docs/articles":           true,
	"/api/docs/articles/delete":    true,
	"/api/docs/groups":             true,
	"/api/docs/groups/delete":      true,
	"/auth/logout":                 true,
	"/auth/request-access":         true,
	"/auth/email/send":             true,
	"/auth/email/cancel":           true,
	"/auth/email/confirm":          true,
	"/api/access-requests/decide":  true,
	"/api/friends/request":         true,
	"/api/friends/accept":          true,
	"/api/friends/decline":         true,
	"/api/friends/remove":          true,
	"/api/invites":                 true,
	"/api/invites/revoke":          true,
}

var readWritePaths = map[string]bool{
	"/api/devices/install": true,
	"/api/tokens":          true,
	"/api/acl":             true,
	"/api/devices/lark":    true,
	"/api/devices/notify":  true,
	"/api/approval-phone":  true,
	"/api/notify":          true,
	"/api/invites":         true,
	"/auth/email/confirm":  true, // GET renders confirmation page; only POST confirms
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header())

		mutation := mutationPaths[r.URL.Path]
		if !methodAllowed(r.Method, mutation, readWritePaths[r.URL.Path]) {
			w.Header().Set("Allow", allowedMethods(mutation, readWritePaths[r.URL.Path]))
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if r.Method == http.MethodGet && !validCSRFToken(cookieValue(r, csrfCookieName)) {
			s.setCSRFCookie(w, r, newCSRFToken())
		}
		if mutation && r.Method == http.MethodPost {
			if !s.sameOrigin(r) || !validDoubleSubmit(r) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			body := http.MaxBytesReader(w, r.Body, maxPortalBodyBytes)
			b, err := io.ReadAll(body)
			body.Close()
			if err != nil {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		next.ServeHTTP(w, r)
	})
}

func setSecurityHeaders(h http.Header) {
	// img-src allows avatars.githubusercontent.com for GitHub badges (with
	// referrerpolicy="no-referrer"); github.com stays excluded on purpose.
	h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'none'; form-action 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' data: https://avatars.githubusercontent.com; connect-src 'self'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
}

func methodAllowed(method string, mutation, readWrite bool) bool {
	if mutation {
		return method == http.MethodPost || (readWrite && method == http.MethodGet)
	}
	return method == http.MethodGet
}

func allowedMethods(mutation, readWrite bool) string {
	if mutation && readWrite {
		return "GET, POST"
	}
	if mutation {
		return "POST"
	}
	return "GET"
}

func newCSRFToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("portal: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func validCSRFToken(token string) bool {
	b, err := base64.RawURLEncoding.DecodeString(token)
	return err == nil && len(b) == 32
}

func cookieValue(r *http.Request, name string) string {
	if cookie, err := r.Cookie(name); err == nil {
		return cookie.Value
	}
	return ""
}

func validDoubleSubmit(r *http.Request) bool {
	cookie := cookieValue(r, csrfCookieName)
	header := r.Header.Get(csrfHeaderName)
	return validCSRFToken(cookie) && len(cookie) == len(header) && subtle.ConstantTimeCompare([]byte(cookie), []byte(header)) == 1
}

func (s *Server) setCSRFCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookieName, Value: token, Path: "/", Secure: s.cookieSecure(r),
		HttpOnly: false, SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) sameOrigin(r *http.Request) bool {
	source := r.Header.Get("Origin")
	if source == "" {
		source = r.Header.Get("Referer")
	}
	sourceURL, err := url.Parse(source)
	if err != nil || (sourceURL.Scheme != "http" && sourceURL.Scheme != "https") {
		return false
	}
	if s.publicOrigin != "" {
		expectedURL, err := url.Parse(s.publicOrigin)
		return err == nil && expectedURL.Scheme != "" && expectedURL.Host != "" &&
			strings.EqualFold(sourceURL.Scheme, expectedURL.Scheme) && strings.EqualFold(sourceURL.Host, expectedURL.Host)
	}
	if !strings.EqualFold(sourceURL.Host, r.Host) {
		return false
	}
	return r.TLS == nil || sourceURL.Scheme == "https"
}

// --- shared HTTP / proxy helpers ---

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func copyResp(w http.ResponseWriter, resp *http.Response) {
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func urlHost(raw, fallback string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return fallback
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// adminReq calls the relay admin API with the shared secret.
func (s *Server) adminReq(method, path string, query url.Values, body any) (*http.Response, error) {
	u := s.relayURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Admin-Secret", s.adminSecret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return s.hc.Do(req)
}

// proxyAdmin forwards a request to the relay admin API and copies its response.
// Returns the upstream status code, or 0 if the relay could not be reached.
func (s *Server) proxyAdmin(w http.ResponseWriter, method, path string, query url.Values, body any) int {
	resp, err := s.adminReq(method, path, query, body)
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return 0
	}
	defer resp.Body.Close()
	copyResp(w, resp)
	return resp.StatusCode
}

func (s *Server) proxyGet(w http.ResponseWriter, ns, path string) {
	s.proxyAdmin(w, http.MethodGet, path, url.Values{"namespace": {ns}}, nil)
}

func (s *Server) adminGetJSON(w http.ResponseWriter, path string, query url.Values, out any) bool {
	resp, err := s.adminReq(http.MethodGet, path, query, nil)
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		copyResp(w, resp)
		return false
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		http.Error(w, "invalid relay response", http.StatusBadGateway)
		return false
	}
	return true
}

func writeOKOrBadGateway(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// proxyPost forwards a POST to the relay admin API with the portal-resolved
// namespace. Only exact-matched listed fields are accepted so Unicode-folded
// keys (e.g. "nameſpace") cannot shadow "namespace" during JSON decode.
func (s *Server) proxyPost(w http.ResponseWriter, r *http.Request, ns, path string, fields ...string) {
	body := map[string]json.RawMessage{}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
	}
	for k := range body {
		if !slices.Contains(fields, k) {
			http.Error(w, fmt.Sprintf("unknown field %q", k), http.StatusBadRequest)
			return
		}
	}
	nsJSON, _ := json.Marshal(ns)
	body["namespace"] = nsJSON
	s.proxyAdmin(w, http.MethodPost, path, nil, body)
}

func (s *Server) nsGetHandler(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ns, ok := s.requireNS(w, r); ok {
			s.proxyGet(w, ns, path)
		}
	}
}

func (s *Server) nsPostHandler(path string, fields ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ns, ok := s.requireNS(w, r); ok {
			s.proxyPost(w, r, ns, path, fields...)
		}
	}
}

func (s *Server) nsReadWriteHandler(getPath, postPath string, fields ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ns, ok := s.requireNS(w, r)
		if !ok {
			return
		}
		if r.Method == http.MethodPost {
			s.proxyPost(w, r, ns, postPath, fields...)
			return
		}
		s.proxyGet(w, ns, getPath)
	}
}

// --- docs ---

func (s *Server) handleDocsTree(w http.ResponseWriter, r *http.Request) {
	s.proxyRelayPublic(w, "/docs/tree.json")
}

func (s *Server) handleDocsArticleGet(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimPrefix(r.URL.Path, "/api/docs/article/")
	// Strict slug validation prevents path traversal out of /docs/ (SEC-C-03).
	if slug == "" || !validDocSlug(slug) {
		http.NotFound(w, r)
		return
	}
	s.proxyRelayPublic(w, "/docs/"+slug+".json")
}

func (s *Server) docsAdminHandler(path string, stampAuthor bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		ns, ok := s.requireAdmin(w, r)
		if !ok {
			return
		}
		if !stampAuthor {
			ns = ""
		}
		s.docsForwardAdmin(w, r, path, ns)
	}
}

// docsForwardAdmin merges the resolved admin namespace as "author" and forwards to the relay.
func (s *Server) docsForwardAdmin(w http.ResponseWriter, r *http.Request, path, author string) {
	body := map[string]any{}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	if author != "" {
		body["author"] = author
	}
	s.proxyAdmin(w, http.MethodPost, path, nil, body)
}

func validDocSlug(slug string) bool {
	for _, c := range slug {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

func (s *Server) proxyRelayPublic(w http.ResponseWriter, path string) {
	if s.relayURL == "" {
		http.Error(w, "portal not wired", http.StatusServiceUnavailable)
		return
	}
	req, _ := http.NewRequest(http.MethodGet, s.relayURL+path, nil)
	resp, err := s.hc.Do(req)
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyResp(w, resp)
}

// --- core pages & identity ---

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if s.oauthEnabled() {
		if _, ok := s.pageAuth(w, r, "/"); !ok {
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(indexPage)
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	if s.skillURL == "" {
		http.Error(w, "relay is not configured; set WANCTL_RELAY so /skills can redirect to the public relay", http.StatusServiceUnavailable)
		return
	}
	http.Redirect(w, r, s.skillURL, http.StatusFound)
}

func relaySkillsURL(raw string) string {
	if origin := relayPublicOrigin(raw); origin != "" {
		return origin + "/skills"
	}
	return ""
}

func relayPublicOrigin(raw string) string {
	origin, _ := config.RelayHTTPOrigin(raw)
	return origin
}

func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	if !s.debugWhoami {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	identity := r.Header.Get(s.userHeader)
	if sensitiveHeader(s.userHeader) {
		identity = "[REDACTED]"
	}
	fmt.Fprintf(w, "configured identity header: %q\nresolved identity: %q\n\nall request headers:\n", s.userHeader, identity)
	for _, k := range slices.Sorted(maps.Keys(r.Header)) {
		value := strings.Join(r.Header.Values(k), ", ")
		if sensitiveHeader(k) {
			value = "[REDACTED]"
		}
		fmt.Fprintf(w, "  %s: %s\n", k, value)
	}
}

func sensitiveHeader(name string) bool {
	name = strings.ToLower(name)
	return strings.Contains(name, "authorization") || strings.Contains(name, "cookie") ||
		strings.Contains(name, "token") || strings.Contains(name, "secret") ||
		strings.Contains(name, "api-key") || strings.Contains(name, "apikey")
}

func (s *Server) identity(r *http.Request) string {
	if p := s.principalFrom(r); p != nil {
		return p.Login
	}
	return ""
}

// handleEnroll renders the device-enrollment page with a freshly minted one-time
// code bound to this portal's controller fingerprint.
func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("mobile_state")
	if state != "" && !validMobileState(state) {
		http.Error(w, "invalid mobile state", http.StatusBadRequest)
		return
	}
	next := "/enroll"
	if state != "" {
		next += "?mobile_state=" + url.QueryEscape(state)
	}
	ns, ok := s.pageAuth(w, r, next)
	if !ok {
		return
	}
	resp, err := s.adminReq(http.MethodPost, "/admin/enroll/mint", nil,
		map[string]string{"namespace": ns, "portal_fp": s.fp})
	if err != nil {
		http.Error(w, "relay unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		http.Error(w, "mint failed: "+string(b), http.StatusBadGateway)
		return
	}
	var out struct {
		Code      string `json:"code"`
		ExpiresIn int    `json:"expires_in"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	mins := max(out.ExpiresIn/60, 1)
	s.render(w, "enroll.html", map[string]any{
		"NS": ns, "Code": out.Code, "Mins": mins, "FP": s.fp, "MobileReturn": mobileReturnURL(state, out.Code),
	})
}

func (s *Server) requireWired(w http.ResponseWriter) bool {
	if s.relayURL == "" || s.adminSecret == "" {
		http.Error(w, "portal not wired yet (set RELAY_ADMIN_URL and WANCTL_ADMIN_SECRET)", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func (s *Server) resolveAPI(w http.ResponseWriter, r *http.Request, unauthMsg string) (*principal, string, string, bool) {
	if !s.requireWired(w) {
		return nil, "", "", false
	}
	p := s.principalFrom(r)
	if p == nil {
		http.Error(w, unauthMsg, http.StatusUnauthorized)
		return nil, "", "", false
	}
	ns, role, status, detail := s.resolveNamespace(p)
	switch status {
	case resolveOK:
		return p, ns, role, true
	case resolveNeedsEmail:
		http.Error(w, emailRequiredBody, http.StatusForbidden)
	case resolvePending:
		http.Error(w, pendingInviteBody, http.StatusForbidden)
	case resolveConflict:
		http.Error(w, detail, http.StatusConflict)
	case resolveDisabled:
		http.Error(w, accountDisabledBody, http.StatusForbidden)
	default:
		http.Error(w, detail, http.StatusBadGateway)
	}
	return nil, "", "", false
}

// requireNS authenticates an API request and resolves its namespace.
func (s *Server) requireNS(w http.ResponseWriter, r *http.Request) (string, bool) {
	msg := "no SSO identity header (" + s.userHeader + "); open /whoami to find the right header"
	if s.oauthEnabled() {
		msg = "not signed in; open /auth/login"
	}
	_, ns, _, ok := s.resolveAPI(w, r, msg)
	return ns, ok
}

// requireAdmin admits only a signed-in user whose resolved role is "admin".
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (string, bool) {
	_, ns, role, ok := s.resolveAPI(w, r, "not signed in")
	if !ok {
		return "", false
	}
	if role != "admin" {
		http.Error(w, "admin only", http.StatusForbidden)
		return "", false
	}
	return ns, true
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, ns, role, ok := s.resolveAPI(w, r, "not signed in")
	if !ok {
		return
	}
	body := map[string]any{
		"identity": p.Login, "login": p.Login, "name": p.Name,
		"namespace": ns, "provider": p.Provider, "role": role,
		"lark": s.larkEnabled(), "mail": s.emailGate(), "relay_origin": s.relayPublic,
	}
	if u := githubAvatarURL(p); u != "" {
		body["avatar_url"] = u
	}
	writeJSON(w, body)
}

func githubAvatarURL(p *principal) string {
	if p == nil || p.Provider != providerGitHub || p.Subject == "" {
		return ""
	}
	for _, c := range p.Subject {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return "https://avatars.githubusercontent.com/u/" + p.Subject + "?s=96"
}

// handleInstance publishes this instance's relay origin and transport without
// auth so mobile/external clients with only the portal URL can bootstrap.
func (s *Server) handleInstance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.relayPublic == "" {
		http.Error(w, "relay is not configured; set WANCTL_RELAY on the portal", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"relay": s.relayPublic, "transport": s.transport})
}

func (s *Server) larkEnabled() bool {
	s.larkMu.Lock()
	defer s.larkMu.Unlock()
	return s.larkRuntime != nil
}

// --- admin / account API handlers ---

func (s *Server) handleInvites(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			GitHubLogin string `json:"github_login"`
		}
		if r.Body != nil {
			json.NewDecoder(r.Body).Decode(&body)
		}
		s.proxyAdmin(w, http.MethodPost, "/admin/invites", nil, body)
		return
	}
	s.proxyAdmin(w, http.MethodGet, "/admin/invites", nil, nil)
}

func (s *Server) handleInviteRevoke(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var body struct {
		ID int `json:"id"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	s.proxyAdmin(w, http.MethodPost, "/admin/invites/revoke", nil, body)
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	if ns, ok := s.requireNS(w, r); ok {
		s.proxyGet(w, ns, "/admin/devices")
	}
}

func (s *Server) handleNotify(w http.ResponseWriter, r *http.Request) {
	s.nsReadWriteHandler("/admin/notify", "/admin/notify", notifyUpdateFields...)(w, r)
}

// notifyUpdateFields mirrors relay.notifyWebhookUpdate.
var notifyUpdateFields = []string{
	"url", "format", "keyword", "secret", "on_approval", "on_exec", "on_lifecycle",
	"on_security", "exec_failures_only", "include_detail", "delete",
}

func (s *Server) handleDeviceNotify(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var body struct {
			Device  string `json:"device"`
			Enabled bool   `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		ns, ok := s.requireDeviceOwner(w, r, body.Device)
		if !ok {
			return
		}
		s.proxyAdmin(w, http.MethodPost, "/admin/devices/notify", nil, map[string]any{
			"namespace": ns, "device": body.Device, "enabled": body.Enabled,
		})
		return
	}
	device := r.URL.Query().Get("device")
	ns, ok := s.requireDeviceOwner(w, r, device)
	if !ok {
		return
	}
	s.proxyAdmin(w, http.MethodGet, "/admin/devices/notify", url.Values{"namespace": {ns}, "device": {device}}, nil)
}

type deviceLarkApproval struct {
	Namespace             string              `json:"-"`
	Device                string              `json:"device"`
	ApprovalEnabled       bool                `json:"approval_enabled"`
	PairingFromCard       bool                `json:"pairing_from_card"`
	NotifyEmail           string              `json:"notify_email"`
	UpdatedAt             string              `json:"updated_at,omitempty"`
	RegisteredFingerprint string              `json:"-"`
	DeliveryHealth        *larkDeliveryHealth `json:"delivery_health,omitempty"`
}

func (s *Server) larkDeliveryHealth(ns, device string) *larkDeliveryHealth {
	s.larkMu.Lock()
	runtime := s.larkRuntime
	s.larkMu.Unlock()
	if runtime == nil || runtime.supervisor == nil {
		return nil
	}
	return runtime.supervisor.deliveryHealth(ns, device)
}

func (s *Server) handleDeviceLark(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.handleDeviceLarkWrite(w, r)
		return
	}
	device := r.URL.Query().Get("device")
	ns, ok := s.requireDeviceOwner(w, r, device)
	if !ok {
		return
	}
	var out struct {
		Devices []deviceLarkApproval `json:"devices"`
	}
	if !s.adminGetJSON(w, "/admin/devices/lark", url.Values{"namespace": {ns}}, &out) {
		return
	}
	for _, cfg := range out.Devices {
		if cfg.Device == device {
			cfg.DeliveryHealth = s.larkDeliveryHealth(ns, device)
			writeJSON(w, cfg)
			return
		}
	}
	writeJSON(w, deviceLarkApproval{Device: device, DeliveryHealth: s.larkDeliveryHealth(ns, device)})
}

func (s *Server) handleDeviceLarkWrite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Device          string `json:"device"`
		ApprovalEnabled bool   `json:"approval_enabled"`
		PairingFromCard bool   `json:"pairing_from_card"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	ns, ok := s.requireDeviceOwner(w, r, body.Device)
	if !ok {
		return
	}
	if status := s.proxyAdmin(w, http.MethodPost, "/admin/devices/lark", nil, map[string]any{
		"namespace":         ns,
		"device":            body.Device,
		"approval_enabled":  body.ApprovalEnabled,
		"pairing_from_card": body.PairingFromCard,
		"notify_email":      s.identity(r),
	}); status >= 200 && status < 300 {
		s.triggerLarkReconcile()
	}
}

// handleNamespaces returns accepted friends for the sharing form's grantee list.
func (s *Server) handleNamespaces(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}
	var out struct {
		Friends []struct {
			Namespace string `json:"namespace"`
			Status    string `json:"status"`
		} `json:"friends"`
	}
	if !s.adminGetJSON(w, "/admin/friends", url.Values{"namespace": {ns}}, &out) {
		return
	}
	namespaces := []string{}
	for _, f := range out.Friends {
		if f.Status == "accepted" {
			namespaces = append(namespaces, f.Namespace)
		}
	}
	writeJSON(w, map[string]any{"namespaces": namespaces})
}

// --- device access & console pool ---

type deviceAccess struct {
	Online        bool
	WanctlVersion string
	Owner         string
	Shared        bool
	Manage        bool
}

// requireDevice authenticates the user and verifies device visibility.
func (s *Server) requireDevice(w http.ResponseWriter, r *http.Request, device string) (deviceAccess, bool) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return deviceAccess{}, false
	}
	if device == "" {
		http.Error(w, "missing device", http.StatusBadRequest)
		return deviceAccess{}, false
	}
	resp, err := s.adminReq(http.MethodGet, "/admin/devices", url.Values{"namespace": {ns}}, nil)
	if err != nil {
		http.Error(w, "relay unreachable", http.StatusBadGateway)
		return deviceAccess{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "relay admin error", resp.StatusCode)
		return deviceAccess{}, false
	}
	var out struct {
		Devices []relayDevice `json:"devices"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	var matches []deviceAccess
	for _, d := range out.Devices {
		if d.Name != device {
			continue
		}
		owner := orDefault(d.Owner, ns)
		matches = append(matches, deviceAccess{Owner: owner, Shared: d.Shared || owner != ns, Manage: d.Manage, Online: d.Online, WanctlVersion: d.WanctlVersion})
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	for _, d := range matches {
		if !d.Shared {
			return d, true
		}
	}
	if len(matches) > 1 {
		http.Error(w, "设备名有歧义，请用 CLI 指定 owner/device", http.StatusConflict)
		return deviceAccess{}, false
	}
	http.Error(w, "device not in your namespace", http.StatusForbidden)
	return deviceAccess{}, false
}

// requireDeviceConsole admits the owner or a share with management enabled (ADR 0007 / SEC-B-01).
func (s *Server) requireDeviceConsole(w http.ResponseWriter, r *http.Request, device string) (string, bool) {
	access, ok := s.requireDevice(w, r, device)
	if !ok {
		return "", false
	}
	if access.Shared && !access.Manage {
		http.Error(w, "这台共享设备没有开管理权限：审批、规则、模式要设备主人打开「管理」后才能操作", http.StatusForbidden)
		return "", false
	}
	return access.Owner, true
}

// requireDeviceUse admits the owner or any live share (ADR 0007).
func (s *Server) requireDeviceUse(w http.ResponseWriter, r *http.Request, device string) (string, bool) {
	access, ok := s.requireDevice(w, r, device)
	return access.Owner, ok
}

// requireDeviceOwner admits only the device owner (never a share).
func (s *Server) requireDeviceOwner(w http.ResponseWriter, r *http.Request, device string) (string, bool) {
	return s.requireOwnedDevice(w, r, device, "共享设备的通知设置只能由设备主人操作")
}

func (s *Server) requireOwnedDevice(w http.ResponseWriter, r *http.Request, device, sharedMsg string) (string, bool) {
	access, ok := s.requireDevice(w, r, device)
	if !ok {
		return "", false
	}
	if access.Shared {
		http.Error(w, sharedMsg, http.StatusForbidden)
		return "", false
	}
	return access.Owner, true
}

func (s *Server) consoleConn(w http.ResponseWriter, r *http.Request, device string) (*deviceConn, string, bool) {
	ns, ok := s.requireDeviceConsole(w, r, device)
	if !ok {
		return nil, "", false
	}
	d, err := s.deviceConnFor(r.Context(), ns, device)
	if err != nil {
		s.connError(w, device, err)
		return nil, "", false
	}
	return d, ns, true
}

// deviceConnFor returns a pooled console session to ns/device, dialing with
// double-checked locking so concurrent callers do not leak connections.
func (s *Server) deviceConnFor(ctx context.Context, ns, device string) (*deviceConn, error) {
	if s.dialer == nil {
		return nil, fmt.Errorf("portal console not wired (set WANCTL_RELAY, WANCTL_PORTAL_TOKEN)")
	}
	key := larkDeviceKey(ns, device)
	s.mu.Lock()
	if d := s.conns[key]; d != nil {
		if d.alive() {
			s.mu.Unlock()
			return d, nil
		}
		d.close()
		delete(s.conns, key)
	}
	s.mu.Unlock()
	d, err := s.dialDeviceConn(ctx, ns, device)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if existing := s.conns[key]; existing != nil && existing.alive() {
		s.mu.Unlock()
		d.close()
		return existing, nil
	}
	s.conns[key] = d
	s.mu.Unlock()
	return d, nil
}

// dialDeviceConn opens a fresh, unpooled console connection to ns/device.
func (s *Server) dialDeviceConn(ctx context.Context, ns, device string) (*deviceConn, error) {
	if s.dialer == nil {
		return nil, fmt.Errorf("portal console not wired (set WANCTL_RELAY, WANCTL_PORTAL_TOKEN)")
	}
	key := larkDeviceKey(ns, device)
	fingerprint, err := s.registeredFingerprint(ctx, ns, device)
	if err != nil {
		return nil, err
	}
	if _, err := s.dialer.PinServer(ctx, key, fingerprint, false); err != nil {
		return nil, fmt.Errorf("portal device identity: %w", err)
	}
	conn, err := s.dialer.OpenConsole(ctx, key)
	if err != nil {
		return nil, err
	}
	return newDeviceConn(conn), nil
}

func (s *Server) registeredFingerprint(ctx context.Context, ns, device string) (string, error) {
	devices, err := fetchNamespaceDevices(s.adminReq, "lookup registered device identity", ns)
	if err != nil {
		return "", err
	}
	for _, d := range devices {
		if orDefault(d.Owner, ns) == ns && d.Name == device {
			if !transport.ValidFingerprint(d.Fingerprint) {
				return "", &deviceRegistrationError{target: larkDeviceKey(ns, device), reason: "relay has no valid registered fingerprint"}
			}
			return d.Fingerprint, nil
		}
	}
	return "", &deviceRegistrationError{target: larkDeviceKey(ns, device), reason: "relay has no registered identity"}
}

type deviceRegistrationError struct {
	target string
	reason string
}

func (e *deviceRegistrationError) Error() string {
	return fmt.Sprintf("%s for %q", e.reason, e.target)
}

const errDeviceIdentityChanged = "device_identity_changed"

type identityChanged struct {
	Error   string `json:"error"`
	Device  string `json:"device"`
	Pinned  string `json:"pinned"`
	Offered string `json:"offered"`
}

func (s *Server) connError(w http.ResponseWriter, device string, err error) {
	var mismatch *transport.MismatchError
	if errors.As(err, &mismatch) {
		writeJSONStatus(w, http.StatusConflict, identityChanged{
			Error: errDeviceIdentityChanged, Device: device, Pinned: mismatch.Stored, Offered: mismatch.Offered,
		})
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

func (s *Server) handleDeviceIdentityAccept(w http.ResponseWriter, r *http.Request) {
	var body struct{ Device, Fingerprint string }
	json.NewDecoder(r.Body).Decode(&body)
	ns, ok := s.requireDeviceConsole(w, r, body.Device)
	if !ok {
		return
	}
	if s.dialer == nil {
		http.Error(w, "portal console not wired (set WANCTL_RELAY, WANCTL_PORTAL_TOKEN)", http.StatusServiceUnavailable)
		return
	}
	current, err := s.registeredFingerprint(r.Context(), ns, body.Device)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if body.Fingerprint != current {
		http.Error(w, "设备指纹在你确认前又变了，请刷新页面重新确认", http.StatusConflict)
		return
	}
	if _, err := s.dialer.PinServer(r.Context(), larkDeviceKey(ns, body.Device), current, true); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	s.dropConn(ns, body.Device)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) forgetPin(ns, device string) {
	if s.known != nil {
		_ = s.known.RemoveName(larkDeviceKey(ns, device))
	}
}

func (s *Server) dropConn(ns, device string) {
	key := larkDeviceKey(ns, device)
	s.mu.Lock()
	if d := s.conns[key]; d != nil {
		d.close()
		delete(s.conns, key)
	}
	s.mu.Unlock()
}

// --- device console handlers ---

func (s *Server) handleDeviceConsole(w http.ResponseWriter, r *http.Request) {
	device := r.URL.Query().Get("device")
	d, ns, ok := s.consoleConn(w, r, device)
	if !ok {
		return
	}
	st, err := d.state()
	if err != nil {
		s.dropConn(ns, device)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, struct {
		console.State
		LarkDeliveryHealth *larkDeliveryHealth `json:"lark_delivery_health,omitempty"`
	}{State: st, LarkDeliveryHealth: s.larkDeliveryHealth(ns, device)})
}

func (s *Server) handleDeviceDecide(w http.ResponseWriter, r *http.Request) {
	var body struct{ Device, ID, Verdict string }
	json.NewDecoder(r.Body).Decode(&body)
	d, _, ok := s.consoleConn(w, r, body.Device)
	if !ok {
		return
	}
	found, err := d.decideFound(body.ID, body.Verdict, "portal:"+s.identity(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !found {
		http.Error(w, "request_gone", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleDevicePair(w http.ResponseWriter, r *http.Request) {
	var body struct{ Device, FP, Verdict string }
	json.NewDecoder(r.Body).Decode(&body)
	d, _, ok := s.consoleConn(w, r, body.Device)
	if !ok {
		return
	}
	err := d.pairDecide(body.FP, body.Verdict)
	if errors.Is(err, errPairingGone) {
		http.Error(w, "pairing_gone", http.StatusNotFound)
		return
	}
	writeOKOrBadGateway(w, err)
}

func (s *Server) handleDeviceUntrust(w http.ResponseWriter, r *http.Request) {
	var body struct{ Device, FP string }
	json.NewDecoder(r.Body).Decode(&body)
	if d, _, ok := s.consoleConn(w, r, body.Device); ok {
		writeOKOrBadGateway(w, d.untrust(body.FP))
	}
}

func (s *Server) handleDeviceRemove(w http.ResponseWriter, r *http.Request) {
	var body struct{ Device string }
	json.NewDecoder(r.Body).Decode(&body)
	ns, ok := s.requireOwnedDevice(w, r, body.Device, "只能解绑自己的设备")
	if !ok {
		return
	}
	s.dropConn(ns, body.Device)
	s.forgetPin(ns, body.Device)
	resp, err := s.adminReq(http.MethodPost, "/admin/devices/remove", nil, map[string]string{"namespace": ns, "device": body.Device})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		http.Error(w, "remove failed: "+string(b), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleDeviceAlias(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Device string `json:"device"`
		Alias  string `json:"alias"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	ns, ok := s.requireOwnedDevice(w, r, body.Device, "只能修改自己设备的别名")
	if !ok {
		return
	}
	s.proxyAdmin(w, http.MethodPost, "/admin/devices/alias", nil, map[string]string{
		"namespace": ns, "device": body.Device, "alias": body.Alias,
	})
}

func (s *Server) handleDeviceRules(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Device, Op, Kind, Pattern, Dir, Scope string
		Index                                 int
	}
	json.NewDecoder(r.Body).Decode(&body)
	d, _, ok := s.consoleConn(w, r, body.Device)
	if !ok {
		return
	}
	if body.Op == "rm" {
		writeOKOrBadGateway(w, d.removeRule(body.Index))
		return
	}
	writeOKOrBadGateway(w, d.addRule(body.Kind, body.Pattern, body.Dir, body.Scope))
}

func (s *Server) handleDeviceMode(w http.ResponseWriter, r *http.Request) {
	var body struct{ Device, Mode string }
	json.NewDecoder(r.Body).Decode(&body)
	if d, _, ok := s.consoleConn(w, r, body.Device); ok {
		writeOKOrBadGateway(w, d.setMode(body.Mode))
	}
}

func (s *Server) handleDeviceLogs(w http.ResponseWriter, r *http.Request) {
	device := r.URL.Query().Get("device")
	ns, ok := s.requireDeviceUse(w, r, device)
	if !ok {
		return
	}
	d, err := s.deviceConnFor(r.Context(), ns, device)
	if err != nil {
		s.connError(w, device, err)
		return
	}
	raw, err := d.logs(r.URL.Query().Get("type"), r.URL.Query().Get("grep"), r.URL.Query().Get("since"), 200)
	if err != nil {
		s.dropConn(ns, device)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if merged, err := mergeConnectRuns(raw); err == nil {
		raw = merged
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"logs":`))
	w.Write(raw)
	w.Write([]byte(`}`))
}
