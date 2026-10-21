// Package mcp wires the wanctl-flavored Model Context Protocol server. It
// supports two shapes:
//   - ServeStdio: a child process spawned by an AI host on the user's machine,
//     backed by the local wanctl config dir.
//   - Handler: the relay's hosted Streamable HTTP endpoint (multi-user). Every
//     request carries an OAuth 2.1 bearer, which names the namespace; the
//     controller identity is HKDF-derived per namespace, so reconnects keep a
//     stable fingerprint with no private-key persistence.
package mcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"wanctl/internal/catalog"
	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/mcpauth"
	"wanctl/internal/protocol"
	"wanctl/internal/script"
	"wanctl/internal/transport"

	mcpapi "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"golang.org/x/crypto/hkdf"
)

// ServeStdio runs the MCP server over stdio: single user, backed by the local
// wanctl config dir. Intended for AI hosts that spawn `wanctl mcp` as a child.
func ServeStdio() error {
	return ServeStdioWorkspaceSession(false)
}

// ServeStdioWorkspaceSession enables binding only when the host explicitly
// dedicates this process to one conversation; it is never an HTTP default.
func ServeStdioWorkspaceSession(enabled bool) error {
	stdio := newLocalFsSession()
	defer stdio.closePool()
	sessions = &sessionStore{stdio: stdio}
	if enabled {
		binding := newWorkspaceConversation()
		if raw := os.Getenv("WANCTL_WORKSPACE"); raw != "" {
			ref, err := client.ParseWorkspace(raw)
			if err != nil {
				return fmt.Errorf("WANCTL_WORKSPACE: %w", err)
			}
			binding.ref = ref.String()
		}
		defer binding.link.Close()
		return server.ServeStdio(newMCPServer(false, binding))
	}
	return server.ServeStdio(newMCPServer(false))
}

// Options configures the hosted MCP handler.
type Options struct {
	Seed         []byte       // ≥32-byte master secret for OAuth tokens and HKDF controller identity
	EndpointPath string       // public path (usually "/mcp") used by mcp-go to rewrite session URLs
	OAuth        *OAuthConfig // required: hosted endpoint authenticates with OAuth 2.1 bearer only
}

// OAuthConfig authenticates every hosted MCP request via stateless OAuth 2.1 bearer
// tokens rather than in-memory session logins (CX-04; ADR 0008).
type OAuthConfig struct {
	ResourceMetadataURL string                             // RFC 9728 metadata URL advertised on 401
	Live                func(namespace, token string) bool // checked per request for immediate revocation
	Revoke              func(namespace, token string) error
}

// Handler returns the hosted Streamable HTTP MCP endpoint for /mcp.
func Handler(o Options) (http.Handler, error) {
	if len(o.Seed) < mcpauth.MinSeedBytes {
		return nil, fmt.Errorf("mcp seed must be at least %d bytes, got %d", mcpauth.MinSeedBytes, len(o.Seed))
	}
	if o.OAuth == nil || o.OAuth.ResourceMetadataURL == "" {
		return nil, errors.New("hosted MCP authenticates with OAuth only; it needs the relay's OAuth server (DATABASE_URL, WANCTL_PUBLIC_ORIGIN, WANCTL_PORTAL)")
	}
	store := &sessionStore{
		seed:   append([]byte(nil), o.Seed...),
		m:      map[string]*remoteSession{},
		open:   map[string]*transportSession{},
		trust:  map[string]*transport.Store{},
		oauth:  o.OAuth,
		pooled: true,
	}
	sessions = store
	go store.gcLoop()
	s := newMCPServer(true)
	opts := []server.StreamableHTTPOption{server.WithSessionIdManager(sessionIDs{store: store})}
	if o.EndpointPath != "" {
		opts = append(opts, server.WithEndpointPath(o.EndpointPath))
	}
	// Carry the oauthGate verdict into mcp-go's request context.
	opts = append(opts, server.WithHTTPContextFunc(func(ctx context.Context, req *http.Request) context.Context {
		if claim, ok := oauthClaimFrom(req.Context()); ok {
			return context.WithValue(ctx, oauthClaimKey{}, claim)
		}
		return ctx
	}))
	streamable := server.NewStreamableHTTPServer(s, opts...)
	store.terminate = terminateVia(streamable)
	return oauthGate(append([]byte(nil), o.Seed...), o.OAuth, store.dropOAuthSession, refuseBrowserOrigins(store.gate(streamable))), nil
}

// Unavailable returns a 503 JSON-RPC handler explaining why /mcp cannot run.
func Unavailable(reason string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSONRPCUnavailable(w, reason, 0)
	})
}

func writeJSONRPCUnavailable(w http.ResponseWriter, reason string, retryAfterSec int) {
	w.Header().Set("Content-Type", "application/json")
	if retryAfterSec > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSec))
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": -32000, "message": reason},
	})
}

type oauthClaimKey struct{}

func oauthClaimFrom(ctx context.Context) (mcpauth.Claim, bool) {
	claim, ok := ctx.Value(oauthClaimKey{}).(mcpauth.Claim)
	return claim, ok
}

// oauthGate verifies the OAuth 2.1 bearer before mcp-go sees the request.
// Missing credentials get a bare challenge (RFC 6750 §3.1).
func oauthGate(seed []byte, cfg *OAuthConfig, onRevoked func(jti string), next http.Handler) http.Handler {
	challenge := `Bearer resource_metadata="` + cfg.ResourceMetadataURL + `"`
	deny := func(w http.ResponseWriter, code, description string) {
		header := challenge
		if code != "invalid_request" {
			header += `, error="` + code + `", error_description="` + description + `"`
		}
		w.Header().Set("WWW-Authenticate", header)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"` + code + `","error_description":"` + description + `"}`))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw := strings.TrimSpace(req.Header.Get("Authorization"))
		if raw == "" {
			deny(w, "invalid_request", "this endpoint needs an OAuth 2.1 access token; authorize to get one")
			return
		}
		bearer := ""
		if len(raw) > 7 && strings.EqualFold(raw[:7], "Bearer ") {
			bearer = strings.TrimSpace(raw[7:])
		}
		if bearer == "" || !mcpauth.IsAccessToken(bearer) {
			deny(w, "invalid_token", "this endpoint accepts OAuth 2.1 access tokens; authorize to get one")
			return
		}
		claim, err := mcpauth.OpenAccess(seed, bearer, time.Now())
		if err != nil {
			deny(w, "invalid_token", "access token is invalid or expired; refresh or authorize again")
			return
		}
		if cfg.Live != nil && !cfg.Live(claim.Namespace, claim.Token) {
			if onRevoked != nil {
				onRevoked(claim.JTI)
			}
			deny(w, "invalid_token", "this authorization was revoked; authorize again")
			return
		}
		next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), oauthClaimKey{}, claim)))
	})
}

// refuseBrowserOrigins rejects browser requests carrying a disallowed Origin
// to prevent DNS rebinding (SEC-E-05); WANCTL_MCP_ALLOWED_ORIGINS allow-lists origins.
func refuseBrowserOrigins(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if origin := req.Header.Get("Origin"); origin != "" && !originAllowed(origin) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func originAllowed(origin string) bool {
	for _, a := range strings.Split(os.Getenv("WANCTL_MCP_ALLOWED_ORIGINS"), ",") {
		if a = strings.TrimSpace(a); a != "" && strings.EqualFold(a, origin) {
			return true
		}
	}
	return false
}

// sessionAPI backs MCP tools for either stdio (localFsSession) or HTTP OAuth (remoteSession).
type sessionAPI interface {
	client() (*client.Client, *mcpapi.CallToolResult)
	clearLogin() error
	info() string
	relayURL() (string, error)
	// localFile enforces host filesystem confinement for push/pull (SEC-E-01).
	localFile(path string, write bool) (string, *mcpapi.CallToolResult)
}

type sessionStore struct {
	mu        sync.Mutex
	stdio     *localFsSession
	seed      []byte
	m         map[string]*remoteSession    // keyed by OAuth token JTI
	open      map[string]*transportSession // keyed by Mcp-Session-Id
	terminate func(id string)
	clock     func() time.Time
	oauth     *OAuthConfig
	trust     map[string]*transport.Store // namespace-shared in-memory pin store
	pooled    bool
}

var sessions *sessionStore

func (s *sessionStore) get(ctx context.Context) sessionAPI {
	if s.stdio != nil {
		return s.stdio
	}
	if claim, ok := oauthClaimFrom(ctx); ok {
		return s.oauthSession(claim)
	}
	return &remoteSession{seed: s.seed, owner: s}
}

func (s *sessionStore) oauthSession(claim mcpauth.Claim) sessionAPI {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := "oauth:" + claim.JTI
	r := s.m[key]
	if r == nil {
		r = &remoteSession{
			id: key, seed: s.seed, owner: s,
			known:      s.trustForLocked(claim.Namespace),
			oauthClaim: claim,
			token:      claim.Token, namespace: claim.Namespace,
		}
		s.m[key] = r
	}
	r.lastUsed = s.now()
	return r
}

func (s *sessionStore) trustForLocked(namespace string) *transport.Store {
	if s.trust == nil {
		s.trust = map[string]*transport.Store{}
	}
	if store := s.trust[namespace]; store != nil {
		return store
	}
	store := transport.NewMemStore()
	s.trust[namespace] = store
	return store
}

func (s *sessionStore) dropOAuthSession(jti string) {
	if s == nil || jti == "" {
		return
	}
	key := "oauth:" + jti
	s.mu.Lock()
	r := s.m[key]
	if r != nil {
		delete(s.m, key)
	}
	s.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		pool := r.pool
		r.pool = nil
		r.token, r.namespace, r.identity = "", "", nil
		r.mu.Unlock()
		if pool != nil {
			pool.Close()
		}
	}
}

func (s *sessionStore) forgetPin(namespace, device string) {
	if s == nil || namespace == "" || device == "" {
		return
	}
	target := namespace + "/" + device
	s.mu.Lock()
	store := s.trust[namespace]
	stdio := s.stdio
	var pools []*client.SessionPool
	for _, r := range s.m {
		r.mu.Lock()
		if r.namespace == namespace && r.pool != nil {
			pools = append(pools, r.pool)
		}
		r.mu.Unlock()
	}
	s.mu.Unlock()
	if store != nil {
		_ = store.RemoveName(target)
	}
	for _, pool := range pools {
		pool.Invalidate(target)
	}
	if stdio != nil {
		stdio.invalidatePool(target)
	}
}

// ForgetPinnedDevice clears a namespace/device pin when an owner unbinds the
// device (ADR 0002); never called on re-registration.
func ForgetPinnedDevice(namespace, device string) {
	sessions.forgetPin(namespace, device)
}

func (s *sessionStore) gcLoop() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for range t.C {
		s.sweep()
	}
}

func configuredRelayURL() (string, error) {
	relay, err := config.Relay()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(relay, "/"), nil
}

type localFsSession struct {
	mu   sync.Mutex
	pool *client.SessionPool
}

func newLocalFsSession() *localFsSession {
	return &localFsSession{pool: client.NewSessionPool()}
}

func (l *localFsSession) closePool() {
	l.mu.Lock()
	pool := l.pool
	l.pool = nil
	l.mu.Unlock()
	if pool != nil {
		pool.Close()
	}
}

func (l *localFsSession) resetPool() {
	l.mu.Lock()
	old := l.pool
	if old != nil {
		l.pool = client.NewSessionPool()
	}
	l.mu.Unlock()
	if old != nil {
		old.Close()
	}
}

func (l *localFsSession) invalidatePool(target string) {
	l.mu.Lock()
	pool := l.pool
	l.mu.Unlock()
	if pool != nil {
		pool.Invalidate(target)
	}
}

func (l *localFsSession) client() (*client.Client, *mcpapi.CallToolResult) {
	c, err := client.New()
	if err == nil {
		c.SetLANDirect(false)
		l.mu.Lock()
		pool := l.pool
		l.mu.Unlock()
		if pool != nil {
			c.UseSessionPool(pool)
		}
		return c, nil
	}
	if errors.Is(err, client.ErrNoToken) {
		return nil, loginRequired()
	}
	return nil, mcpapi.NewToolResultError(err.Error())
}

// localFile confines push/pull to WANCTL_MCP_LOCAL_ROOT (or cwd) and always
// refuses wanctl's own config directory.
func (l *localFsSession) localFile(path string, _ bool) (string, *mcpapi.CallToolResult) {
	abs, err := filepath.Abs(strings.TrimSpace(path))
	if err != nil {
		return "", mcpapi.NewToolResultError("local: " + err.Error())
	}
	abs = filepath.Clean(abs)
	root := strings.TrimSpace(os.Getenv("WANCTL_MCP_LOCAL_ROOT"))
	rootLabel := "the MCP server's working directory"
	if root == "" {
		root, err = os.Getwd()
		if err != nil {
			return "", mcpapi.NewToolResultError("resolve MCP working directory: " + err.Error())
		}
	} else {
		rootLabel = "WANCTL_MCP_LOCAL_ROOT"
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", mcpapi.NewToolResultError(rootLabel + ": " + err.Error())
	}
	rootAbs = resolveExisting(rootAbs)
	cand := resolveExisting(abs)
	if !pathWithin(cand, rootAbs) {
		return "", mcpapi.NewToolResultError(fmt.Sprintf(
			"local path %s is outside %s (%s); set WANCTL_MCP_LOCAL_ROOT to the exact tree the MCP server may access", abs, rootLabel, rootAbs))
	}
	if dir := config.SettingsDir(); dir != "" {
		if pathWithin(cand, resolveExisting(dir)) {
			return "", mcpapi.NewToolResultError("local path is inside wanctl's own config dir (identity, token, trust); refused")
		}
	}
	return abs, nil
}

func pathWithin(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// resolveExisting evaluates symlinks on the longest existing prefix of p.
func resolveExisting(p string) string {
	rest := ""
	for cur := p; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func (l *localFsSession) clearLogin() error {
	err := config.ClearToken()
	l.resetPool()
	return err
}
func (l *localFsSession) relayURL() (string, error) { return configuredRelayURL() }

func (l *localFsSession) info() string {
	tokPath, _ := config.TokenPath()
	dir, _ := transport.ConfigDir()
	id, _ := transport.LoadOrCreateIdentity()
	status := "NOT logged in — call wanctl_login() to start"
	switch {
	case os.Getenv("WANCTL_TOKEN") != "":
		status = "logged in (credential from WANCTL_TOKEN env)"
	case config.StoredToken() != "":
		status = "logged in (credential from " + tokPath + ")"
	}
	out := "mode:                  stdio (single-user, local config)\n" +
		"status:                " + status + "\n"
	if id != nil {
		out += "controller fingerprint: " + id.Fingerprint + "\n"
	}
	return out +
		"relay:                 " + configuredValue(settingValue("relay")) + "\n" +
		"portal:                " + configuredValue(settingValue("portal")) + "\n" +
		"config dir:            " + dir + "  (override with WANCTL_CONFIG_DIR for per-AI-user isolation)\n"
}

type remoteSession struct {
	id         string
	seed       []byte
	owner      *sessionStore
	mu         sync.Mutex
	token      string
	namespace  string
	identity   *transport.Identity
	known      *transport.Store
	lastUsed   time.Time
	oauthClaim mcpauth.Claim
	pool       *client.SessionPool
}

// ensureIdentity derives a deterministic Ed25519 identity for (seed, namespace).
func (r *remoteSession) ensureIdentity() error {
	if r.identity != nil {
		return nil
	}
	h := hkdf.New(sha256.New, r.seed, nil, []byte("wanctl-mcp:"+r.namespace))
	out := make([]byte, ed25519.SeedSize)
	if _, err := io.ReadFull(h, out); err != nil {
		return err
	}
	id, err := transport.IdentityFromSeed(out, "wanctl-mcp:"+r.namespace)
	if err != nil {
		return err
	}
	r.identity = id
	return nil
}

// localFile always fails on a shared HTTP server (SEC-E-01).
func (r *remoteSession) localFile(string, bool) (string, *mcpapi.CallToolResult) {
	return "", mcpapi.NewToolResultError("wanctl_push/wanctl_pull are unavailable on a shared (HTTP) MCP server: " +
		"'local' would be a path on the server itself. Upload with wanctl_push_blob; read remote files with wanctl_exec (e.g. cat/base64).")
}

func (r *remoteSession) client() (*client.Client, *mcpapi.CallToolResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.token == "" {
		return nil, notAuthorized()
	}
	if err := r.ensureIdentity(); err != nil {
		return nil, mcpapi.NewToolResultError("derive identity: " + err.Error())
	}
	relay, err := configuredRelayURL()
	if err != nil {
		return nil, mcpapi.NewToolResultError(err.Error())
	}
	tr := config.EnvOr("WANCTL_TRANSPORT", config.DefaultTransport)
	c := client.NewWith(r.identity, r.known, relay, r.token, tr)
	c.SetLabel(config.EnvOr("WANCTL_LABEL", "AI 助手 · MCP 会话 (ns: "+r.namespace+")"))
	if r.owner != nil && r.owner.pooled {
		if r.pool == nil {
			r.pool = client.NewSessionPoolWith(client.PoolOptions{
				MaxIdlePerKey: 1,
				MaxTotalIdle:  8,
			})
		}
		c.UseSessionPool(r.pool)
	}
	return c, nil
}

func (r *remoteSession) clearLogin() error {
	if r.owner == nil || r.owner.oauth == nil || r.owner.oauth.Revoke == nil {
		return fmt.Errorf("this endpoint cannot revoke OAuth grants; revoke the token in the portal instead")
	}
	if err := r.owner.oauth.Revoke(r.namespace, r.token); err != nil {
		return err
	}
	r.owner.mu.Lock()
	delete(r.owner.m, r.id)
	r.owner.mu.Unlock()
	r.mu.Lock()
	pool := r.pool
	r.pool = nil
	r.token, r.namespace, r.identity = "", "", nil
	r.mu.Unlock()
	if pool != nil {
		pool.Close()
	}
	return nil
}

func (r *remoteSession) relayURL() (string, error) { return configuredRelayURL() }

func (r *remoteSession) info() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := "mode:                  http (remote, OAuth bearer)\n" +
		"client:                " + r.oauthClaim.ClientID + "\n" +
		"access token expires:  " + r.oauthClaim.Expiry().UTC().Format(time.RFC3339) + "\n"
	if r.token == "" {
		out += "status:                NOT authorized — this connection's grant was revoked; authorize the connector again\n"
	} else {
		out += "status:                logged in to namespace \"" + r.namespace + "\"\n"
		if err := r.ensureIdentity(); err == nil {
			out += "controller fingerprint: " + r.identity.Fingerprint + "\n"
		}
	}
	return out +
		"relay:                 " + configuredValue(hostedRelayDisplay()) + "\n" +
		"portal:                " + configuredValue(settingValue("portal")) + "\n"
}

func hostedRelayDisplay() string {
	if origin := strings.TrimRight(os.Getenv("WANCTL_PUBLIC_ORIGIN"), "/"); origin != "" {
		return origin
	}
	return settingValue("relay")
}

func settingValue(key string) string {
	v, _ := config.Setting(key)
	return v
}

func configuredValue(value string) string {
	if value == "" {
		return "(not configured)"
	}
	return value
}

func newMCPServer(hosted bool, bindings ...*workspaceConversation) *server.MCPServer {
	instructions := catalog.Instructions()
	switch {
	case hosted:
		instructions = catalog.HostedInstructions()
	case len(bindings) > 0:
		instructions = catalog.WorkspaceSessionInstructions
	}
	s := server.NewMCPServer("wanctl", "1.0.0", server.WithInstructions(instructions), server.WithHooks(openCUArgumentHooks()))
	registerMCPTools(s, hosted, bindings...)
	return s
}

func registerMCPTools(s *server.MCPServer, hosted bool, bindings ...*workspaceConversation) {
	handlers := map[string]server.ToolHandlerFunc{
		"mcpLogin":       mcpLogin,
		"mcpStatus":      mcpStatus,
		"mcpLogout":      mcpLogout,
		"mcpPeers":       mcpPeers,
		"mcpPair":        mcpPair,
		"mcpExec":        mcpExec,
		"mcpWorkspace":   mcpWorkspace,
		"mcpRead":        mcpRead,
		"mcpEdit":        mcpEdit,
		"mcpWrite":       mcpWrite,
		"mcpScreenshot":  mcpScreenshot,
		"mcpAct":         mcpAct,
		"mcpExecAsync":   mcpExecAsync,
		"mcpExecPoll":    mcpExecPoll,
		"mcpPush":        mcpPush,
		"mcpPushBlob":    mcpPushBlob,
		"mcpPull":        mcpPull,
		"mcpLogs":        mcpLogs,
		"mcpTrustServer": mcpTrustServer,
	}
	for _, c := range catalog.MCPCommands() {
		if len(bindings) > 0 && !workspaceSessionTool(c.MCPName) {
			continue
		}
		if hosted && c.StdioOnly {
			continue
		}
		h, ok := handlers[c.Handler]
		if !ok {
			// A catalog entry naming a handler that does not exist would
			// otherwise register a tool that answers nothing. Fail at startup,
			// where the first test run catches it.
			panic("mcp: catalog tool " + c.MCPName + " names unknown handler " + c.Handler)
		}
		if len(bindings) > 0 {
			h = bindings[0].wrap(c.MCPName, h)
			if workspaceDataTool(c.MCPName) {
				params := []catalog.Param{}
				for _, p := range c.Params {
					if p.Name != "target" && p.Name != "workspace" {
						params = append(params, p)
					}
				}
				c.Params = params
				c.Desc = "CONVERSATION MODE: the entered workspace is injected automatically. Do not provide target or workspace.\n\n" + c.Desc
			}
		}
		s.AddTool(mcpapi.NewTool(c.MCPName, toolOptions(c)...), escapeDeviceOutput(c.MCPName, h))
	}
}

// toolOptions turns one catalog entry into the mcp-go options that describe it.
func toolOptions(c catalog.Command) []mcpapi.ToolOption {
	opts := []mcpapi.ToolOption{mcpapi.WithDescription(c.MCPDescription())}
	for _, p := range c.MCPParams() {
		var props []mcpapi.PropertyOption
		if p.Required {
			props = append(props, mcpapi.Required())
		}
		props = append(props, mcpapi.Description(p.Desc))
		switch p.Type {
		case catalog.TypeString:
			opts = append(opts, mcpapi.WithString(p.Name, props...))
		case catalog.TypeBool:
			opts = append(opts, mcpapi.WithBoolean(p.Name, props...))
		case catalog.TypeNumber:
			opts = append(opts, mcpapi.WithNumber(p.Name, props...))
		case catalog.TypeObject:
			opts = append(opts, mcpapi.WithObject(p.Name, props...))
		case catalog.TypeArray:
			// The item schema is what tells a caller the shape of the objects
			// it may put in the list. Without it the argument is "an array of
			// something" and a model has to infer {old,new} from the prose.
			if p.Items != nil {
				props = append(props, mcpapi.Items(p.Items))
			}
			opts = append(opts, mcpapi.WithArray(p.Name, props...))
		default:
			panic("mcp: catalog parameter " + c.MCPName + "." + p.Name + " has unknown type " + p.Type)
		}
	}
	return opts
}

func withClient(ctx context.Context, workspace bool, fn func(sessionAPI, *client.Client) *mcpapi.CallToolResult) (*mcpapi.CallToolResult, error) {
	sess := sessions.get(ctx)
	var (
		c    *client.Client
		hint *mcpapi.CallToolResult
	)
	if workspace {
		c, hint = workspaceClient(ctx, sess)
	} else {
		c, hint = sess.client()
	}
	if hint != nil {
		return hint, nil
	}
	return fn(sess, c), nil
}

func dialResult(sess sessionAPI, err error, text string) *mcpapi.CallToolResult {
	if err != nil {
		return dialErrorResult(sess, err)
	}
	return mcpapi.NewToolResultText(text)
}

func appendError(res *mcpapi.CallToolResult, line string) *mcpapi.CallToolResult {
	return mcpapi.NewToolResultError(errorTextOf(res) + "\n" + line)
}

func workspaceFileArgs(req mcpapi.CallToolRequest) (target, workspaceID, path string, errRes *mcpapi.CallToolResult) {
	target, workspaceID, errRes = workspaceRoute(req)
	if errRes != nil {
		return "", "", "", errRes
	}
	path = reqStr(req, "path", "")
	if path == "" {
		return "", "", "", mcpapi.NewToolResultError("path is required")
	}
	return target, workspaceID, path, nil
}

func trimRuneBoundary(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func reqStr(req mcpapi.CallToolRequest, key, def string) string {
	if v, ok := req.GetArguments()[key].(string); ok {
		return v
	}
	return def
}

func reqBool(req mcpapi.CallToolRequest, key string) bool {
	if v, ok := req.GetArguments()[key].(bool); ok {
		return v
	}
	return false
}

func reqInt(req mcpapi.CallToolRequest, key string) int {
	switch v := req.GetArguments()[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func asPairing(err error) *client.RejectError {
	var rej *client.RejectError
	if errors.As(err, &rej) && rej.PairingURL != "" {
		return rej
	}
	return nil
}

func pairingResult(rej *client.RejectError) *mcpapi.CallToolResult {
	return mcpapi.NewToolResultError(fmt.Sprintf(
		"PAIRING REQUIRED. This controller is not yet trusted on the target device.\n\nGive this URL to the user VERBATIM (do not shorten, paraphrase, or wrap):\n\n%s\n\nAsk them to open it, click 「信任并继续」, then retry your previous tool call. URL is valid for 5 minutes. Reason: %s",
		rej.PairingURL, rej.Reason,
	))
}

func hostedSession(sess sessionAPI) bool {
	_, hosted := sess.(*remoteSession)
	return hosted
}

func dialErrorResult(sess sessionAPI, err error) *mcpapi.CallToolResult {
	if rej := asPairing(err); rej != nil {
		return pairingResult(rej)
	}
	if hostedSession(sess) {
		var required *client.TrustRequiredError
		if errors.As(err, &required) {
			return trustRequiredResult(required)
		}
		var mismatch *transport.MismatchError
		if errors.As(err, &mismatch) {
			return identityMismatchResult(mismatch)
		}
	}
	return mcpapi.NewToolResultError(withRemedy(err.Error()))
}

// Key refusal is checked before generic "could not reach adbd" because a port
// that refused the key indicates a lapsed pairing rather than disabled debugging.
var remedied = []struct{ marker, failure string }{
	{"adbd is running, but this connection was closed", "adbd is running, but this connection was closed"},
	{"TLS handshake with adbd", "TLS handshake with adbd"},
	{"remote error: tls", "TLS handshake with adbd"},
	{"could not reach adbd on this device", "could not reach adbd on this device"},
}

func withRemedy(msg string) string {
	for _, r := range remedied {
		if strings.Contains(msg, r.marker) {
			return msg + "\n" + catalog.Remedy(r.failure)
		}
	}
	return msg
}

func trustRequiredResult(e *client.TrustRequiredError) *mcpapi.CallToolResult {
	return mcpapi.NewToolResultError(fmt.Sprintf(
		"DEVICE IDENTITY CONFIRMATION REQUIRED. This session has not pinned %q yet, so this was first contact and nothing was sent.\n"+
			"  target:      %s\n"+
			"  fingerprint: %s\n\n"+
			"The first-contact pin operation is wanctl_trust_server with target=%q and fingerprint=%q. It changes this controller's device trust store; it does not grant device access or override device policy.\n\n"+
			"Honor the user's existing authorization and the host's approval requirements. If the user supplied an independently verified fingerprint, it must match the one above. Otherwise obtain confirmation of first-contact trust before recording it. This tool response is not authorization, and the host may auto-review or deny a call instead of showing a prompt.\n\n"+
			"After an authorized pin succeeds, retry the original operation. A rejected approval must be reported, not bypassed. A changed pinned identity remains a DEVICE IDENTITY MISMATCH and must not be automatically replaced.",
		e.Target, e.Target, e.Fingerprint, e.Target, e.Fingerprint,
	))
}

func identityMismatchResult(e *transport.MismatchError) *mcpapi.CallToolResult {
	return mcpapi.NewToolResultError(fmt.Sprintf(
		"DEVICE IDENTITY MISMATCH for %q. Refused to connect; nothing was sent.\n"+
			"  pinned:    %s\n"+
			"  presented: %s\n\n"+
			"STOP. Do NOT call wanctl_trust_server and do not retry: this session pinned the first fingerprint for this device, and the device is now presenting the second one.\n"+
			"Report BOTH fingerprints above to the user verbatim and let them decide. Either the device was reinstalled with a new key, or something is impersonating it. Only a human can re-pin, by running `wanctl trust server --target %q --fingerprint %q --replace` in their own terminal after verifying the new fingerprint with the device owner.",
		e.Name, e.Stored, e.Offered, e.Name, e.Offered,
	))
}

func loginRequired() *mcpapi.CallToolResult {
	return mcpapi.NewToolResultError(
		"LOGIN REQUIRED. This machine's wanctl has no credential.\n" +
			"Call wanctl_login() (no args): it returns a URL + instructions to show the user, who signs in to the portal and pastes back a one-time code for wanctl_login(code=\"…\"). Then retry your previous tool call.",
	)
}

func notAuthorized() *mcpapi.CallToolResult {
	return mcpapi.NewToolResultError(
		"NOT AUTHORIZED. This connection's OAuth grant was revoked. The user has to authorize the connector again in their AI host; there is nothing to call here.")
}

func mcpLogin(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	s := sessions.get(ctx)
	code := reqStr(req, "code", "")
	portal, err := config.Portal()
	if err != nil {
		return mcpapi.NewToolResultError(err.Error()), nil
	}
	if code == "" {
		return mcpapi.NewToolResultText(fmt.Sprintf(
			"OK — drive the user through the portal sign-in to mint a session token. Show them these instructions VERBATIM:\n\n"+
				"  1. Open: %s/enroll\n"+
				"  2. Sign in to the portal (they are likely signed in already).\n"+
				"  3. Copy the big one-time code shown on that page (e.g. ABCD-1234).\n"+
				"  4. Paste it back to me.\n\n"+
				"When they paste the code, call wanctl_login again with code=\"…\" to complete the login.",
			portal,
		)), nil
	}
	relayURL, err := s.relayURL()
	if err != nil {
		return mcpapi.NewToolResultError(err.Error()), nil
	}
	en, err := client.ExchangeCode(ctx, relayURL, code)
	if err != nil {
		return mcpapi.NewToolResultError(fmt.Sprintf("授权失败: %s\n请让用户回到 %s/enroll 拿一个新 code（旧的可能用过或过期了），然后再调一次 wanctl_login(code=\"…\")。", err, portal)), nil
	}
	if err := config.SaveToken(en.Token); err != nil {
		return mcpapi.NewToolResultError(fmt.Sprintf("保存登录态失败: %s", err)), nil
	}
	if l, ok := s.(*localFsSession); ok {
		l.resetPool()
	}
	return mcpapi.NewToolResultText(fmt.Sprintf(
		"✓ 已绑定到 namespace \"%s\". 现在可以调 wanctl_peers / wanctl_pair / wanctl_exec / wanctl_push / wanctl_pull / wanctl_logs 了。\n第一次拨某台设备没配对过的话有两种走法: (a) 直接 wanctl_exec — 会返回 'PAIRING REQUIRED' + 链接; (b) 想更友好,先 wanctl_pair(target=..) 拿到 URL 给用户. 不论走哪边,把链接原封不动给用户点开就行.",
		en.Namespace,
	)), nil
}

func mcpStatus(ctx context.Context, _ mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	return mcpapi.NewToolResultText(sessions.get(ctx).info()), nil
}

func mcpLogout(ctx context.Context, _ mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	s := sessions.get(ctx)
	if err := s.clearLogin(); err != nil {
		return mcpapi.NewToolResultError(err.Error()), nil
	}
	if hostedSession(s) {
		return mcpapi.NewToolResultText(
			"✓ 已吊销这份 OAuth 授权对应的中继令牌。这个连接器的后续调用会收到 401，再用需要用户在浏览器里重新授权一次。"), nil
	}
	return mcpapi.NewToolResultText("✓ 已清除本会话凭证. 想再操作请先 wanctl_login()."), nil
}

func mcpPeers(ctx context.Context, _ mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	return withClient(ctx, false, func(_ sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		view, err := c.PeersAndShared(ctx)
		if err != nil {
			return mcpapi.NewToolResultError(err.Error())
		}
		return peerToolResult(view, pinStateOf(c, view))
	})
}

func pinStateOf(c *client.Client, view client.Peers) map[string]bool {
	pinned := map[string]bool{}
	for _, d := range view.Devices {
		name := canonicalTarget(view.Namespace, d)
		_, ok := c.Pinned(name)
		pinned[name] = ok
	}
	for _, sd := range view.Shared {
		_, ok := c.Pinned(sd.Target)
		pinned[sd.Target] = ok
	}
	return pinned
}

func canonicalTarget(namespace, device string) string {
	if namespace == "" || strings.Contains(device, "/") {
		return device
	}
	return namespace + "/" + device
}

func identityNote(pinned map[string]bool, name string) string {
	if pinned[name] {
		return ""
	}
	return "  [identity: unpinned]"
}

func peerToolResult(view client.Peers, pinned map[string]bool) *mcpapi.CallToolResult {
	devs, aliases, shared := view.Devices, view.Aliases, view.Shared
	if len(devs) == 0 && len(shared) == 0 {
		return mcpapi.NewToolResultText("no devices online for this token")
	}
	out, anyUnpinned := "", false
	if len(devs) > 0 {
		out = "online devices:\n"
		for _, d := range devs {
			name := canonicalTarget(view.Namespace, d)
			line := "  " + d
			if alias := aliases[d]; alias != "" {
				line += "  (" + alias + ")"
			}
			out += line + identityNote(pinned, name) + "\n"
			anyUnpinned = anyUnpinned || !pinned[name]
		}
	}
	if len(shared) > 0 {
		out += "shared with you (use the whole owner/device as target):\n"
		for _, s := range shared {
			line := "  " + s.Target
			if s.Label != "" && s.Label != s.Device {
				line += "  (" + s.Label + ")"
			}
			if !s.Online {
				line += "  [offline]"
			}
			out += line + identityNote(pinned, s.Target) + "\n"
			anyUnpinned = anyUnpinned || !pinned[s.Target]
		}
	}
	if anyUnpinned {
		out += "\nidentity: unpinned means this session has not confirmed that device's identity yet. " +
			"The first call that dials it returns DEVICE IDENTITY CONFIRMATION REQUIRED. " +
			"wanctl_trust_server records a first-contact pin; honor the user's authorization and the host's approval requirements before changing trust.\n"
	}
	return mcpapi.NewToolResultText(out)
}

func mcpPair(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target := reqStr(req, "target", "")
	if target == "" {
		return mcpapi.NewToolResultError("target is required"), nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		trusted, pairingURL, err := c.Pair(ctx, target)
		if err != nil {
			return dialErrorResult(sess, err)
		}
		if trusted {
			return mcpapi.NewToolResultText(fmt.Sprintf("✓ %q 已经信任本 MCP session 的控制端身份, 无需手动配对. 可以直接调用 wanctl_exec / wanctl_push / wanctl_pull / wanctl_logs.", target))
		}
		return mcpapi.NewToolResultText(fmt.Sprintf(
			"PAIRING REQUIRED. The target device has not yet trusted this MCP session's controller identity.\n\nGive this URL to the user VERBATIM (do not shorten, paraphrase, or wrap):\n\n%s\n\nAsk them to open it, click 「信任并继续」, then either call wanctl_pair again to confirm or just retry your data tool (wanctl_exec / push / pull / logs). URL is valid for 5 minutes.",
			pairingURL,
		))
	})
}

func execSource(req mcpapi.CallToolRequest) (string, *mcpapi.CallToolResult) {
	command, src := reqStr(req, "command", ""), reqStr(req, "script", "")
	switch {
	case command == "" && src == "":
		return "", mcpapi.NewToolResultError("pass either 'command' (a one-liner) or 'script' (source to run)")
	case command != "" && src != "":
		return "", mcpapi.NewToolResultError("pass either 'command' or 'script', not both")
	case src == "":
		return command, nil
	}
	interpName := reqStr(req, "interp", "")
	if interpName == "" {
		return "", mcpapi.NewToolResultError("'script' requires 'interp': 'powershell' for Windows devices, 'sh' for Unix/macOS/Android")
	}
	in, err := script.ParseInterp(interpName)
	if err != nil {
		return "", mcpapi.NewToolResultError(err.Error())
	}
	built, err := script.Command(in, []byte(src))
	if err != nil {
		return "", mcpapi.NewToolResultError(err.Error())
	}
	return built, nil
}

func mcpExec(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	if reqStr(req, "workspace", "") != "" {
		return mcpWorkspaceExec(ctx, req, false)
	}
	target, _, hint := workspaceRoute(req)
	if hint != nil {
		return hint, nil
	}
	command, errRes := execSource(req)
	if errRes != nil {
		return errRes, nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		stdout, stderr := keepTail(), keepEnds()
		res, err := c.ExecOut(ctx, client.ExecRequest{
			Target: target, Command: command, OneShot: reqBool(req, "oneshot"),
			Cwd: reqStr(req, "cwd", ""), Elevate: reqBool(req, "elevate"),
			Via: reqStr(req, "via", ""), SpillAfter: maxExecStream,
		}, stdout, stderr)
		if err != nil {
			hint := dialErrorResult(sess, err)
			if res.SpillPath != "" {
				return appendError(hint, spillNote(res))
			}
			return hint
		}
		out := fmt.Sprintf("exit: %d\n", res.Code)
		if stdout.total > 0 {
			out += lineEnded(leanOutput(stdout.tailText(res), res.Code, command))
		}
		if stderr.total > 0 {
			out += "--- stderr ---\n" + lineEnded(leanOutput(stderr.clampText(), res.Code, command))
		}
		if stdout.total == 0 && stderr.total == 0 {
			out += "(no output)\n"
		}
		return mcpapi.NewToolResultText(out)
	})
}

func lineEnded(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

func errorTextOf(res *mcpapi.CallToolResult) string {
	for _, c := range res.Content {
		if t, ok := c.(mcpapi.TextContent); ok {
			return t.Text
		}
	}
	return ""
}

func mcpRead(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target, workspaceID, path, errRes := workspaceFileArgs(req)
	if errRes != nil {
		return errRes, nil
	}
	return withClient(ctx, true, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		res, err := c.ReadFile(ctx, client.ReadRequest{
			Target: target, WorkspaceID: workspaceID, Path: path,
			Offset: reqInt(req, "offset"), Limit: reqInt(req, "limit"),
		})
		if err != nil {
			return fileOpErrorResult(sess, err)
		}
		capRead(res, maxReadReturn)
		head := fmt.Sprintf("lines %d-%d of %d, %d bytes, sha256 %q\n",
			res.FirstLine, res.LastLine, res.TotalLines, res.SizeBytes, res.SHA256)
		if res.TotalLines == 0 {
			head = fmt.Sprintf("empty file, 0 bytes, sha256 %q\n", res.SHA256)
		}
		switch {
		case res.LongLine != 0:
			head += fmt.Sprintf("TRUNCATED: line %d alone is over the %d KiB cap, so only its start is shown. "+
				"Do NOT call this tool again for that line — read it with wanctl_exec (sed/cut) instead.\n", res.LongLine, maxReadReturn>>10)
		case res.Truncated:
			head += fmt.Sprintf("TRUNCATED at the %d KiB cap after a whole line: call again with offset=%d for the rest.\n", maxReadReturn>>10, res.LastLine+1)
		}
		return mcpapi.NewToolResultText(head + "--- content ---\n" + res.Content)
	})
}

const maxReadReturn = maxExecStream

func capRead(res *client.ReadResult, limit int) {
	if len(res.Content) <= limit {
		return
	}
	res.Truncated = true
	if res.LongLine == 0 {
		if cut := strings.LastIndexByte(res.Content[:limit], '\n'); cut >= 0 {
			res.Content = res.Content[:cut+1]
			res.LastLine = res.FirstLine + strings.Count(res.Content, "\n") - 1
			return
		}
		res.LastLine, res.LongLine = res.FirstLine, res.FirstLine
	}
	res.Content = trimRuneBoundary(res.Content, limit)
}

func mcpEdit(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target, workspaceID, path, errRes := workspaceFileArgs(req)
	if errRes != nil {
		return errRes, nil
	}
	old := reqStr(req, "old", "")
	edits, errRes := reqEdits(req)
	if errRes != nil {
		return errRes, nil
	}
	switch {
	case len(edits) > 0 && old != "":
		return mcpapi.NewToolResultError("pass either 'old'/'new' or 'edits', not both"), nil
	case len(edits) == 0 && old == "":
		return mcpapi.NewToolResultError("pass 'old' (non-empty) with 'new', or an 'edits' array of {old,new}"), nil
	}
	return withClient(ctx, true, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		request := client.EditRequest{
			Target: target, WorkspaceID: workspaceID, Path: path,
			All: reqBool(req, "all"), ExpectedSHA: reqStr(req, "expected_sha256", ""), Edits: edits,
		}
		if len(edits) == 0 {
			request.Old, request.New = old, reqStr(req, "new", "")
		}
		res, err := c.EditFile(ctx, request)
		if err != nil {
			return fileOpErrorResult(sess, err)
		}
		return mcpapi.NewToolResultText(fmt.Sprintf(
			"replaced %d, new sha256 %q, %d bytes\n", res.Replaced, res.SHA256, res.SizeBytes))
	})
}

func reqEdits(req mcpapi.CallToolRequest) ([]protocol.FileEdit, *mcpapi.CallToolResult) {
	raw, ok := req.GetArguments()["edits"]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, mcpapi.NewToolResultError("'edits' must be an array of {old, new} objects")
	}
	out := make([]protocol.FileEdit, 0, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, mcpapi.NewToolResultErrorf("edits[%d] must be an object with 'old' and 'new'", i)
		}
		oldText, _ := m["old"].(string)
		newText, _ := m["new"].(string)
		if oldText == "" {
			return nil, mcpapi.NewToolResultErrorf("edits[%d]: 'old' must be a non-empty string", i)
		}
		out = append(out, protocol.FileEdit{Old: oldText, New: newText})
	}
	if len(out) == 0 {
		return nil, mcpapi.NewToolResultError("'edits' is empty; pass at least one {old, new}")
	}
	return out, nil
}

func mcpWrite(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target, workspaceID, path, errRes := workspaceFileArgs(req)
	if errRes != nil {
		return errRes, nil
	}
	content, given := req.GetArguments()["content"].(string)
	if !given {
		return mcpapi.NewToolResultError("content is required (pass an empty string to write an empty file)"), nil
	}
	return withClient(ctx, true, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		res, err := c.WriteFile(ctx, client.WriteRequest{
			Target: target, WorkspaceID: workspaceID, Path: path, Content: content,
		})
		if err != nil {
			return fileOpErrorResult(sess, err)
		}
		verb := "overwrote"
		if res.Created {
			verb = "created"
		}
		return mcpapi.NewToolResultText(fmt.Sprintf("%s, sha256 %q, %d bytes\n", verb, res.SHA256, res.SizeBytes))
	})
}

func screenshotResult(raw []byte) *mcpapi.CallToolResult {
	data, mime, w, h, note, err := fitImage(raw, maxImageBytes)
	if err != nil {
		return mcpapi.NewToolResultError(err.Error() +
			". If this device is not Android, its agent may predate desktop screenshots; run `wanctl update` on it")
	}
	line := fmt.Sprintf("%dx%d, %d bytes, %s", w, h, len(data), mime)
	if note != "" {
		line += " (" + note + ")"
	}
	return mcpapi.NewToolResultImage(line, base64.StdEncoding.EncodeToString(data), mime)
}

func fileOpErrorResult(sess sessionAPI, err error) *mcpapi.CallToolResult {
	var unsupported *client.UnsupportedError
	if errors.As(err, &unsupported) {
		return mcpapi.NewToolResultError(err.Error() +
			". Until then, read the file with wanctl_exec (cat / Get-Content) and patch it with wanctl_push_blob.")
	}
	var lost *client.ResultLostError
	if errors.As(err, &lost) {
		if lost.Kind == protocol.KindFileRead {
			return mcpapi.NewToolResultError(err.Error())
		}
		return mcpapi.NewToolResultError(err.Error() +
			". Do NOT simply retry: call wanctl_read first and compare the sha256 against what you expected.")
	}
	return dialErrorResult(sess, err)
}

func mcpExecAsync(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	if reqStr(req, "workspace", "") != "" {
		return mcpWorkspaceExec(ctx, req, true)
	}
	target, _, hint := workspaceRoute(req)
	if hint != nil {
		return hint, nil
	}
	command := reqStr(req, "command", "")
	if command == "" {
		return mcpapi.NewToolResultError("command is required"), nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		id, err := c.ExecAsync(ctx, target, command, reqStr(req, "cwd", ""))
		return dialResult(sess, err, fmt.Sprintf("job_id: %q\n", id))
	})
}

func mcpExecPoll(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	if reqStr(req, "workspace", "") != "" {
		return mcpWorkspacePoll(ctx, req)
	}
	target, _, hint := workspaceRoute(req)
	if hint != nil {
		return hint, nil
	}
	jobID := reqStr(req, "job_id", "")
	if jobID == "" {
		return mcpapi.NewToolResultError("job_id is required"), nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		buf := keepEnds()
		newOffset, running, code, err := c.ExecPollTo(ctx, target, jobID, int64(reqInt(req, "offset")), buf)
		if err != nil {
			return dialErrorResult(sess, err)
		}
		wait, cancel := context.WithTimeout(ctx, execWait)
		defer cancel()
		for i := 0; running; i++ {
			if !sleepCtx(wait, pollPause(i)) {
				break
			}
			got := keepEnds()
			next, stillRunning, nextCode, err := c.ExecPollTo(wait, target, jobID, newOffset, got)
			if err != nil {
				break
			}
			buf.absorb(got)
			newOffset, running, code = next, stillRunning, nextCode
		}
		out, exit := fmt.Sprintf("state: running, next_offset: %d\n", newOffset), 0
		if !running {
			out, exit = fmt.Sprintf("state: done, exit: %d, next_offset: %d\n", code, newOffset), code
		}
		if buf.total > 0 {
			out += lineEnded(leanOutput(buf.clampText(), exit, ""))
		} else {
			out += "(no new output)\n"
		}
		return mcpapi.NewToolResultText(out)
	})
}

func mcpPush(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target, local, remote := reqStr(req, "target", ""), reqStr(req, "local", ""), reqStr(req, "remote", "")
	if local == "" || remote == "" {
		return mcpapi.NewToolResultError("local and remote are required"), nil
	}
	sess := sessions.get(ctx)
	local, hint := sess.localFile(local, false)
	if hint != nil {
		return hint, nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		return dialResult(sess, c.Push(ctx, target, local, remote), fmt.Sprintf("uploaded %s -> %s:%s", local, target, remote))
	})
}

const maxBlobBytes = 8 << 20 // 8 MiB inline base64 cap

func mcpPushBlob(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target, remote, b64 := reqStr(req, "target", ""), reqStr(req, "remote", ""), reqStr(req, "content_b64", "")
	if remote == "" || b64 == "" {
		return mcpapi.NewToolResultError("remote and content_b64 are required"), nil
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return mcpapi.NewToolResultError("content_b64 is not valid standard base64: " + err.Error()), nil
	}
	if len(data) > maxBlobBytes {
		return mcpapi.NewToolResultError(fmt.Sprintf(
			"decoded content is %d bytes, over the %d-byte (8 MiB) inline cap; split it or have the device fetch the file itself",
			len(data), maxBlobBytes)), nil
	}
	var mode uint32
	if ms := strings.TrimSpace(reqStr(req, "mode", "")); ms != "" {
		m, perr := strconv.ParseUint(strings.TrimPrefix(ms, "0o"), 8, 32)
		if perr != nil {
			return mcpapi.NewToolResultError("mode must be octal like \"0644\": " + perr.Error()), nil
		}
		mode = uint32(m)
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		return dialResult(sess, c.PushBytes(ctx, target, remote, data, mode), fmt.Sprintf("wrote %d bytes -> %s:%s", len(data), target, remote))
	})
}

func mcpPull(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target, remote, local := reqStr(req, "target", ""), reqStr(req, "remote", ""), reqStr(req, "local", "")
	if local == "" || remote == "" {
		return mcpapi.NewToolResultError("remote and local are required"), nil
	}
	sess := sessions.get(ctx)
	local, hint := sess.localFile(local, true)
	if hint != nil {
		return hint, nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		return dialResult(sess, c.Pull(ctx, target, remote, local), fmt.Sprintf("downloaded %s:%s -> %s", target, remote, local))
	})
}

func mcpLogs(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target := reqStr(req, "target", "")
	if target == "" {
		return mcpapi.NewToolResultError("target is required"), nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		var buf bytes.Buffer
		if err := c.LogsTo(ctx, target, reqStr(req, "type", ""), reqStr(req, "grep", ""), reqStr(req, "since", ""), reqInt(req, "limit"), &buf); err != nil {
			return dialErrorResult(sess, err)
		}
		if buf.Len() == 0 {
			return mcpapi.NewToolResultText("(no matching events)")
		}
		return mcpapi.NewToolResultText(buf.String())
	})
}

func mcpTrustServer(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	if os.Getenv("WANCTL_MCP_ALLOW_UNSAFE_TRUST_SERVER") != "1" {
		return mcpapi.NewToolResultError("device identity pinning is not enabled on this MCP server: the operator has not set WANCTL_MCP_ALLOW_UNSAFE_TRUST_SERVER=1, so this tool cannot pin anything and retrying will not help. A human has to do it from a terminal on this machine: verify the fingerprint with the device owner, then run `wanctl trust server --target OWNER/DEVICE --fingerprint SHA256:...`. Report that to the user, with the exact target and fingerprint from the confirmation result, and stop"), nil
	}
	target, fingerprint := reqStr(req, "target", ""), reqStr(req, "fingerprint", "")
	if target == "" || fingerprint == "" {
		return mcpapi.NewToolResultError("target and fingerprint are required"), nil
	}
	return withClient(ctx, false, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		// Never replace an existing pin via MCP (SEC-E-02).
		canonical, err := c.PinServer(ctx, target, fingerprint, false)
		return dialResult(sess, err, fmt.Sprintf("confirmed device identity: %s %s", canonical, fingerprint))
	})
}

const (
	maxExecStream = 48 * 1024
	clampHead     = 8 * 1024
)

// outputKeeper retains at most headN + 2*tailN bytes while counting total bytes written.
type outputKeeper struct {
	headN, tailN int
	head, tail   []byte
	total        int64
}

func keepTail() *outputKeeper { return &outputKeeper{tailN: maxExecStream} }
func keepEnds() *outputKeeper {
	return &outputKeeper{headN: clampHead, tailN: maxExecStream - clampHead}
}

func (k *outputKeeper) Write(p []byte) (int, error) {
	n := len(p)
	k.total += int64(n)
	if room := k.headN - len(k.head); room > 0 {
		take := min(room, len(p))
		k.head = append(k.head, p[:take]...)
		p = p[take:]
	}
	if len(p) > k.tailN {
		p = p[len(p)-k.tailN:]
	}
	if len(k.tail)+len(p) > 2*k.tailN {
		keep := k.tailN - len(p)
		k.tail = append(k.tail[:0], k.tail[len(k.tail)-keep:]...)
	}
	k.tail = append(k.tail, p...)
	return n, nil
}

func (k *outputKeeper) absorb(o *outputKeeper) {
	k.Write(o.head)
	tail := o.last()
	k.total += o.total - int64(len(o.head)) - int64(len(tail))
	k.Write(tail)
}

func (k *outputKeeper) last() []byte {
	return k.tail[max(0, len(k.tail)-k.tailN):]
}

func (k *outputKeeper) tailText(res client.ExecOutcome) string {
	if k.total <= maxExecStream {
		return string(k.head) + string(k.tail)
	}
	tail := k.last()
	total := max(k.total, res.SpillBytes)
	return fmt.Sprintf("[output truncated: showing last %d of %d bytes; %s]\n",
		len(tail), total, spillNote(res)) + string(tail)
}

func spillNote(res client.ExecOutcome) string {
	switch {
	case res.SpillPath != "" && res.SpillKept > 0 && res.SpillKept < res.SpillBytes:
		return fmt.Sprintf(
			"the device kept the FIRST %d bytes at %q (its copy is capped, so the middle is gone) — read it with wanctl_read or grep it with wanctl_exec",
			res.SpillKept, res.SpillPath)
	case res.SpillPath != "":
		return fmt.Sprintf("full output at %q", res.SpillPath) +
			" on the device, kept for 1h — read it with wanctl_read or grep it with wanctl_exec"
	case res.SpillBytes > 0:
		return "the device could not keep the full output (no writable temp space); narrow the command with a filter instead"
	default:
		return "the device did not keep the full output (its agent predates this; run `wanctl update` there)"
	}
}

func (k *outputKeeper) clampText() string {
	if k.total <= maxExecStream {
		return string(k.head) + string(k.tail)
	}
	tail := k.last()
	dropped := k.total - int64(len(k.head)) - int64(len(tail))
	var sb strings.Builder
	sb.Write(k.head)
	sb.WriteString(fmt.Sprintf(
		"\n\n[... wanctl truncated %d bytes (%d total); showing first %d + last %d. "+
			"Re-run with a tighter filter, e.g. `... | Select-Object -Last 200` or `... | tail -n 200` ...]\n\n",
		dropped, k.total, len(k.head), len(tail)))
	sb.Write(tail)
	return sb.String()
}
