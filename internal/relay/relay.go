// Package relay is the public broker authenticating endpoints by token,
// tracking online devices, and byte-piping controller sessions to agents
// without terminating end-to-end TLS.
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
	"sync/atomic"
	"time"
	"unicode/utf8"

	"wanctl/internal/admission"
	"wanctl/internal/httpstream"
	"wanctl/internal/limits"
	"wanctl/internal/notify"
	"wanctl/internal/protocol"
	"wanctl/internal/relay/upstream"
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
	scopedExec bool
	display    string
	desktop    string
	mu         sync.Mutex // serialize control writes
	kick       func()     // closes control channel on account disable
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

// Grant is a live cross-namespace share. Manage enables device control-plane
// actions (approvals, rules, mode) for the grantee.
type Grant struct {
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

type pendingLANRevokeKey struct {
	key  string
	inst string
}

// Relay is the broker.
type Relay struct {
	ts              TokenStore
	acl             ACLChecker
	audit           Auditor
	admin           AdminStore
	aliases         DeviceAliasStore
	notifyStore     NotifyStore
	telemetryStore  TelemetryStore
	contactAdmin    ContactEmailAdminStore
	notifySend      webhookSender
	docs            DocsStore
	mcpHandler      http.Handler
	forgetPin       func(namespace, device string)
	webfetchHandler http.Handler
	adminSecret     string
	latestStable    string
	portalNS        string
	logs            *serverlog.Buffer
	upstreamSet     bool
	upstreamURL     string
	upstreamSecret  string
	upstreamClient  *http.Client
	upstreamStore   *upstream.Store

	nodesMu        sync.Mutex
	nodeID         string
	nodeInst       string
	nodeRegion     string
	nodePublicURL  string
	satellites     map[string]*satelliteNode
	satPresence    map[string]*satellitePresence
	seenInvalidate map[string]time.Time
	satStartOnce   sync.Once
	satStopOnce    sync.Once
	satStop        chan struct{}

	telemetrySweepOnce sync.Once
	telemetryStopOnce  sync.Once
	telemetryLastSweep atomic.Int64
	telemetrySweepStop chan struct{}

	versionWriteInterval time.Duration
	versionsMu           sync.Mutex
	versions             map[string]*deviceVersionState
	registrationMu       sync.Mutex
	mu                   sync.Mutex
	agents               map[string]*agentConn      // key "ns/device" (WebSocket transport)
	pending              map[string]*pendingSession // key session id (WebSocket transport)

	hmu                    sync.Mutex
	hagents                map[string]*httpAgent          // key "ns/device" (HTTP transport)
	pendingDeviceLANRevoke map[pendingLANRevokeKey]string // (ns/device, inst) -> reason, survives eviction until matching HTTP agent consumes it
	hsess                  map[string]*httpSession        // key session id (HTTP transport)
	resident               *residency
	maxSessions            int
	reaperOnce             sync.Once
	leaseRecheckInterval   time.Duration
	leaseMu                sync.Mutex
	leases                 map[string]*accessLease

	enrollMu    sync.Mutex
	enrollCodes map[string]*enrollCode

	mcpSeed            []byte
	oauthStore         OAuthStore
	oauthMu            sync.Mutex
	oauthRequests      map[string]*oauthAuthzRequest
	oauthCodes         map[string]*oauthCode
	oauthRegistrations registrationBudget

	notifyDedupeMu sync.Mutex
	notifyDedupe   map[notifyDedupeKey]time.Time
	clock          httpstream.Clock

	lanMu         sync.Mutex
	lanTickets    map[string]*lanTicketEntry
	lanRateDevice map[string]time.Time
	lanRateNS     map[string][]time.Time
}

// New constructs a Relay backed by the given TokenStore.
func New(ts TokenStore) *Relay {
	r := &Relay{
		ts:                     ts,
		agents:                 map[string]*agentConn{},
		pending:                map[string]*pendingSession{},
		hagents:                map[string]*httpAgent{},
		pendingDeviceLANRevoke: map[pendingLANRevokeKey]string{},
		hsess:                  map[string]*httpSession{},
		resident:               newResidency(),
		maxSessions:            httpSessionsTotal,
		enrollCodes:            map[string]*enrollCode{},
		notifyDedupe:           map[notifyDedupeKey]time.Time{},
		notifySend:             notify.NewSender(notify.Options{}),
		clock:                  httpstream.RealClock{},
		telemetrySweepStop:     make(chan struct{}),
		nodeInst:               newID(),
		satellites:             map[string]*satelliteNode{},
		satPresence:            map[string]*satellitePresence{},
		satStop:                make(chan struct{}),
	}
	if us := extractUpstreamStore(ts); us != nil {
		r.SetUpstreamStore(us)
	}
	return r
}

// SetClock injects a deterministic clock seam for simulation/tests (nil restores real clock).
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
	mux.HandleFunc("/nodes", r.handleNodes)
	mux.HandleFunc("/h/nodes", r.handleNodes)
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
	mux.HandleFunc("/metrics/ingest", r.handleMetricsIngest)
	mux.HandleFunc("/lan/ticket", r.handleLANTicket)
	mux.HandleFunc("/lan/ready", r.handleLANReady)
	r.registerDiag(mux)
	r.registerDocs(mux)
	r.registerAdmin(mux)
	r.registerAccess(mux)
	r.registerContact(mux)
	r.registerUser(mux)
	r.registerDist(mux)
	r.registerOAuth(mux)
	if r.telemetryStore != nil {
		r.startTelemetrySweeper()
	}
	if r.mcpHandler != nil {
		// /wanctl-mcp aliases /mcp for deployments whose edge proxy claims /mcp.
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

// limitBodies caps request bodies per route and validates /admin/* JSON keys.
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

// checkAdminJSONKeys rejects non-ASCII or case-colliding JSON object keys so
// Unicode case-folding in encoding/json cannot shadow portal-injected fields.
func checkAdminJSONKeys(data []byte) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var seen []map[string]bool // one key set per open object; nil for arrays
	expectKey := func() bool { return len(seen) > 0 && seen[len(seen)-1] != nil }
	afterValue := true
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

// bodyCapFor returns the body cap for path, or 0 for self-bounded tunnel routes.
func bodyCapFor(path string) int64 {
	switch {
	case path == "/h/up", path == "/h/close":
		return 0
	case path == "/metrics/ingest", path == "/admin/metrics/ingest":
		return limits.RelayMetricsBodyBytes
	case path == "/diag/up":
		return diagMaxBytes + 4096
	case strings.HasPrefix(path, "/mcp"), strings.HasPrefix(path, "/wanctl-mcp"):
		return limits.RelayMCPBodyBytes
	case strings.HasPrefix(path, "/docs/"), strings.HasPrefix(path, "/admin/docs/"):
		return limits.RelayDocsBodyBytes
	default:
		return limits.RelayControlBodyBytes
	}
}

// SetMCPHandler installs the optional HTTP/Streamable MCP handler at /mcp and /wanctl-mcp.
func (r *Relay) SetMCPHandler(h http.Handler) { r.mcpHandler = h }

// SetPinForgetter installs the hook called on device unbind to drop in-process TOFU pins (ADR 0002).
func (r *Relay) SetPinForgetter(f func(namespace, device string)) { r.forgetPin = f }

// SetWebFetchHandler installs the optional delegated GET adapter.
func (r *Relay) SetWebFetchHandler(h http.Handler) { r.webfetchHandler = h }

// SetAdmin installs the admin store backing /admin/* and optional alias/notify interfaces.
func (r *Relay) SetAdmin(a AdminStore) {
	r.admin = a
	r.aliases, _ = a.(DeviceAliasStore)
	r.notifyStore, _ = a.(NotifyStore)
	r.telemetryStore, _ = a.(TelemetryStore)
	r.contactAdmin, _ = a.(ContactEmailAdminStore)
}

// SetNotifySender replaces outbound delivery, primarily for deterministic tests.
func (r *Relay) SetNotifySender(sender webhookSender) { r.notifySend = sender }

// SetLogBuffer installs the process-local service log buffer.
func (r *Relay) SetLogBuffer(logs *serverlog.Buffer) { r.logs = logs }

func (r *Relay) auth(w http.ResponseWriter, req *http.Request) (ns string, ok bool) {
	token, ok := admission.Token(req)
	if !ok || restrictedToken(token) {
		return "", false
	}
	return r.ts.Resolve(token)
}

// SetACL installs an ACL checker for cross-namespace dials.
func (r *Relay) SetACL(c ACLChecker) { r.acl = c }

// SetAuditor installs a metadata audit sink.
func (r *Relay) SetAuditor(a Auditor) { r.audit = a }

// SetPortalNS marks a namespace as the privileged portal (may dial any device).
func (r *Relay) SetPortalNS(ns string) { r.portalNS = ns }

func (r *Relay) dialAllowed(callerNS, target string) (targetKey string, auth sessionauth.Open, ok bool) {
	targetKey, auth, _, ok = r.dialAllowedReason(callerNS, target)
	return targetKey, auth, ok
}

// dialAllowedReason resolves target and enforces ACLs, returning a caller-safe
// reason only for the caller's own namespace or shared devices (never probing others).
func (r *Relay) dialAllowedReason(callerNS, target string) (targetKey string, auth sessionauth.Open, reason string, ok bool) {
	bare := !strings.Contains(target, "/")
	if bare {
		target = callerNS + "/" + target
	}
	i := strings.Index(target, "/")
	targetNS, device := target[:i], target[i+1:]
	own := targetNS == callerNS
	if strict, yes := r.aliases.(interface {
		ResolveDeviceTargetStrict(string, string) (string, error)
	}); yes {
		resolved, err := strict.ResolveDeviceTargetStrict(targetNS, device)
		switch {
		case err == nil:
			device = resolved
		case own && bare:
			peer, why, found := r.resolveShared(callerNS, device)
			if !found && r.admin == nil && r.upstreamStore != nil {
				peer, why, found = r.resolveUpstreamShared(callerNS, device)
			}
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
	if (r.portalNS != "" && callerNS == r.portalNS) || targetNS == callerNS {
		auth.Capabilities = sessionauth.FullCapabilities
		return target, auth, "", true
	}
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
	body := &io.LimitedReader{R: nc, N: limits.RelayControlBodyBytes}
	dec := json.NewDecoder(body)
	var reg struct {
		Op, Device, Fingerprint, Inst, Name string
		DeviceID                            string          `json:"device_id"`
		Delegation                          string          `json:"delegation"`
		ScopedExec                          string          `json:"scoped_exec"`
		DesktopDisplay                      string          `json:"desktop_display"`
		DesktopSynthetic                    string          `json:"desktop_synthetic"`
		WanctlVersion                       json.RawMessage `json:"wanctl_version"`
		OpenCUVersion                       json.RawMessage `json:"opencu_version"`
	}
	if err := dec.Decode(&reg); err != nil || reg.Op != "register" || reg.Device == "" || len(reg.Inst) > 255 {
		c.Close(websocket.StatusPolicyViolation, "expected register")
		return
	}
	r.registrationMu.Lock()
	failReg := func(reason string) {
		r.registrationMu.Unlock()
		c.Close(websocket.StatusPolicyViolation, reason)
	}
	created := false
	if reg.DeviceID != "" {
		if reg.Device != reg.DeviceID {
			failReg("device ID mismatch")
			return
		}
		created, err = r.registerDeviceID(ns, reg.DeviceID, reg.Name, reg.Fingerprint)
		if err != nil {
			failReg("device registration failed")
			return
		}
	} else {
		if reg.Name != "" && !validDeviceName(reg.Name) {
			failReg("invalid device name")
			return
		}
		created, err = r.recordLegacyDeviceRegistration(ns, reg.Device, reg.Fingerprint, reg.Name)
		if err != nil {
			failReg(err.Error())
			return
		}
	}
	kickVersions := r.queueDeviceVersions(ns, reg.Device, reg.Inst, jsonVersion(reg.WanctlVersion), jsonVersion(reg.OpenCUVersion), reg.WanctlVersion != nil || reg.OpenCUVersion != nil)
	key := ns + "/" + reg.Device
	wasLive := r.deviceLive(ns, reg.Device)
	ac := &agentConn{device: reg.Device, name: reg.Name, ns: ns, inst: reg.Inst, ctrl: nc, delegation: reg.Delegation == "1", scopedExec: reg.ScopedExec == "1", desktop: desktopPlatform(reg.DesktopSynthetic), display: displayPlatform(reg.DesktopDisplay), kick: func() { nc.Close() }}
	r.mu.Lock()
	r.agents[key] = ac
	r.mu.Unlock()
	r.clearSatellitePresence(ns, reg.Device)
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
	r.reportSatellitePresence(protocol.NodePresenceEvent{
		Inst:             reg.Inst,
		Namespace:        ns,
		DeviceID:         reg.Device,
		DisplayName:      reg.Name,
		FP:               reg.Fingerprint,
		Online:           true,
		Transport:        "ws",
		Delegation:       ac.delegation,
		ScopedExec:       ac.scopedExec,
		DesktopSynthetic: ac.desktop,
		DesktopDisplay:   ac.display,
		WanctlVersion:    jsonVersion(reg.WanctlVersion),
		OpenCUVersion:    jsonVersion(reg.OpenCUVersion),
	})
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
			r.clearLANTicketsForDevice(ns, reg.Device)
		}
		if removed && !r.deviceLiveLocal(ns, reg.Device) {
			r.reportSatellitePresence(protocol.NodePresenceEvent{
				Inst:      reg.Inst,
				Namespace: ns,
				DeviceID:  reg.Device,
				Online:    false,
				Transport: "ws",
			})
		}
		if removed && !r.deviceLive(ns, reg.Device) {
			r.emitDeviceEvent(ns, reg.Device, offlineEvent(reg.Device))
		}
		c.Close(websocket.StatusNormalClosure, "")
	}()
	// Accept metadata frames only while this connection still owns the registration.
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
	if lease.closed() {
		http.Error(w, "account access inactive", http.StatusForbidden)
		return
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
	writeJSON(w, r.accessPeersWithUpstream(access))
}

func pipe(a, b io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(a, b); done <- struct{}{} }()
	go func() { io.Copy(b, a); done <- struct{}{} }()
	<-done
	a.Close()
	b.Close()
}
