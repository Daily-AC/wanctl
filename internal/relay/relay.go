// Package relay is the public WebSocket broker. It authenticates endpoints by
// token, keeps an in-memory registry of online devices, and byte-pipes a
// controller's session to the matching agent. It never terminates or inspects
// the end-to-end TLS that flows through it.
package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"wanctl/internal/admission"
	"wanctl/internal/httpstream"
	"wanctl/internal/limits"
	"wanctl/internal/notify"
	"wanctl/internal/serverlog"
	"wanctl/internal/sessionauth"
	"wanctl/internal/wsconn"

	"github.com/coder/websocket"
)

type agentConn struct {
	device     string
	name       string
	ns         string
	inst       string
	ctrl       io.Writer
	delegation bool
	scopedExec bool       // understands sessionauth.Open.ExecOnly; see agentServes
	mu         sync.Mutex // serialize control writes
	kick       func()     // closes the control channel (an account being disabled)
}

func (a *agentConn) send(v any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return json.NewEncoder(a.ctrl).Encode(v)
}

type pendingSession struct {
	agentSide chan io.ReadWriteCloser
	done      chan struct{}
	ownerNS   string
}

// Grant is a live cross-namespace share.
type Grant struct {
	// Manage adds the device's control plane -- approvals, rules, mode -- to
	// the grantee's sessions. It is the only thing a share can vary, and it is
	// off unless the owner turned it on.
	Manage bool
}

// ACLChecker reports a live cross-namespace grant, if there is one.
type ACLChecker interface {
	ACLGrant(callerNS, targetNS, device string) (Grant, bool)
}

// Auditor records relay-side metadata events (nil = no audit).
type Auditor interface {
	Audit(namespace, device, event string)
}

type webhookSender interface {
	Send(context.Context, notify.Destination, notify.Event) (notify.Result, error)
}

// Relay is the broker.
type Relay struct {
	ts              TokenStore
	acl             ACLChecker
	audit           Auditor
	admin           AdminStore
	aliases         DeviceAliasStore
	notifyStore     NotifyStore
	notifySend      webhookSender
	docs            DocsStore
	mcpHandler      http.Handler // optional: HTTP/Streamable MCP at /mcp
	forgetPin       func(namespace, device string)
	webfetchHandler http.Handler // optional: GET adapter for delegated controllers
	adminSecret     string
	latestStable    string // verified distribution version, fixed when Handler is built
	portalNS        string
	logs            *serverlog.Buffer

	versionWriteInterval time.Duration // zero uses the production minimum
	versionsMu           sync.Mutex
	versions             map[string]*deviceVersionState
	registrationMu       sync.Mutex
	mu                   sync.Mutex
	agents               map[string]*agentConn      // key "ns/device" (WebSocket transport)
	pending              map[string]*pendingSession // key session id (WebSocket transport)

	hmu      sync.Mutex
	hagents  map[string]*httpAgent   // key "ns/device" (HTTP transport)
	hsess    map[string]*httpSession // key session id (HTTP transport)
	resident *residency              // tunnel bytes held by every HTTP session
	// maxSessions is httpSessionsTotal, a field so a test can reach it
	// without opening thousands of sessions.
	maxSessions int
	reaperOnce  sync.Once
	leaseMu     sync.Mutex
	leases      map[string]*accessLease

	enrollMu    sync.Mutex
	enrollCodes map[string]*enrollCode // one-time device-enrollment codes

	// MCP OAuth. mcpSeed is the same secret the MCP handler runs on, which is
	// what lets an access token sealed here be opened there with no lookup.
	// Requests and codes are short-lived and stay in memory; clients and
	// refresh tokens are durable and live in oauthStore.
	mcpSeed       []byte
	oauthStore    OAuthStore
	oauthMu       sync.Mutex
	oauthRequests map[string]*oauthAuthzRequest
	oauthCodes    map[string]*oauthCode
	// oauthRegistrations is each client address's budget for /oauth/register.
	oauthRegistrations registrationBudget

	notifyDedupeMu sync.Mutex
	notifyDedupe   map[notifyDedupeKey]time.Time
	clock          httpstream.Clock
}

// New constructs a Relay backed by the given TokenStore.
func New(ts TokenStore) *Relay {
	return &Relay{
		ts:           ts,
		agents:       map[string]*agentConn{},
		pending:      map[string]*pendingSession{},
		hagents:      map[string]*httpAgent{},
		hsess:        map[string]*httpSession{},
		resident:     newResidency(),
		maxSessions:  httpSessionsTotal,
		enrollCodes:  map[string]*enrollCode{},
		notifyDedupe: map[notifyDedupeKey]time.Time{},
		notifySend:   notify.NewSender(notify.Options{}),
		clock:        httpstream.RealClock{},
	}
}

// SetClock injects a deterministic clock seam for simulation and hermetic
// testing. A nil clock restores the real wall clock.
func (r *Relay) SetClock(clk httpstream.Clock) {
	if clk == nil {
		clk = httpstream.RealClock{}
	}
	r.clock = clk
}

func (r *Relay) now() time.Time {
	if r.clock == nil {
		return time.Now()
	}
	return r.clock.Now()
}

func (r *Relay) after(d time.Duration) <-chan time.Time {
	if r.clock == nil {
		return time.After(d)
	}
	return r.clock.After(d)
}

func (r *Relay) newSideQueue() *sideQueue {
	q := newSideQueue()
	q.after = r.after
	return q
}

// Handler returns the relay's HTTP mux.
func (r *Relay) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/resolve", r.handleResolve)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("/agent", r.handleAgent)
	mux.HandleFunc("/agent/notify-policy", r.handleAgentNotifyPolicy)
	mux.HandleFunc("/agent/events", r.handleAgentEvent)
	mux.HandleFunc("/agent/delegation-check", r.handleAgentDelegationCheck)
	mux.HandleFunc("/agent/workspace-check", r.handleAgentWorkspaceCheck)
	mux.HandleFunc("/dial", r.handleDial)
	mux.HandleFunc("/session/", r.handleSession)
	mux.HandleFunc("/peers", r.handlePeers)
	// HTTP transport (proxy-agnostic; no WebSocket upgrade required).
	mux.HandleFunc("/h/poll", r.handleHPoll)
	mux.HandleFunc("/h/dial", r.handleHDial)
	mux.HandleFunc("/h/peers", r.handleHPeers)
	mux.HandleFunc("/h/up", r.handleHUp)
	mux.HandleFunc("/h/down", r.handleHDown)
	mux.HandleFunc("/h/close", r.handleHClose)
	mux.HandleFunc("/h/deregister", r.handleHDeregister)
	mux.HandleFunc("/enroll/exchange", r.handleEnrollExchange)
	r.registerDocs(mux)
	r.registerAdmin(mux)
	r.registerAccess(mux)
	r.registerContact(mux)
	r.registerUser(mux)
	r.registerDist(mux)
	r.registerOAuth(mux)
	if r.mcpHandler != nil {
		// /mcp is the canonical URL an AI host registers:
		// https://<relay>/mcp. /wanctl-mcp is an alias kept for deployments
		// whose edge proxy has already claimed the /mcp prefix — thunderbox's
		// edge nginx is one, routing any path under /mcp to its own gateway
		// and answering 401 Bearer Token required before the relay sees the
		// request. Both prefixes reach the same handler and therefore the
		// same sessions; a session opened on one can be resumed on the other.
		mux.Handle("/mcp", r.mcpHandler)
		mux.Handle("/mcp/", r.mcpHandler)
		mux.Handle("/wanctl-mcp", r.mcpHandler)
		mux.Handle("/wanctl-mcp/", r.mcpHandler)
	}
	if r.webfetchHandler != nil {
		mux.Handle("/webfetch", r.webfetchHandler)
		mux.Handle("/webfetch/", r.webfetchHandler)
	}
	return limitBodies(mux)
}

// limitBodies puts a size cap on every request body before a handler decodes
// it. The tunnel routes are exempt: WebSocket upgrades carry no body, and
// /h/up applies its own per-write cap (limits.RelayHTTPUploadBytes). A JSON
// decoder that hits the cap returns *http.MaxBytesError and the server closes
// the connection, so a handler that ignores the decode error still cannot be
// made to buffer more than the cap.
func limitBodies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Body != nil && req.Body != http.NoBody {
			if n := bodyCapFor(req.URL.Path); n > 0 {
				req.Body = http.MaxBytesReader(w, req.Body, n)
			}
			if strings.HasPrefix(req.URL.Path, "/admin/") {
				data, err := io.ReadAll(req.Body)
				if err != nil {
					http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
					return
				}
				if err := checkAdminJSONKeys(data); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				req.Body = io.NopCloser(bytes.NewReader(data))
			}
		}
		next.ServeHTTP(w, req)
	})
}

// checkAdminJSONKeys refuses an admin request body that has a non-ASCII object
// key, or two keys in one object that differ only in case. The portal puts the
// caller's namespace (or author) into these bodies next to fields the user
// chose, and encoding/json matches keys case-insensitively under Unicode
// folding with the last match winning, so either shape could let a user's key
// ("nameſpace", with U+017F) replace the one the portal set. Admin field names
// are all ASCII, so nothing legitimate is refused.
func checkAdminJSONKeys(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	// seen holds one key set per open object; arrays push nil.
	var seen []map[string]bool
	expectKey := func() bool { return len(seen) > 0 && seen[len(seen)-1] != nil }
	afterValue := true // true when the next string in an object is a key
	for {
		tok, err := dec.Token()
		if err == io.EOF && len(seen) == 0 {
			return nil
		}
		if err != nil {
			return errors.New("invalid JSON body")
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				seen = append(seen, map[string]bool{})
				afterValue = true
				continue
			case '[':
				seen = append(seen, nil)
			case '}', ']':
				seen = seen[:len(seen)-1]
			}
			afterValue = true
		case string:
			if expectKey() && afterValue {
				for i := 0; i < len(t); i++ {
					if t[i] >= utf8.RuneSelf {
						return fmt.Errorf("non-ASCII field name %q", t)
					}
				}
				k := strings.ToLower(t)
				if seen[len(seen)-1][k] {
					return fmt.Errorf("duplicate field %q", t)
				}
				seen[len(seen)-1][k] = true
				afterValue = false
				continue
			}
			afterValue = true
		default:
			afterValue = true
		}
	}
}

// bodyCapFor returns the body cap for a route, or 0 for routes that bound
// themselves. /h/close is one of those: a writer that knows the relay orders
// writes sends its last bytes with the close, up to a whole write of them, and
// the control-body cap cut those off.
func bodyCapFor(path string) int64 {
	switch {
	case path == "/h/up", path == "/h/close":
		return 0
	case strings.HasPrefix(path, "/mcp"), strings.HasPrefix(path, "/wanctl-mcp"):
		return limits.RelayMCPBodyBytes
	case strings.HasPrefix(path, "/docs/"), strings.HasPrefix(path, "/admin/docs/"):
		return limits.RelayDocsBodyBytes
	default:
		return limits.RelayControlBodyBytes
	}
}

// SetMCPHandler installs the HTTP/Streamable MCP handler the relay will expose
// at GET/POST /mcp, and at the /wanctl-mcp alias. Pass nil (or never call) to
// disable the endpoint.
func (r *Relay) SetMCPHandler(h http.Handler) { r.mcpHandler = h }

// SetPinForgetter installs the hook called when an owner unbinds a device, so
// an in-process trust store can forget the identity it pinned under that name.
// The hosted MCP server keeps its pins in memory, where nothing else can reach
// them; without this a reinstalled device stays unreachable from an AI until
// the relay restarts (ADR 0002). Pass nil to skip it.
func (r *Relay) SetPinForgetter(f func(namespace, device string)) { r.forgetPin = f }

// SetWebFetchHandler installs the optional delegated GET adapter.
func (r *Relay) SetWebFetchHandler(h http.Handler) { r.webfetchHandler = h }

// SetAdmin installs the admin store backing the /admin/* endpoints.
func (r *Relay) SetAdmin(a AdminStore) {
	r.admin = a
	if store, ok := a.(DeviceAliasStore); ok {
		r.aliases = store
	} else {
		r.aliases = nil
	}
	if store, ok := a.(NotifyStore); ok {
		r.notifyStore = store
	} else {
		r.notifyStore = nil
	}
}

// SetNotifySender replaces outbound delivery, primarily for deterministic tests.
func (r *Relay) SetNotifySender(sender webhookSender) { r.notifySend = sender }

// SetLogBuffer installs the process-local service log buffer.
func (r *Relay) SetLogBuffer(logs *serverlog.Buffer) { r.logs = logs }

func (r *Relay) auth(w http.ResponseWriter, req *http.Request) (ns string, ok bool) {
	token, ok := admission.Token(req)
	if !ok {
		return "", false
	}
	if restrictedToken(token) {
		return "", false
	}
	return r.ts.Resolve(token)
}

// SetACL installs an ACL checker for cross-namespace dials.
func (r *Relay) SetACL(c ACLChecker) { r.acl = c }

// SetAuditor installs a metadata audit sink.
func (r *Relay) SetAuditor(a Auditor) { r.audit = a }

// SetPortalNS marks a namespace as the privileged portal: tokens resolving to it
// may dial any device (the device still enforces E2E trust + policy).
func (r *Relay) SetPortalNS(ns string) { r.portalNS = ns }

// dialAllowed splits target into namespace/device and checks access for caller.
func (r *Relay) dialAllowed(callerNS, target string) (targetKey string, auth sessionauth.Open, ok bool) {
	targetKey, auth, _, ok = r.dialAllowedReason(callerNS, target)
	return targetKey, auth, ok
}

// dialAllowedReason is dialAllowed plus a caller-safe explanation of a refusal.
// The reason is empty when there is nothing the caller may be told, and handlers
// fall back to a bare "forbidden" then: an explanation about a namespace the
// caller holds no grant on would itself be a disclosure.
func (r *Relay) dialAllowedReason(callerNS, target string) (targetKey string, auth sessionauth.Open, reason string, ok bool) {
	bare := !strings.Contains(target, "/")
	if bare {
		target = callerNS + "/" + target
	}
	i := strings.Index(target, "/")
	targetNS, device := target[:i], target[i+1:]
	// Only the caller's own namespace may be described. Anything else is either
	// a namespace they have a grant on (and the grant path answers) or one they
	// must not be able to probe.
	own := targetNS == callerNS
	if strict, yes := r.aliases.(interface {
		ResolveDeviceTargetStrict(string, string) (string, error)
	}); yes {
		resolved, err := strict.ResolveDeviceTargetStrict(targetNS, device)
		switch {
		case err == nil:
			device = resolved
		case own && bare:
			// Not in the caller's namespace. A device shared with them is the
			// other thing a bare label can mean, so try that before refusing.
			// A written-out namespace is taken at its word instead: silently
			// dialing a different namespace than the one asked for would be a
			// surprising thing for a remote-control tool to do.
			peer, why, found := r.resolveShared(callerNS, device)
			if !found {
				return "", auth, why, false
			}
			targetNS, device = peer.Owner, peer.Device
		case own:
			return "", auth, noSuchDeviceReason(callerNS, device), false
		default:
			return "", auth, "", false
		}
	} else if r.aliases != nil {
		if resolved, found := r.aliases.ResolveDeviceTarget(targetNS, device); found {
			device = resolved
			target = targetNS + "/" + device
		}
	}
	resolved, unambiguous := r.resolveLiveLabel(targetNS, device)
	if !unambiguous {
		if !own {
			return "", auth, "", false
		}
		return "", auth, fmt.Sprintf("label %q matches more than one online device; use its device ID", device), false
	}
	device = resolved
	target = targetNS + "/" + device
	auth = sessionauth.Open{CallerNamespace: callerNS, OwnerNamespace: targetNS, Device: device}
	if r.portalNS != "" && callerNS == r.portalNS {
		auth.Capabilities = sessionauth.FullCapabilities
		return target, auth, "", true
	}
	if targetNS == callerNS {
		auth.Capabilities = sessionauth.FullCapabilities
		return target, auth, "", true
	}
	// A grant inherits the owner's use of the device. The controlled end runs
	// one agent bound to one account, so sharing is how a machine gets a second
	// user; a permission matrix here would be a second, weaker model layered
	// over the device's own mode and rules, which are what actually decide each
	// request. The one thing a share varies is management -- the device's
	// approvals, rules and mode -- and only the owner can turn it on.
	// acl.perms is not read.
	if r.acl != nil {
		if grant, found := r.acl.ACLGrant(callerNS, targetNS, device); found {
			auth.Capabilities = sessionauth.UseCapabilities
			if grant.Manage {
				auth.Capabilities = sessionauth.FullCapabilities
			}
			return target, auth, "", true
		}
	}
	return target, auth, "", false
}

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (r *Relay) handleAgent(w http.ResponseWriter, req *http.Request) {
	ns, ok := r.auth(w, req)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	limits.ClearHijackedDeadline(req.Context())
	nc := wsconn.FromAccepted(req.Context(), c)
	// A JSON decoder holds a value whole before handing it over, and the
	// control channel is one stream however it is split into messages, so each
	// value is bounded here: to what a control request may carry. The channel
	// carries a registration and optional device version metadata refreshes.
	body := &io.LimitedReader{R: nc}
	dec := json.NewDecoder(body)
	body.N = limits.RelayControlBodyBytes
	var reg struct {
		Op, Device, Fingerprint, Inst, Name string
		DeviceID                            string          `json:"device_id"`
		Delegation                          string          `json:"delegation"`
		ScopedExec                          string          `json:"scoped_exec"`
		WanctlVersion                       json.RawMessage `json:"wanctl_version"`
		OpenCUVersion                       json.RawMessage `json:"opencu_version"`
	}
	if err := dec.Decode(&reg); err != nil || reg.Op != "register" || reg.Device == "" || len(reg.Inst) > 255 {
		c.Close(websocket.StatusPolicyViolation, "expected register")
		return
	}
	r.registrationMu.Lock()
	created := false
	if reg.DeviceID != "" {
		if reg.Device != reg.DeviceID {
			r.registrationMu.Unlock()
			c.Close(websocket.StatusPolicyViolation, "device ID mismatch")
			return
		}
		var err error
		created, err = r.registerDeviceID(ns, reg.DeviceID, reg.Name, reg.Fingerprint)
		if err != nil {
			r.registrationMu.Unlock()
			c.Close(websocket.StatusPolicyViolation, "device registration failed")
			return
		}
	}
	if reg.DeviceID == "" {
		if err := r.allowLegacyRegistration(ns, reg.Device); err != nil {
			r.registrationMu.Unlock()
			c.Close(websocket.StatusPolicyViolation, err.Error())
			return
		}
		// An agent from before device IDs may send no name, and is then
		// labelled by its device name; one it does send is held to the rule.
		if reg.Name != "" && !validDeviceName(reg.Name) {
			r.registrationMu.Unlock()
			c.Close(websocket.StatusPolicyViolation, "invalid device name")
			return
		}
	}
	if reg.DeviceID == "" {
		created = r.recordDeviceRegistration(ns, reg.Device, reg.Fingerprint)
	}
	kickVersions := r.queueDeviceVersions(ns, reg.Device, reg.Inst, jsonVersion(reg.WanctlVersion), jsonVersion(reg.OpenCUVersion), reg.WanctlVersion != nil || reg.OpenCUVersion != nil)
	key := ns + "/" + reg.Device
	wasLive := r.deviceLive(ns, reg.Device)
	ac := &agentConn{device: reg.Device, name: reg.Name, ns: ns, inst: reg.Inst, ctrl: nc, delegation: reg.Delegation == "1", scopedExec: reg.ScopedExec == "1", kick: func() { nc.Close() }}
	r.mu.Lock()
	r.agents[key] = ac
	r.mu.Unlock()
	if !r.accountsEnabled(ns) {
		r.mu.Lock()
		if r.agents[key] == ac {
			delete(r.agents, key)
		}
		r.mu.Unlock()
		r.registrationMu.Unlock()
		r.pruneDeviceVersions(ns, reg.Device)
		c.Close(websocket.StatusPolicyViolation, accountDisabledBody)
		return
	}
	r.registrationMu.Unlock()
	kickVersions()
	if !wasLive {
		r.emitDeviceEvent(ns, reg.Device, onlineEvent(reg.Device))
	}
	if created {
		r.emitAccountEvent(ns, enrollEvent(reg.Device))
	}
	defer func() {
		removed := false
		r.mu.Lock()
		if r.agents[key] == ac {
			delete(r.agents, key)
			removed = true
		}
		r.mu.Unlock()
		if removed {
			r.pruneDeviceVersions(ns, reg.Device)
		}
		if removed && !r.deviceLive(ns, reg.Device) {
			r.emitDeviceEvent(ns, reg.Device, offlineEvent(reg.Device))
		}
		c.Close(websocket.StatusNormalClosure, "")
	}()
	// Keep existing ping/unknown frames inert; accept metadata only from the
	// connection that still owns this registration.
	for {
		body.N = limits.RelayControlBodyBytes
		var report struct {
			Op     string          `json:"op"`
			Wanctl json.RawMessage `json:"wanctl_version"`
			OpenCU json.RawMessage `json:"opencu_version"`
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return
		}
		if json.Unmarshal(raw, &report) != nil {
			continue
		}
		if report.Op == "versions" {
			r.registrationMu.Lock()
			r.mu.Lock()
			current := r.agents[key] == ac
			r.mu.Unlock()
			kick := func() {}
			if current {
				kick = r.queueDeviceVersions(ns, reg.Device, reg.Inst, jsonVersion(report.Wanctl), jsonVersion(report.OpenCU), true)
			}
			r.registrationMu.Unlock()
			kick()
		}
	}
}

func (r *Relay) handleDial(w http.ResponseWriter, req *http.Request) {
	access, token, ok := r.authAccess(w, req)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	target, _ := queryParam(req.URL.RawQuery, "target")
	targetKey, auth, reason, ok := r.dialAccessAllowed(access, target)
	if !ok {
		http.Error(w, dialRefusal(reason), http.StatusForbidden)
		return
	}
	r.mu.Lock()
	ac := r.agents[targetKey]
	r.mu.Unlock()
	if ac == nil {
		r.handleWSDialToHTTP(w, req, targetKey, auth, access, token)
		return
	}
	if !agentServes(access, ac.delegation, ac.scopedExec) {
		http.Error(w, "device agent must be upgraded for delegated access", http.StatusConflict)
		return
	}
	if r.audit != nil {
		r.audit.Audit(auth.OwnerNamespace, auth.Device, "dial")
	}
	sid := newID()
	ps := &pendingSession{agentSide: make(chan io.ReadWriteCloser, 1), done: make(chan struct{}), ownerNS: auth.OwnerNamespace}
	lease := r.beginAccessLease(sid, targetKey, access, token, auth.Capabilities)
	defer lease.close()
	select {
	case <-lease.done:
		http.Error(w, "account access inactive", http.StatusForbidden)
		return
	default:
	}
	r.mu.Lock()
	r.pending[sid] = ps
	r.mu.Unlock()
	defer func() {
		close(ps.done)
		r.mu.Lock()
		delete(r.pending, sid)
		r.mu.Unlock()
	}()

	auth.Op = "open"
	auth.Session = sid
	auth.URL = "/session/" + sid
	if err := ac.send(auth); err != nil {
		http.Error(w, "agent unreachable", http.StatusBadGateway)
		return
	}
	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	limits.ClearHijackedDeadline(req.Context())
	clientNC := wsconn.FromAccepted(req.Context(), c)
	lease.addCloser(func() { clientNC.Close() })

	select {
	case agentNC := <-ps.agentSide:
		lease.addCloser(func() { agentNC.Close() })
		pipe(clientNC, agentNC)
	case <-lease.done:
		return
	case <-r.after(agentSessionOpenTimeout):
		c.Close(websocket.StatusBadGateway, "agent did not open session")
	}
}

func (r *Relay) handleSession(w http.ResponseWriter, req *http.Request) {
	ns, ok := r.auth(w, req)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	sid := strings.TrimPrefix(req.URL.Path, "/session/")
	r.mu.Lock()
	ps := r.pending[sid]
	r.mu.Unlock()
	if ps == nil || (ps.ownerNS != "" && ps.ownerNS != ns) {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	limits.ClearHijackedDeadline(req.Context())
	agentNC := wsconn.FromAccepted(req.Context(), c)
	defer agentNC.Close()
	select {
	case ps.agentSide <- agentNC:
		<-ps.done
	case <-ps.done:
		c.Close(websocket.StatusGoingAway, "client went away")
	}
}

func (r *Relay) handlePeers(w http.ResponseWriter, req *http.Request) {
	access, _, ok := r.authAccess(w, req)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	writeJSON(w, r.accessPeers(access))
}

// pipe copies bytes both directions until either side closes, then tears down.
func pipe(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(a, b); done <- struct{}{} }()
	go func() { io.Copy(b, a); done <- struct{}{} }()
	<-done
	a.Close()
	b.Close()
}
