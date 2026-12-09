package relay

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"wanctl/internal/clientip"
	"wanctl/internal/mcpauth"
)

// OAuth 2.1 for the hosted MCP endpoint (docs/adr/0008-mcp-oauth-split-portal-relay.md).
// Machine endpoints (discovery, registration, token, revocation) live here;
// interactive consent lives on the portal and talks here over the admin secret.
const (
	oauthScope        = "wanctl"
	oauthAccessTTL    = time.Hour
	oauthRefreshTTL   = 30 * 24 * time.Hour
	oauthRequestTTL   = 10 * time.Minute
	oauthCodeTTL      = 10 * time.Minute
	oauthMaxRedirects = 5
	oauthTokenDays    = int(oauthRefreshTTL / (24 * time.Hour))
)

// Dynamic registration bounds (unauthenticated RFC 7591 writes durable rows).
const (
	oauthRegistrationsPerClient = 10
	oauthRegistrationWindow     = time.Hour
	oauthRegistrationClients    = 4096
	oauthMaxUnusedClients       = 500
	oauthUnusedClientTTL        = 24 * time.Hour
)

// OAuthClient is a dynamically registered RFC 7591 client.
type OAuthClient struct {
	ID           string
	SecretHash   string // "" when auth method is "none"
	Name         string
	RedirectURIs []string
	AuthMethod   string
	CreatedAt    time.Time
}

// OAuthRefresh is a stored refresh token whose Grant is sealed with mcpSeed.
type OAuthRefresh struct {
	Hash      string
	ClientID  string
	Namespace string
	Grant     string
	ExpiresAt time.Time
	RevokedAt time.Time
}

// OAuthStore is the durable storage backing MCP OAuth.
type OAuthStore interface {
	// RegisterOAuthClient purges unused clients older than staleBefore (excluding
	// inFlight) and stores c only if unused clients remain below maxUnused.
	RegisterOAuthClient(c OAuthClient, maxUnused int, staleBefore time.Time, inFlight []string) (bool, error)
	OAuthClient(id string) (OAuthClient, bool, error)
	PutOAuthRefresh(OAuthRefresh) error
	OAuthRefresh(hash string) (OAuthRefresh, bool, error)
	// RevokeOAuthRefresh returns true only for the caller that actually revoked
	// the row, preventing concurrent refresh-token reuse races.
	RevokeOAuthRefresh(hash string) (bool, error)
	RevokeRelayTokenHash(namespace, hash string) error
	// ExtendRelayTokenHash moves expiry only for a live, non-disabled token.
	ExtendRelayTokenHash(namespace, hash string, until time.Time) (bool, error)
}

type oauthAuthzRequest struct {
	id            string
	clientID      string
	clientName    string
	redirectURI   string
	state         string
	codeChallenge string
	resource      string
	expires       time.Time
}

type oauthCode struct {
	clientID      string
	redirectURI   string
	codeChallenge string
	namespace     string
	resource      string
	expires       time.Time
}

// SetMCPOAuth enables OAuth for the hosted MCP endpoint using the shared MCP seed.
func (r *Relay) SetMCPOAuth(seed []byte, store OAuthStore) {
	r.mcpSeed = append([]byte(nil), seed...)
	r.oauthStore = store
	r.oauthRequests = map[string]*oauthAuthzRequest{}
	r.oauthCodes = map[string]*oauthCode{}
}

func (r *Relay) oauthEnabled() bool {
	return len(r.mcpSeed) > 0 && r.oauthStore != nil && r.admin != nil && publicOrigin() != ""
}

func portalOrigin() string {
	return strings.TrimRight(os.Getenv("WANCTL_PORTAL"), "/")
}

func (r *Relay) registerOAuth(mux *http.ServeMux) {
	mux.HandleFunc("/.well-known/oauth-protected-resource", r.oauthProtectedResource)
	mux.HandleFunc("/.well-known/oauth-protected-resource/", r.oauthProtectedResource)
	mux.HandleFunc("/.well-known/oauth-authorization-server", r.oauthAuthorizationServer)
	mux.HandleFunc("/.well-known/oauth-authorization-server/", r.oauthAuthorizationServer)
	mux.HandleFunc("/oauth/register", r.oauthRegister)
	mux.HandleFunc("/oauth/token", r.oauthToken)
	mux.HandleFunc("/oauth/revoke", r.oauthRevoke)
	mux.HandleFunc("/admin/oauth/authorize-request", r.adminOAuthAuthorizeRequest)
	mux.HandleFunc("/admin/oauth/approve", r.adminOAuthApprove)
	mux.HandleFunc("/admin/oauth/deny", r.adminOAuthDeny)
}

func (r *Relay) requireOAuthPost(w http.ResponseWriter, req *http.Request) bool {
	if !requireMethod(w, req, http.MethodPost) {
		return false
	}
	if !r.oauthEnabled() {
		http.NotFound(w, req)
		return false
	}
	return true
}

func (r *Relay) requireAdminOAuth(w http.ResponseWriter, req *http.Request) bool {
	if !r.adminOK(req) || !r.oauthEnabled() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func (r *Relay) parseOAuthFormClient(w http.ResponseWriter, req *http.Request) (OAuthClient, bool) {
	if !r.requireOAuthPost(w, req) {
		return OAuthClient{}, false
	}
	if err := req.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "body must be application/x-www-form-urlencoded")
		return OAuthClient{}, false
	}
	return r.authenticateOAuthClient(w, req)
}

// --- discovery ---

// MCPResourceURL is the resource identifier clients bind their tokens to.
func MCPResourceURL() string {
	if origin := publicOrigin(); origin != "" {
		return origin + "/mcp"
	}
	return ""
}

// validResource accepts both /mcp and the /wanctl-mcp alias.
func validResource(resource string) bool {
	origin := publicOrigin()
	if origin == "" {
		return false
	}
	resource = strings.TrimRight(resource, "/")
	return resource == origin+"/mcp" || resource == origin+"/wanctl-mcp"
}

func (r *Relay) oauthProtectedResource(w http.ResponseWriter, req *http.Request) {
	if !r.oauthMetadataOK(w, req) {
		return
	}
	origin := publicOrigin()
	writeOAuthJSON(w, map[string]any{
		"resource":                 origin + "/mcp",
		"authorization_servers":    []string{origin},
		"bearer_methods_supported": []string{"header"},
	})
}

func (r *Relay) oauthAuthorizationServer(w http.ResponseWriter, req *http.Request) {
	if !r.oauthMetadataOK(w, req) {
		return
	}
	origin := publicOrigin()
	writeOAuthJSON(w, map[string]any{
		"issuer":                                origin,
		"authorization_endpoint":                portalOrigin() + "/oauth/authorize",
		"token_endpoint":                        origin + "/oauth/token",
		"registration_endpoint":                 origin + "/oauth/register",
		"revocation_endpoint":                   origin + "/oauth/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                      []string{oauthScope},
	})
}

func (r *Relay) oauthMetadataOK(w http.ResponseWriter, req *http.Request) bool {
	if !requireMethod(w, req, http.MethodGet, http.MethodHead) {
		return false
	}
	if !r.oauthEnabled() || portalOrigin() == "" {
		http.NotFound(w, req)
		return false
	}
	return true
}

func writeOAuthJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, v)
}

// --- dynamic client registration (RFC 7591) ---

func (r *Relay) oauthRegister(w http.ResponseWriter, req *http.Request) {
	if !r.requireOAuthPost(w, req) {
		return
	}
	var body struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		Scope                   string   `json:"scope"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "body must be JSON")
		return
	}
	if len(body.RedirectURIs) == 0 || len(body.RedirectURIs) > oauthMaxRedirects {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri",
			fmt.Sprintf("supply 1 to %d redirect_uris", oauthMaxRedirects))
		return
	}
	for _, u := range body.RedirectURIs {
		if err := validRedirectURI(u); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	method := body.TokenEndpointAuthMethod
	if method == "" {
		method = "client_secret_post"
	}
	switch method {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata",
			"token_endpoint_auth_method must be none, client_secret_post or client_secret_basic")
		return
	}
	name := strings.TrimSpace(body.ClientName)
	if name == "" {
		name = "Unnamed MCP client"
	}
	if len(name) > 120 {
		name = name[:120]
	}
	client := OAuthClient{
		ID:           "wco_" + randHex(16),
		Name:         name,
		RedirectURIs: body.RedirectURIs,
		AuthMethod:   method,
		CreatedAt:    time.Now(),
	}
	secret := ""
	if method != "none" {
		secret = "wcs_" + randHex(32)
		client.SecretHash = HashToken(secret)
	}
	// Charge budget only after validation passes.
	if ok, wait := r.oauthRegistrations.take(clientip.Key(req), time.Now()); !ok {
		w.Header().Set("Retry-After", retryAfter(wait))
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable",
			"too many client registrations from this address; try again later")
		return
	}
	stored, err := r.oauthStore.RegisterOAuthClient(client, oauthMaxUnusedClients,
		client.CreatedAt.Add(-oauthUnusedClientTTL), r.oauthClientsInFlight())
	if err != nil {
		http.Error(w, "store client: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !stored {
		w.Header().Set("Retry-After", retryAfter(time.Hour))
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable",
			"this server is not accepting new client registrations right now; try again later")
		return
	}
	out := map[string]any{
		"client_id":                  client.ID,
		"client_id_issued_at":        client.CreatedAt.Unix(),
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": method,
		"scope":                      oauthScope,
	}
	if secret != "" {
		out["client_secret"] = secret
		out["client_secret_expires_at"] = 0
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(out)
}

func (r *Relay) oauthClientsInFlight() []string {
	r.oauthMu.Lock()
	defer r.oauthMu.Unlock()
	r.purgeOAuthLocked()
	ids := make([]string, 0, len(r.oauthRequests)+len(r.oauthCodes))
	for _, ar := range r.oauthRequests {
		ids = append(ids, ar.clientID)
	}
	for _, c := range r.oauthCodes {
		ids = append(ids, c.clientID)
	}
	return ids
}

// registrationBudget bounds registrations per client address in fixed windows.
type registrationBudget struct {
	mu      sync.Mutex
	windows map[string]registrationWindow
}

type registrationWindow struct {
	start time.Time
	count int
}

func (b *registrationBudget) take(key string, now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.windows == nil {
		b.windows = map[string]registrationWindow{}
	}
	w, found := b.windows[key]
	if found && now.Sub(w.start) >= oauthRegistrationWindow {
		found = false
	}
	if !found {
		if len(b.windows) >= oauthRegistrationClients {
			for k, old := range b.windows {
				if now.Sub(old.start) >= oauthRegistrationWindow {
					delete(b.windows, k)
				}
			}
			if len(b.windows) >= oauthRegistrationClients {
				return false, time.Minute
			}
		}
		w = registrationWindow{start: now}
	}
	if w.count >= oauthRegistrationsPerClient {
		return false, w.start.Add(oauthRegistrationWindow).Sub(now)
	}
	w.count++
	b.windows[key] = w
	return true, 0
}

func retryAfter(d time.Duration) string {
	return strconv.Itoa(max(1, int((d+time.Second-1)/time.Second)))
}

// validRedirectURI allows https anywhere and http on loopback only, with no fragment.
func validRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("redirect_uri %q is not an absolute URL", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("redirect_uri %q must not carry a fragment", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("redirect_uri %q may only use http on loopback", raw)
	default:
		return fmt.Errorf("redirect_uri %q must be https (or http on loopback)", raw)
	}
}

// --- portal internal calls ---

// adminOAuthAuthorizeRequest validates and records a pending browser request
// without minting any credential (reached via GET on the portal; SEC-C-04).
func (r *Relay) adminOAuthAuthorizeRequest(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminOAuth(w, req) {
		return
	}
	var body struct {
		ClientID            string `json:"client_id"`
		RedirectURI         string `json:"redirect_uri"`
		ResponseType        string `json:"response_type"`
		CodeChallenge       string `json:"code_challenge"`
		CodeChallengeMethod string `json:"code_challenge_method"`
		State               string `json:"state"`
		Scope               string `json:"scope"`
		Resource            string `json:"resource"`
	}
	json.NewDecoder(req.Body).Decode(&body)

	client, found, err := r.oauthStore.OAuthClient(body.ClientID)
	if err != nil {
		http.Error(w, "lookup client: "+err.Error(), http.StatusBadGateway)
		return
	}
	// Refuse unregistered client/redirect in place to prevent open redirects.
	if !found {
		oauthError(w, http.StatusBadRequest, "invalid_client", "unknown client_id; register first")
		return
	}
	if !clientOwnsRedirect(client, body.RedirectURI) {
		oauthError(w, http.StatusBadRequest, "invalid_request", "redirect_uri is not registered for this client")
		return
	}
	if body.ResponseType != "code" {
		oauthError(w, http.StatusBadRequest, "unsupported_response_type", "only response_type=code is supported")
		return
	}
	if body.CodeChallengeMethod != "S256" || len(body.CodeChallenge) < 43 || len(body.CodeChallenge) > 128 {
		oauthError(w, http.StatusBadRequest, "invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	}
	if body.Scope != "" && body.Scope != oauthScope {
		oauthError(w, http.StatusBadRequest, "invalid_scope", "the only scope is "+oauthScope)
		return
	}
	if body.Resource != "" && !validResource(body.Resource) {
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+MCPResourceURL())
		return
	}
	ar := &oauthAuthzRequest{
		id:            randHex(16),
		clientID:      client.ID,
		clientName:    client.Name,
		redirectURI:   body.RedirectURI,
		state:         body.State,
		codeChallenge: body.CodeChallenge,
		resource:      body.Resource,
		expires:       time.Now().Add(oauthRequestTTL),
	}
	r.oauthMu.Lock()
	r.purgeOAuthLocked()
	r.oauthRequests[ar.id] = ar
	r.oauthMu.Unlock()
	writeJSON(w, map[string]any{
		"request_id":   ar.id,
		"client_name":  ar.clientName,
		"client_id":    ar.clientID,
		"redirect_uri": ar.redirectURI,
		"expires_in":   int(oauthRequestTTL.Seconds()),
	})
}

func (r *Relay) adminOAuthApprove(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminOAuth(w, req) {
		return
	}
	var body struct {
		RequestID string `json:"request_id"`
		Namespace string `json:"namespace"`
	}
	json.NewDecoder(req.Body).Decode(&body)
	if body.Namespace == "" {
		http.Error(w, "namespace required", http.StatusBadRequest)
		return
	}
	ar, ok := r.takeOAuthRequest(body.RequestID)
	if !ok {
		http.Error(w, "request expired or already answered", http.StatusConflict)
		return
	}
	code := "wac_" + randHex(24)
	r.oauthMu.Lock()
	r.oauthCodes[code] = &oauthCode{
		clientID:      ar.clientID,
		redirectURI:   ar.redirectURI,
		codeChallenge: ar.codeChallenge,
		namespace:     body.Namespace,
		resource:      ar.resource,
		expires:       time.Now().Add(oauthCodeTTL),
	}
	r.oauthMu.Unlock()
	if r.audit != nil {
		r.audit.Audit(body.Namespace, "", "mcp-oauth-approve "+ar.clientID)
	}
	writeJSON(w, map[string]any{"redirect": redirectWith(ar.redirectURI, url.Values{
		"code":  {code},
		"state": {ar.state},
	})})
}

func (r *Relay) adminOAuthDeny(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminOAuth(w, req) {
		return
	}
	var body struct {
		RequestID string `json:"request_id"`
	}
	json.NewDecoder(req.Body).Decode(&body)
	ar, ok := r.takeOAuthRequest(body.RequestID)
	if !ok {
		http.Error(w, "request expired or already answered", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]any{"redirect": redirectWith(ar.redirectURI, url.Values{
		"error":             {"access_denied"},
		"error_description": {"the account owner declined this request"},
		"state":             {ar.state},
	})})
}

func (r *Relay) takeOAuthRequest(id string) (*oauthAuthzRequest, bool) {
	r.oauthMu.Lock()
	defer r.oauthMu.Unlock()
	r.purgeOAuthLocked()
	ar := r.oauthRequests[id]
	if ar == nil {
		return nil, false
	}
	delete(r.oauthRequests, id)
	return ar, true
}

func redirectWith(redirectURI string, params url.Values) string {
	if params.Get("state") == "" {
		params.Del("state")
	}
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	for k, vs := range params {
		for _, v := range vs {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func clientOwnsRedirect(c OAuthClient, uri string) bool {
	for _, registered := range c.RedirectURIs {
		if registered == uri {
			return true
		}
	}
	return false
}

func (r *Relay) purgeOAuthLocked() {
	now := time.Now()
	for id, ar := range r.oauthRequests {
		if now.After(ar.expires) {
			delete(r.oauthRequests, id)
		}
	}
	for code, c := range r.oauthCodes {
		if now.After(c.expires) {
			delete(r.oauthCodes, code)
		}
	}
}

// --- token endpoint ---

func (r *Relay) oauthToken(w http.ResponseWriter, req *http.Request) {
	client, ok := r.parseOAuthFormClient(w, req)
	if !ok {
		return
	}
	switch req.PostForm.Get("grant_type") {
	case "authorization_code":
		r.oauthTokenFromCode(w, req, client)
	case "refresh_token":
		r.oauthTokenFromRefresh(w, req, client)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type",
			"grant_type must be authorization_code or refresh_token")
	}
}

func (r *Relay) authenticateOAuthClient(w http.ResponseWriter, req *http.Request) (OAuthClient, bool) {
	id, secret := req.PostForm.Get("client_id"), req.PostForm.Get("client_secret")
	if basicID, basicSecret, has := req.BasicAuth(); has {
		if id != "" && id != basicID {
			oauthError(w, http.StatusUnauthorized, "invalid_client", "client_id in body and Authorization disagree")
			return OAuthClient{}, false
		}
		id, secret = basicID, basicSecret
	}
	if id == "" {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "client_id required")
		return OAuthClient{}, false
	}
	client, found, err := r.oauthStore.OAuthClient(id)
	if err != nil {
		http.Error(w, "lookup client: "+err.Error(), http.StatusBadGateway)
		return OAuthClient{}, false
	}
	if !found {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return OAuthClient{}, false
	}
	if client.SecretHash == "" {
		return client, true
	}
	if subtle.ConstantTimeCompare([]byte(HashToken(secret)), []byte(client.SecretHash)) != 1 {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return OAuthClient{}, false
	}
	return client, true
}

func (r *Relay) oauthTokenFromCode(w http.ResponseWriter, req *http.Request, client OAuthClient) {
	code := req.PostForm.Get("code")
	r.oauthMu.Lock()
	r.purgeOAuthLocked()
	c := r.oauthCodes[code]
	if c != nil {
		// Single use: consume before any subsequent check can fail.
		delete(r.oauthCodes, code)
	}
	r.oauthMu.Unlock()
	if c == nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is unknown, expired or already used")
		return
	}
	if c.clientID != client.ID {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "authorization code was issued to another client")
		return
	}
	if got := req.PostForm.Get("redirect_uri"); got != c.redirectURI {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri does not match the authorization request")
		return
	}
	if res := req.PostForm.Get("resource"); res != "" && !validResource(res) {
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+MCPResourceURL())
		return
	}
	if !pkceMatches(c.codeChallenge, req.PostForm.Get("code_verifier")) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match code_challenge")
		return
	}
	// Mint the namespace token only on redemption so abandoned consents leave no credential.
	token, err := r.admin.IssueToken(c.namespace, "oauth:"+client.Name, oauthTokenDays)
	if err != nil {
		http.Error(w, "issue token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	r.writeOAuthTokens(w, c.namespace, token, client.ID)
}

func (r *Relay) oauthTokenFromRefresh(w http.ResponseWriter, req *http.Request, client OAuthClient) {
	presented := req.PostForm.Get("refresh_token")
	if presented == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "refresh_token required")
		return
	}
	row, found, err := r.oauthStore.OAuthRefresh(HashToken(presented))
	if err != nil {
		http.Error(w, "lookup refresh token: "+err.Error(), http.StatusBadGateway)
		return
	}
	if !found || !row.RevokedAt.IsZero() || time.Now().After(row.ExpiresAt) || row.ClientID != client.ID {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is unknown, expired, revoked or issued to another client")
		return
	}
	claim, err := mcpauth.OpenGrant(r.mcpSeed, row.Grant, time.Now())
	if err != nil || !r.ResolveOAuthToken(claim.Namespace, claim.Token) {
		// Seed rotated, token revoked, or account disabled: refuse before rotating
		// so re-enabling an account preserves its existing refresh chain.
		oauthError(w, http.StatusBadRequest, "invalid_grant", "this authorization is no longer valid; authorize again")
		return
	}
	revoked, err := r.oauthStore.RevokeOAuthRefresh(row.Hash)
	if err != nil {
		http.Error(w, "rotate refresh token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !revoked {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is unknown, expired, revoked or issued to another client")
		return
	}
	r.writeOAuthTokens(w, claim.Namespace, claim.Token, client.ID)
}

// writeOAuthTokens aligns the namespace token's expiry with the new refresh
// token, seals the access/grant envelopes, and stores the replacement row.
func (r *Relay) writeOAuthTokens(w http.ResponseWriter, namespace, relayToken, clientID string) {
	now := time.Now()
	expires := now.Add(oauthRefreshTTL)
	live, err := r.oauthStore.ExtendRelayTokenHash(namespace, HashToken(relayToken), expires)
	if err != nil {
		http.Error(w, "renew token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !live {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "this authorization is no longer valid; authorize again")
		return
	}
	access, _, err := mcpauth.SealAccess(r.mcpSeed, namespace, relayToken, clientID, now, oauthAccessTTL)
	if err != nil {
		http.Error(w, "seal access token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	grant, _, err := mcpauth.SealGrant(r.mcpSeed, namespace, relayToken, clientID, now, oauthRefreshTTL)
	if err != nil {
		http.Error(w, "seal grant: "+err.Error(), http.StatusInternalServerError)
		return
	}
	refresh := "wrt_" + randHex(32)
	if err := r.oauthStore.PutOAuthRefresh(OAuthRefresh{
		Hash:      HashToken(refresh),
		ClientID:  clientID,
		Namespace: namespace,
		Grant:     grant,
		ExpiresAt: expires,
	}); err != nil {
		http.Error(w, "store refresh token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSONNoStore(w, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(oauthAccessTTL.Seconds()),
		"refresh_token": refresh,
		"scope":         oauthScope,
	})
}

// --- revocation (RFC 7009) ---

func (r *Relay) oauthRevoke(w http.ResponseWriter, req *http.Request) {
	client, ok := r.parseOAuthFormClient(w, req)
	if !ok {
		return
	}
	// RFC 7009 returns 200 even for unknown tokens.
	if token := req.PostForm.Get("token"); token != "" {
		if row, found, err := r.oauthStore.OAuthRefresh(HashToken(token)); err == nil && found && row.ClientID == client.ID {
			r.revokeOAuthGrant(row)
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) revokeOAuthGrant(row OAuthRefresh) {
	_, _ = r.oauthStore.RevokeOAuthRefresh(row.Hash)
	if claim, err := mcpauth.OpenGrant(r.mcpSeed, row.Grant, time.Now()); err == nil {
		tokenHash := HashToken(claim.Token)
		_ = r.oauthStore.RevokeRelayTokenHash(claim.Namespace, tokenHash)
		r.closeLeasesByTokenHash(tokenHash)
		r.revokeLANTicketsForNamespace(claim.Namespace, "token_revoked")
		r.notifySatellitesInvalidate(claim.Namespace, tokenHash, "token_revoked")
	}
}

// RevokeOAuthRelayToken revokes the namespace token backing a live MCP OAuth session.
func (r *Relay) RevokeOAuthRelayToken(namespace, token string) error {
	if r.oauthStore == nil {
		return fmt.Errorf("oauth is not configured")
	}
	tokenHash := HashToken(token)
	err := r.oauthStore.RevokeRelayTokenHash(namespace, tokenHash)
	if err == nil {
		r.closeLeasesByTokenHash(tokenHash)
		r.revokeLANTicketsForNamespace(namespace, "token_revoked")
		r.notifySatellitesInvalidate(namespace, tokenHash, "token_revoked")
	}
	return err
}

// ResolveOAuthToken reports whether the namespace token inside an access token is still live.
func (r *Relay) ResolveOAuthToken(namespace, token string) bool {
	ns, ok := r.ts.Resolve(token)
	return ok && ns == namespace
}

func pkceMatches(challenge, verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func oauthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="wanctl"`)
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": description,
	})
}
