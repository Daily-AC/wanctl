// Package agent is the controlled node. It dials the relay outbound, registers a
// device name, and for each session the relay opens it completes the server-side
// mutual-TLS handshake, applies TOFU authorization, and serves exec/file
// requests using the forked server handlers.
package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"wanctl/internal/admission"
	"wanctl/internal/androidverb"
	"wanctl/internal/config"
	"wanctl/internal/console"
	"wanctl/internal/desktop"
	"wanctl/internal/elevate"
	"wanctl/internal/eventlog"
	"wanctl/internal/httpconn"
	"wanctl/internal/limits"
	"wanctl/internal/metrics"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
	"wanctl/internal/relayprobe"
	"wanctl/internal/server"
	"wanctl/internal/sessionauth"
	"wanctl/internal/termsafe"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"

	"golang.org/x/term"
)

// Options configures an agent run.
type Options struct {
	RelayURL  string // ws(s)://host[:port], no path
	Token     string
	Name      string
	Shell     string
	AutoYes   bool
	Transport string      // "ws" (default) or "http" (proxy-agnostic)
	RelayNode string      // "auto" (default) or explicit node ID
	Mode      policy.Mode // "normal" (default) or "bypass"
	PortalFP  string      // deprecated single portal admin fingerprint
	PortalFPs []string    // pre-trusted portal admin fingerprints, enrolled locally
	Version   string      // immutable release version reported to controllers

	// ApprovalsStdio makes this agent an approval phone (ADR 0015): approval
	// cards go out on stdout and the owner's decisions come in on stdin. Only
	// the Android app, which runs the agent as its child, sets it.
	ApprovalsStdio bool
}

// Agent is a running controlled node.
type Agent struct {
	extensions                 extensionState
	desktop                    desktop.Service
	deviceID                   string
	id                         *transport.Identity
	known                      *transport.Store
	portalAdmins               *config.PortalAdmins
	opts                       Options
	engine                     *policy.Engine
	console                    *console.Service
	log                        *eventlog.Logger
	inst                       string
	apprMu                     sync.Mutex
	appr                       policy.Approver
	notifyMu                   sync.RWMutex
	notifyPolicy               agentNotifyPolicy
	notifyClient               *http.Client
	httpPollBackoff            time.Duration // optional retry backoff override for tests; <=0 uses 2s
	metricsStore               *eventlog.MetricsStore
	telemetryHTTP              *http.Client
	telemetrySyncInterval      time.Duration
	telemetryHeartbeatInterval time.Duration

	relayMu              sync.RWMutex
	prober               *relayprobe.Prober
	activeRelayURL       string
	activeNodeID         string
	lastNetSig           string
	nodeNetCheckInterval time.Duration
	nodeProbeInterval    time.Duration
	pollWake             chan struct{}

	openCUStart    desktop.OpenCUStart // Android APK launcher; nil uses the Windows helper
	openCUVersion  *installedVersionCache
	installMu      sync.Mutex
	installVersion string // protected by installMu
	restartPending bool   // protected by installMu
	installer      InstallHooks
	versionChanged chan struct{}

	sessMu           sync.Mutex
	sessions         map[string]*server.ShellSession
	workspaceMu      sync.Mutex
	workspaces       map[string]*workspace
	workspacesClosed bool
	workspaceLinks   int // reusable workspace connections being served
	jobs             *jobStore
	elevator         *elevate.Manager

	// phone is the stdio link to the Android app, nil unless the agent runs
	// with Options.ApprovalsStdio; grants are late approvals, which any device
	// can hold (approvals.go).
	phone  *approvalPhone
	grants lateGrants
	adb    adbLinkState

	lanMu         sync.Mutex
	lanActive     map[string]*activeLANState
	lanRateLast   time.Time
	lanRateMin    []time.Time
	lanListenFn   func([]netip.Addr) ([]net.Listener, []string, error)
	lanLocalIPsFn func() []netip.Addr

	// Owned operational goroutines (except the metadata-only version reader in
	// device_versions.go) register in wg and derive from stopCtx so Close joins them.
	spawnMu sync.Mutex
	closing bool
	wg      sync.WaitGroup
	stopCtx context.Context
	stop    context.CancelFunc
}

func (a *Agent) enter() bool {
	a.spawnMu.Lock()
	defer a.spawnMu.Unlock()
	if a.closing {
		return false
	}
	a.wg.Add(1)
	return true
}

func (a *Agent) leave() { a.wg.Done() }

func (a *Agent) spawn(fn func()) {
	if !a.enter() {
		return
	}
	go func() {
		defer a.leave()
		fn()
	}()
}

func (a *Agent) shutdown() context.Context {
	if a.stopCtx == nil {
		return context.Background()
	}
	return a.stopCtx
}

func (a *Agent) runContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(a.shutdown(), cancel)
	return ctx, func() { stop(); cancel() }
}

// Close shuts the agent down idempotently and waits for owned goroutines to exit.
func (a *Agent) Close() {
	a.spawnMu.Lock()
	a.closing = true
	a.spawnMu.Unlock()
	if a.stop != nil {
		a.stop()
	}
	a.closeWorkspaces()
	a.closeAllLAN()
	a.CloseDesktop()
	a.wg.Wait()
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// New constructs an Agent with loaded identity, controller allow-list, and policy engine.
func New(opts Options) (*Agent, error) {
	deviceID, err := transport.LoadOrCreateDeviceID()
	if err != nil {
		return nil, err
	}
	id, err := transport.LoadOrCreateIdentity()
	if err != nil {
		return nil, err
	}
	known, err := transport.OpenStore("known_clients.json")
	if err != nil {
		return nil, err
	}
	portalAdmins, err := config.OpenPortalAdmins()
	if err != nil {
		return nil, err
	}
	portalFPs := append([]string(nil), opts.PortalFPs...)
	if opts.PortalFP != "" {
		portalFPs = append(portalFPs, opts.PortalFP)
	}
	// Promote legacy known clients named "portal" into portal_admins.json.
	for _, peer := range known.List() {
		if peer.Name == "portal" {
			portalFPs = append(portalFPs, peer.Fingerprint)
		}
	}
	if err := portalAdmins.Add(portalFPs...); err != nil {
		return nil, fmt.Errorf("seed portal admins: %w", err)
	}
	for _, fp := range portalAdmins.List() {
		if !known.Has(fp) {
			if err := known.Add(fp, "portal"); err != nil {
				return nil, fmt.Errorf("trust portal admin %s: %w", fp, err)
			}
		}
	}
	if opts.Shell == "" {
		opts.Shell = server.DefaultShell()
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	// Keep opts.Mode empty when unspecified so policy.Open preserves persisted mode.
	if opts.Name == "" {
		opts.Name = defaultDeviceName()
	}
	inst, err := newInstanceID()
	if err != nil {
		return nil, err
	}
	engine, err := policy.Open("rules.json", opts.Mode)
	if err != nil {
		return nil, err
	}
	server.SweepSpills()
	engine.SetPowerShell(isPowerShell(opts.Shell)) // PowerShell prefix-rule matching (SEC-D1-02)
	logger, err := eventlog.Open("events.jsonl")
	if err != nil {
		return nil, err
	}
	a := &Agent{
		versionChanged: make(chan struct{}, 1),
		pollWake:       make(chan struct{}, 1),
		deviceID:       deviceID, id: id, known: known, portalAdmins: portalAdmins, opts: opts, engine: engine, log: logger,
		inst:     inst,
		sessions: map[string]*server.ShellSession{}, jobs: newJobStore(),
		elevator: elevate.ConfigureDefault(configDirOrEmpty(), os.Getenv),
		adb:      adbLinkState{kick: make(chan struct{}, 1)},
	}
	a.stopCtx, a.stop = context.WithCancel(context.Background())
	a.initExtensions()
	if opts.ApprovalsStdio {
		a.phone = newApprovalPhone(os.Stdout, os.Stdin, a.stopCtx.Done())
	}
	a.console = console.New(engine, logger, console.Info{
		Device: opts.Name, Fingerprint: id.Fingerprint, Relay: opts.RelayURL,
		Platform: runtime.GOOS, ADBPair: runtime.GOOS == "android",
	})
	a.console.SetTrustedSource(a.trustedControllers)
	a.console.SetPendingHook(a.notifyApproval)
	a.console.SetPairingHook(a.notifyPairing)
	a.jobs.onDone = func(command, cwd string, code int) {
		a.notifyExecFinished(command, cwd, "", code)
	}
	// Bypass is checked dynamically on engine.Mode(), never pinned into a.appr.
	a.appr = a.console
	a.openCUVersion = newInstalledVersionCache()
	a.configureAndroidOpenCU(runtime.GOOS, os.Getenv)
	return a, nil
}

func configDirOrEmpty() string {
	dir, err := transport.ConfigDir()
	if err != nil {
		return ""
	}
	return dir
}

func newInstanceID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate agent instance id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func (a *Agent) setApprover(ap policy.Approver) {
	a.apprMu.Lock()
	a.appr = ap
	a.apprMu.Unlock()
}

func (a *Agent) currentApprover() policy.Approver {
	a.apprMu.Lock()
	defer a.apprMu.Unlock()
	return a.appr
}

type dataCapability string

const capabilityReadEventLog dataCapability = "read-event-log"

func (a *Agent) gateDataCapability(cap dataCapability, peerFP string, checks ...func() bool) (bool, string) {
	switch cap {
	case capabilityReadEventLog:
		return a.gate(policy.Request{Kind: policy.KindLogs, Peer: peerFP}, checks...)
	default:
		return false, "unsupported-capability"
	}
}

// gate authorizes a request via bypass, saved rules, late grants, or interactive approval.
func (a *Agent) gate(req policy.Request, checks ...func() bool) (bool, string) {
	return a.gateContext(a.shutdown(), req, checks...)
}

func (a *Agent) askContext(ctx context.Context, req policy.Request) policy.Decision {
	appr := a.currentApprover()
	if appr == nil || ctx.Err() != nil {
		return policy.Decision{}
	}
	if prompt, ok := appr.(interface {
		AskContext(context.Context, policy.Request) policy.Decision
	}); ok {
		return prompt.AskContext(ctx, req)
	}
	// The production console is cancellable. Keep synchronous policy-only
	// approvers synchronous; never detach a blocked approval in a goroutine.
	return appr.Ask(req)
}

func (a *Agent) gateContext(ctx context.Context, req policy.Request, checks ...func() bool) (bool, string) {
	if ctx.Err() != nil {
		return false, "cancelled"
	}
	if req.Kind == policy.KindNetworkConnect {
		// Only the extension gate can check the owner and resolved endpoint.
		return false, "denied"
	}
	if a.engine.Bypasses(req.Kind, a.elevationEnabled()) {
		return true, "bypass"
	}
	if a.engine.Allowed(req) {
		return true, "pre-approved"
	}
	ruleReq := req
	if req.Kind == policy.KindExec || req.Kind == policy.KindExecElevated {
		req.Cwd = canonicalApprovalDir(req.Cwd)
	}
	if ok, decision, handled := a.useLateGrant(req, checks); handled {
		return ok, decision
	}
	a.grants.asked(req)
	d := a.askContext(ctx, req)
	if ctx.Err() != nil {
		return false, "cancelled"
	}
	if !checksPass(checks) {
		return false, "delegation inactive"
	}
	if !d.Allow {
		return false, "denied"
	}
	if d.Remember {
		a.engine.Add(policy.RuleFor(ruleReq, d.Scope))
		return true, "remembered:" + string(d.Scope)
	}
	return true, "approved"
}

func (a *Agent) elevationEnabled() bool {
	return a.elevator != nil && a.elevator.Enabled()
}

// gateFile returns whether the file operation is allowed, the audit decision,
// and the policy root that constrains os.Root opens ("" for bypass/global).
func (a *Agent) gateFile(req policy.Request, checks ...func() bool) (bool, string, string) {
	if a.engine.Mode() == policy.ModeBypass {
		return true, "bypass", ""
	}
	if root, ok := a.engine.AllowedFileRoot(req); ok {
		return true, "pre-approved", root
	}
	if ok, decision, handled := a.useLateGrant(req, checks); handled {
		if !ok {
			return false, decision, ""
		}
		return true, decision, filepath.Dir(req.Path)
	}
	d := a.currentApprover().Ask(req)
	if !checksPass(checks) {
		return false, "delegation inactive", ""
	}
	if !d.Allow {
		return false, "denied", ""
	}
	if d.Remember {
		rule := policy.RuleFor(req, d.Scope)
		a.engine.Add(rule)
		return true, "remembered:" + string(d.Scope), rule.Pattern
	}
	return true, "approved", filepath.Dir(req.Path)
}

// Run connects the control channel and serves sessions until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	// The caller starts Run, but the agent owns it: Close must join the control
	// loop too, or the loop can still accept a session — and log it — after
	// everything else has stopped.
	if !a.enter() {
		return nil
	}
	defer a.leave()
	ctx, cancel := a.runContext(ctx)
	defer cancel()

	a.openCUVersion.start(a.shutdown())
	a.recordStartupMetric()
	a.spawn(func() { a.runTelemetryLoop(ctx) })
	a.spawn(func() { a.runNotifyPolicy(ctx) })
	a.spawn(func() { a.watchADBLink(ctx) })
	if a.phone != nil {
		a.spawn(func() { a.phone.serveDecisions(ctx) })
	}
	if _, err := a.selectRelayNode(ctx, false); err != nil {
		return err
	}
	// On an approval phone stdin carries the app's decisions, and a prompt
	// reading it would swallow them.
	if a.phone == nil && term.IsTerminal(int(os.Stdin.Fd())) {
		a.spawn(func() { a.runConsolePrompt(ctx) })
	}
	if a.opts.Transport == "http" {
		a.spawn(func() {
			a.watchNodeRouting(ctx, func() {
				select {
				case a.pollWake <- struct{}{}:
				default:
				}
			})
		})
		return a.runHTTP(ctx)
	}
	var switchRequested atomic.Bool
	var wsConnMu sync.Mutex
	var activeWS net.Conn
	a.spawn(func() {
		a.watchNodeRouting(ctx, func() {
			switchRequested.Store(true)
			wsConnMu.Lock()
			c := activeWS
			wsConnMu.Unlock()
			if c != nil {
				_ = c.Close()
			}
		})
	})

	for {
		switchRequested.Store(false)
		relayURL := a.currentRelayURL()
		ctrlURL := strings.TrimRight(relayURL, "/") + "/agent"
		nc, resp, err := wsconn.Dial(ctx, ctrlURL, admission.Header(a.opts.Token))
		if err != nil {
			if resp != nil && resp.StatusCode == 401 {
				a.RecordLifecycle(metrics.LifecycleEvent{ReconnectReason: "401"})
				return fmt.Errorf("relay rejected token (401)")
			}
			if ctx.Err() == nil {
				a.RecordLifecycle(metrics.LifecycleEvent{ReconnectReason: classifyReconnectReason(err)})
			}
			return fmt.Errorf("connect relay: %w", err)
		}
		wsConnMu.Lock()
		activeWS = nc
		wsConnMu.Unlock()
		stopCancel := wsconn.CloseOnCancel(ctx, nc)
		err = a.runWSControl(ctx, nc, relayURL)
		stopCancel()
		wsConnMu.Lock()
		if activeWS == nc {
			activeWS = nil
		}
		wsConnMu.Unlock()
		nc.Close()
		if ctx.Err() != nil {
			return nil
		}
		if switchRequested.Load() {
			continue
		}
		return err
	}
}

func (a *Agent) runWSControl(ctx context.Context, nc net.Conn, relayURL string) error {
	enc := json.NewEncoder(nc)
	reg := map[string]string{"op": "register", "device": a.DeviceID(), "device_id": a.DeviceID(), "name": a.opts.Name, "fingerprint": a.id.Fingerprint, "inst": a.inst, "delegation": "1", "scoped_exec": "1"}
	if platform := a.extensions.desktop.platform(ctx); platform != "" {
		reg["desktop_synthetic"] = platform
	}
	for k, v := range a.versionFields() {
		reg[k] = v
	}
	if err := enc.Encode(reg); err != nil {
		return err
	}
	ctrlDone := make(chan struct{})
	defer close(ctrlDone)
	defer a.closeAllLAN()
	a.spawn(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-ctrlDone:
				return
			case <-a.versionChanged:
				report := a.versionFields()
				report["op"] = "versions"
				if enc.Encode(report) != nil {
					return
				}
			}
		}
	})
	fmt.Printf("wanctl agent %q online via %s\n  fingerprint: %s\n", a.opts.Name, relayURL, a.id.Fingerprint)

	dec := json.NewDecoder(bufio.NewReader(nc))
	for {
		var msg sessionauth.Open
		if err := dec.Decode(&msg); err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				a.RecordLifecycle(metrics.LifecycleEvent{ReconnectReason: classifyReconnectReason(err)})
				return fmt.Errorf("control channel closed: %w", err)
			}
		}
		switch msg.Op {
		case "lan_open":
			a.spawn(func() { a.handleLANOpen(ctx, relayURL, msg) })
		case "lan_revoke":
			a.revokeLANDirect(msg)
		case "open":
			if msg.ValidFor(a.DeviceID()) {
				a.spawn(func() { a.serveSessionAt(ctx, relayURL, msg) })
			}
		}
	}
}

// serveSession opens the per-session WebSocket on the relay and serves it.
func (a *Agent) serveSession(ctx context.Context, open sessionauth.Open) {
	a.serveSessionAt(ctx, a.currentRelayURL(), open)
}

func (a *Agent) serveSessionAt(ctx context.Context, relayURL string, open sessionauth.Open) {
	url := strings.TrimRight(relayURL, "/") + open.URL
	nc, _, err := wsconn.Dial(ctx, url, admission.Header(a.opts.Token))
	if err != nil {
		return
	}
	a.handleSessionAt(ctx, nc, relayURL, open)
}

const rejectHandshakeLinger = 3 * time.Second

// rejectHandshake writes msg and waits (up to rejectHandshakeLinger) for the
// peer to close so the relay does not tear down the stream before delivery.
func rejectHandshake(conn net.Conn, msg protocol.Message) {
	rejectHandshakeWithLinger(conn, msg, rejectHandshakeLinger)
}

func rejectHandshakeWithLinger(conn net.Conn, msg protocol.Message, linger time.Duration) {
	if err := protocol.WriteMessage(conn, msg); err != nil {
		return
	}
	stop := time.AfterFunc(linger, func() { conn.Close() })
	defer stop.Stop()
	_, _ = io.Copy(io.Discard, conn)
}

func (a *Agent) refuse(conn net.Conn, fp, name, decision string, msg protocol.Message, scopes ...sessionAudit) {
	if a.log != nil {
		a.logSessionEvent(firstAudit(scopes), eventlog.Event{Type: "connect", PeerFP: fp, PeerName: name, Decision: decision, Detail: msg.Reason})
	}
	rejectHandshake(conn, msg)
}

func (a *Agent) handleSession(ctx context.Context, nc net.Conn, auth sessionauth.Open) {
	a.handleSessionAt(ctx, nc, a.currentRelayURL(), auth)
}

func (a *Agent) handleSessionAt(ctx context.Context, nc net.Conn, relayURL string, auth sessionauth.Open) {
	if relayURL == "" {
		relayURL = a.currentRelayURL()
	}
	audit := auditSession(auth)
	if auth.GrantID != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, auth.ExpiresAt)
		defer cancel()
		defer wsconn.CloseOnCancel(ctx, nc)()
	}
	path := a.telemetryPath()
	tlsStart := time.Now()
	conn, fp, err := transport.ServerHandshake(ctx, nc, a.id)
	tlsMS := time.Since(tlsStart).Milliseconds()
	if err != nil {
		stage, code := metrics.ClassifyError(err)
		if stage == metrics.ErrStageNone {
			stage = metrics.ErrStageTLS
		}
		a.recordAgentSession(metrics.SessionEvent{
			Path:     path,
			TLSMS:    tlsMS,
			ErrStage: stage,
			ErrCode:  code,
		})
		return
	}
	defer conn.Close()
	defer wsconn.CloseOnCancel(ctx, conn)()

	fbStart := time.Now()
	kind, first, err := protocol.ReadBoundedFrame(conn)
	var hello protocol.Message
	if err == nil {
		if kind != protocol.FrameJSON {
			err = protocol.ErrBadFrame
		} else {
			hello, err = protocol.DecodeMessage(first)
		}
	}
	fbMS := time.Since(fbStart).Milliseconds()
	if err != nil {
		stage, code := metrics.ClassifyError(err)
		if stage == metrics.ErrStageNone {
			stage = metrics.ErrStageHello
		}
		a.recordAgentSession(metrics.SessionEvent{
			Path:        path,
			TLSMS:       tlsMS,
			FirstByteMS: fbMS,
			ErrStage:    stage,
			ErrCode:     code,
		})
		return
	}
	if hello.Kind == "" {
		// ext_hello uses the mux's strict op/sid schema, never an RPC kind.
		// Inspect it only as the very first frame on a fresh relay session.
		a.serveExtensions(ctx, conn, auth, fp, first)
		return
	}
	if hello.Kind != protocol.KindHello && hello.Kind != protocol.KindConsoleHello && hello.Kind != protocol.KindWorkspaceHello {
		a.recordAgentSession(metrics.SessionEvent{
			Path:        path,
			TLSMS:       tlsMS,
			FirstByteMS: fbMS,
			ErrStage:    metrics.ErrStageHello,
			ErrCode:     "rejected",
		})
		return
	}
	hello.Name, hello.Label = peerText(hello.Name), peerText(hello.Label)
	refuseReason := func(decision, reason string) {
		a.recordAgentSession(metrics.SessionEvent{
			Path:        path,
			TLSMS:       tlsMS,
			FirstByteMS: fbMS,
			ErrStage:    metrics.ErrStageHello,
			ErrCode:     "rejected",
		})
		a.refuse(conn, fp, hello.Name, decision, protocol.Message{Kind: protocol.KindReject, Reason: reason}, audit)
	}
	if !auth.ValidFor(a.DeviceID()) {
		refuseReason("rejected:session", "invalid relay session capabilities")
		return
	}
	if auth.GrantID != "" && (!auth.ControllerOK(fp) || !a.delegationActiveAt(ctx, relayURL, auth, fp)) {
		refuseReason("rejected:delegation", "delegation is inactive or controller fingerprint does not match")
		return
	}
	// Console sessions require both relay Console capability and an enrolled portal admin key.
	if hello.Kind == protocol.KindConsoleHello {
		if !auth.Capabilities.Has(sessionauth.Console) {
			refuseReason("rejected:capability", "session capability denied: console")
			return
		}
		if a.portalAdmins == nil || !a.portalAdmins.Contains(fp) {
			refuseReason("rejected:not-console-admin", "controller is not authorized as this device's console administrator")
			return
		}
	}
	if a.mustIdentify(hello.Kind, fp, hello.Label) {
		refuseReason("rejected:unlabeled", unlabeledReason)
		return
	}
	if trusted, err := a.authorize(fp, hello.Name, hello.Label, audit); !trusted {
		if errors.Is(err, console.ErrTooManyPairings) {
			refuseReason("rejected:pairing-full", err.Error())
			return
		}
		pairingURL := a.pairingURL(fp, hello.Name, hello.Label)
		reason := "device has not paired this controller — ask the user to approve"
		if pairingURL == "" {
			reason = "device owner must approve on the device console (or set WANCTL_PORTAL on the agent to get a clickable pairing link)"
		}
		a.refuse(conn, fp, hello.Name, "rejected:unpaired", protocol.Message{
			Kind: protocol.KindReject, Reason: reason, PairingURL: pairingURL,
		}, audit)
		return
	}
	if hello.Kind == protocol.KindWorkspaceHello {
		audit.workspaceCheck = func() bool { return a.workspaceSessionActiveAt(ctx, relayURL, auth, fp) }
		if !audit.workspaceCheck() {
			refuseReason("rejected:workspace-access", "workspace connection authorization unavailable; relay and agent must support reusable workspaces")
			return
		}
	}
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK, Name: a.opts.Name, WorkspaceReuse: hello.Kind == protocol.KindWorkspaceHello})
	a.recordAgentSession(metrics.SessionEvent{
		Path:        path,
		TLSMS:       tlsMS,
		FirstByteMS: fbMS,
	})
	a.logSessionEvent(audit, eventlog.Event{Type: "connect", PeerFP: fp, PeerName: hello.Name, Decision: "accepted"})
	if hello.Kind == protocol.KindConsoleHello {
		a.serveConsole(ctx, conn)
		return
	}
	var check func() bool
	if auth.GrantID != "" {
		check = func() bool { return a.delegationActiveAt(ctx, relayURL, auth, fp) }
	}
	if hello.Kind == protocol.KindWorkspaceHello {
		defer a.attachWorkspaceLink()()
	}
	a.serveAuthorized(conn, fp, hello.Name, auth.Capabilities, check, audit)
}

const unlabeledReason = "controller did not identify itself — set a label (`wanctl label \"<who you are>\"`, or WANCTL_LABEL) and retry; a pairing request without one is not raised to the device owner"

func (a *Agent) unlabeledPairing(fp, label string) bool {
	return !a.known.Has(fp) && !a.opts.AutoYes && strings.TrimSpace(label) == ""
}

func (a *Agent) mustIdentify(helloKind, fp, label string) bool {
	return helloKind != protocol.KindConsoleHello && a.unlabeledPairing(fp, label)
}

func (a *Agent) authorize(fp, name, label string, scopes ...sessionAudit) (bool, error) {
	if a.known.Has(fp) {
		a.known.Touch(fp)
		return true, nil
	}
	if a.opts.AutoYes {
		a.known.AddLabeled(fp, name, label)
		fmt.Printf("[auto-trust] new controller %q paired: %s\n", name, fp)
		a.logSessionEvent(firstAudit(scopes), eventlog.Event{Type: "trust", PeerFP: fp, PeerName: name, Detail: label, Decision: "auto-trust"})
		a.notifyTrustChanged(fp, name, "granted")
		return true, nil
	}
	var (
		paired bool
		err    error
	)
	if firstAudit(scopes).grantID != "" {
		paired, err = a.console.AskPairNonBlocking(fp, name, label)
	} else {
		paired, err = a.console.AskPair(fp, name, label)
	}
	if paired {
		a.known.AddLabeled(fp, name, label)
		fmt.Printf("[paired] controller %q trusted via console: %s\n", name, fp)
		a.logSessionEvent(firstAudit(scopes), eventlog.Event{Type: "trust", PeerFP: fp, PeerName: name, Detail: label, Decision: "console"})
		a.notifyTrustChanged(fp, name, "granted")
		return true, nil
	}
	return false, err
}

func (a *Agent) pairingURL(fp, name, label string) string {
	portal, _ := config.Setting("portal")
	if portal == "" {
		return ""
	}
	q := url.Values{"device": {a.DeviceID()}, "fp": {fp}}
	if name != "" {
		q.Set("name", name)
	}
	if label != "" {
		q.Set("label", label)
	}
	return strings.TrimRight(portal, "/") + "/#pair?" + q.Encode()
}

func (a *Agent) trustedControllers() []console.TrustedController {
	out := []console.TrustedController{}
	for _, p := range a.known.List() {
		ls := ""
		if !p.LastSeen.IsZero() {
			ls = p.LastSeen.Format(time.RFC3339)
		}
		out = append(out, console.TrustedController{FP: p.Fingerprint, Name: p.Name, Label: p.Label, LastSeen: ls})
	}
	return out
}

type peerRead struct {
	msg protocol.Message
	err error
}

// watchPeer reads the next control message while a command runs, cancelling ctx
// on EOF or KindCancel; the request loop takes its next message from the returned chan.
func watchPeer(conn io.Reader, cancel context.CancelFunc) <-chan peerRead {
	ch := make(chan peerRead, 1)
	go func() {
		m, err := protocol.ReadMessage(conn)
		ch <- peerRead{msg: m, err: err}
		if err != nil || m.Kind == protocol.KindCancel {
			cancel()
		}
	}()
	return ch
}

func (a *Agent) serve(conn *tls.Conn, fp, peerName string, caps sessionauth.Capabilities) {
	a.serveAuthorized(conn, fp, peerName, caps, nil)
}

type fileOpSpec struct {
	policyKind policy.Kind
	verb       string
	actionName string
	handle     func(*tls.Conn, protocol.Message, string)
}

var fileOpSpecs = map[string]fileOpSpec{
	protocol.KindFilePut:   {policy.KindWrite, "PUT", "write", server.HandleFilePut},
	protocol.KindFileGet:   {policy.KindRead, "GET", "read", server.HandleFileGet},
	protocol.KindFileRead:  {policy.KindRead, "READ", "read", server.HandleFileRead},
	protocol.KindFileEdit:  {policy.KindWrite, "EDIT", "write", server.HandleFileEdit},
	protocol.KindFileWrite: {policy.KindWrite, "WRITE", "write", server.HandleFileWrite},
}

func (a *Agent) doFileOp(conn *tls.Conn, fp, peerName string, m protocol.Message, spec fileOpSpec, audit sessionAudit, check func() bool) {
	ok, decision, root := a.gateFile(policy.Request{Kind: spec.policyKind, Path: m.Path, Peer: fp}, check, audit.workspaceCheck)
	if ok && !checksPass([]func() bool{check, audit.workspaceCheck}) {
		ok, decision = false, "delegation inactive"
	}
	a.logSessionEvent(audit, eventlog.Event{Type: "file", PeerFP: fp, PeerName: peerName, Detail: spec.verb + " " + m.Path, Decision: decision})
	if !ok {
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindReject, Reason: spec.actionName + " denied by device policy: " + m.Path})
		return
	}
	spec.handle(conn, m, root)
}

func (a *Agent) serveAuthorized(conn *tls.Conn, fp, peerName string, caps sessionauth.Capabilities, check func() bool, scopes ...sessionAudit) {
	audit := firstAudit(scopes)
	var pending <-chan peerRead
	rejectReq := func(m protocol.Message, logReason, wireReason string) {
		a.logSessionEvent(audit, rejectedRequestEvent(fp, peerName, m, logReason))
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindReject, Reason: wireReason})
	}
	for {
		var (
			m   protocol.Message
			err error
		)
		if pending != nil {
			r := <-pending
			pending, m, err = nil, r.msg, r.err
		} else {
			m, err = protocol.ReadMessage(conn)
		}
		if err != nil {
			return
		}
		if audit.workspaceCheck != nil && (m.Kind != protocol.KindWorkspace || !audit.workspaceCheck()) {
			a.logSessionEvent(audit, rejectedRequestEvent(fp, peerName, m, "workspace access inactive"))
			rejectHandshake(conn, protocol.Message{Kind: protocol.KindReject, Reason: "workspace connection access inactive or request outside workspace protocol"})
			return
		}
		if audit.sessionCheck != nil && !audit.sessionCheck() {
			rejectReq(m, "session access inactive", "session access inactive")
			return
		}
		if check != nil && !check() {
			rejectReq(m, "delegation inactive", "delegation inactive")
			return
		}
		if audit.execOnly != "" && !scopedRequestAllowed(m, audit.execOnly) {
			rejectReq(m, "scoped token allows only its one command", "scoped token: only the exact command it was issued for may run")
			continue
		}
		if check != nil && (m.Kind == protocol.KindWorkspace || m.Kind == protocol.KindExecAsync || m.Kind == protocol.KindExecPoll || (m.Kind == protocol.KindExec && !m.OneShot)) {
			rejectReq(m, "delegated execution requires a synchronous one-shot command", "delegated execution requires a synchronous one-shot command")
			continue
		}
		if m.Kind == protocol.KindWorkspace && a.handleWorkspace(conn, fp, peerName, &m, caps, audit) {
			continue
		}
		if required := requiredCapability(m.Kind); required != 0 && !caps.Has(required) {
			msg := "session capability denied: " + required.String()
			rejectReq(m, msg, msg)
			continue
		}
		if spec, ok := fileOpSpecs[m.Kind]; ok {
			a.doFileOp(conn, fp, peerName, m, spec, audit, check)
			continue
		}
		switch m.Kind {
		case protocol.KindDesktop:
			pending = a.doDesktop(conn, fp, peerName, m, audit, check)
		case protocol.KindExec:
			pending = a.doExecAuthorized(conn, fp, peerName, m, audit, check)
		case protocol.KindCancel:
		case protocol.KindExecAsync:
			a.doExecAsync(conn, fp, peerName, m)
		case protocol.KindExecPoll:
			a.doExecPoll(conn, fp, peerName, m, audit)
		case protocol.KindLogs:
			ok, decision := a.gateDataCapability(capabilityReadEventLog, fp, check)
			if ok && !checksPass([]func() bool{check, audit.workspaceCheck}) {
				ok, decision = false, "delegation inactive"
			}
			a.logSessionEvent(audit, eventlog.Event{
				Type: "logs", PeerFP: fp, PeerName: peerName, Detail: "read event log", Decision: decision,
			})
			if !ok {
				protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindReject, Reason: "event log access denied by device policy"})
				continue
			}
			a.doLogs(conn, m)
		case protocol.KindStatus:
			if audit.grantID != "" {
				a.logSessionEvent(audit, eventlog.Event{Type: "status", PeerFP: fp, PeerName: peerName, Decision: "accepted"})
			}
			protocol.WriteMessage(conn, a.status())
		default:
			protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: "unknown request: " + m.Kind})
			return
		}
	}
}

func (a *Agent) status() protocol.Message {
	return protocol.Message{
		Kind: protocol.KindStatus, Name: a.opts.Name, Version: a.opts.Version, ConsoleMode: string(a.engine.Mode()),
	}
}

func requiredCapability(kind string) sessionauth.Capabilities {
	switch kind {
	case protocol.KindExec, protocol.KindExecAsync, protocol.KindExecPoll, protocol.KindDesktop:
		return sessionauth.Exec
	case protocol.KindFileGet, protocol.KindFileRead:
		return sessionauth.Read
	case protocol.KindFilePut, protocol.KindFileEdit, protocol.KindFileWrite:
		return sessionauth.Write
	case protocol.KindLogs:
		return sessionauth.Logs
	default:
		return 0
	}
}

func (a *Agent) doExec(conn *tls.Conn, fp, peerName string, m protocol.Message, checks ...func() bool) <-chan peerRead {
	return a.doExecAuthorized(conn, fp, peerName, m, sessionAudit{}, checks...)
}

func (a *Agent) doExecAuthorized(conn *tls.Conn, fp, peerName string, m protocol.Message, audit sessionAudit, checks ...func() bool) <-chan peerRead {
	kind := policy.KindExec
	// Desktop screenshots do not use elevation; keep them in normal exec policy.
	if m.Elevate && !server.IsDesktopCapture(m.Command) {
		kind = policy.KindExecElevated
	}
	var via elevate.Kind
	if m.Elevate && m.Via != "" {
		parsed, err := elevate.ParseKind(m.Via)
		if err != nil {
			protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: err.Error()})
			return nil
		}
		via = parsed
	}

	ok, decision := a.gate(policy.Request{Kind: kind, Cmd: m.Command, Cwd: m.Cwd, Peer: fp, Via: string(via)}, checks...)
	if ok && !checksPass(checks) {
		ok, decision = false, "delegation inactive"
	}
	if !ok {
		a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: m.Command, Cwd: m.Cwd, Decision: decision, Via: string(via)})
		reason := "command denied by device policy: " + m.Command
		if kind == policy.KindExecElevated {
			reason = "elevated command denied by device policy: " + policy.CommandPattern(m.Command) +
				" (elevated commands need their own rule; bypass mode does not cover them" +
				" until this device's elevation channel is switched on)"
		}
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindReject, Reason: reason})
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pending := watchPeer(conn, cancel)

	spill := server.NewSpill(server.FrameWriter(conn, protocol.FrameStdout), m.SpillAfter)
	out := io.Writer(spill)
	var permissionOutput *androidPermissionWriter
	if runtime.GOOS == "android" && !m.Elevate {
		permissionOutput = &androidPermissionWriter{out: out, command: m.Command}
		out = permissionOutput
	}
	var (
		code           int
		err            error
		ranVia         elevate.Kind
		desktopSession *uint32
	)
	ctx = desktop.WithSessionObserver(ctx, func(id uint32) { desktopSession = &id })
	switch {
	case m.Elevate:
		if handled, sCode, sErr := server.RunScreenshotWith(ctx, m.Command, out, desktopCaptureHooks()); handled {
			code, err = sCode, sErr
			break
		}
		handled, vVia, vCode, vErr := androidverb.Dispatch(ctx, m.Command, via, a.elevator, out)
		if handled {
			ranVia, code, err = vVia, vCode, vErr
		} else {
			ranVia, code, err = a.elevator.Run(ctx, via, m.Command, m.Cwd, out)
		}
		if err != nil {
			a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: m.Command, Cwd: m.Cwd, Decision: decision, Via: string(via)})
			spill.Close()
			protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: err.Error()})
			return pending
		}
	default:
		if handled, pairCode, pairErr := a.runADBPair(m.Command, out); handled {
			code, err = pairCode, pairErr
		} else if handled, builtinCode, builtinErr := server.RunBuiltin(m.Command, out); handled {
			code, err = builtinCode, builtinErr
		} else if verb, needsElevate := androidverb.NeedsElevation(runtime.GOOS, m.Command); needsElevate {
			code, err = -1, fmt.Errorf("%q is a wanctl verb and only runs elevated: add --elevate (and turn on 提权通道 on the device)", verb)
		} else if m.OneShot {
			code, err = server.RunOneShotContext(ctx, a.opts.Shell, m.Command, m.Cwd, out)
		} else {
			var serr error
			code, err, serr = a.execInSession(ctx, fp, m, out)
			if serr != nil {
				spill.Close()
				protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: serr.Error()})
				return pending
			}
		}
	}
	if permissionOutput != nil && permissionOutput.denied && (code != 0 || err != nil) && ctx.Err() == nil {
		err = errors.New(androidPermissionHint)
	}
	if err != nil {
		if ctx.Err() != nil && !errors.Is(err, server.ErrSessionCancelled) {
			err = fmt.Errorf("command cancelled by the controller")
		}
		a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: m.Command, Cwd: m.Cwd, Decision: decision, Via: string(ranVia), DesktopSession: desktopSession})
		if code == 0 {
			code = -1
		}
		a.notifyExecFinished(m.Command, m.Cwd, peerName, code)
		spillPath, spilled, kept := spill.Close()
		protocol.WriteMessage(conn, protocol.Message{
			Kind: protocol.KindError, Reason: err.Error(),
			Path: spillPath, Size: spilled, SpillKept: kept,
		})
		return pending
	}
	a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: m.Command, Cwd: m.Cwd, Decision: decision, Exit: &code, Via: string(ranVia), DesktopSession: desktopSession})
	a.notifyExecFinished(m.Command, m.Cwd, peerName, code)
	spillPath, spilled, kept := spill.Close()
	protocol.WriteMessage(conn, protocol.Message{
		Kind: protocol.KindExit, Code: code, ElevatedVia: string(ranVia),
		Path: spillPath, Size: spilled, SpillKept: kept,
	})
	return pending
}

func (a *Agent) doExecAsync(conn *tls.Conn, fp, peerName string, m protocol.Message) {
	ok, decision := a.gate(policy.Request{Kind: policy.KindExec, Cmd: m.Command, Cwd: m.Cwd, Peer: fp})
	if !ok {
		a.log.Append(eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: "[async] " + m.Command, Cwd: m.Cwd, Decision: decision})
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindReject, Reason: "command denied by device policy: " + m.Command})
		return
	}
	id, err := a.jobs.start(fp, a.opts.Shell, m.Command, m.Cwd)
	if err != nil {
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: err.Error()})
		return
	}
	a.log.Append(eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: "[async " + id + "] " + m.Command, Cwd: m.Cwd, Decision: decision})
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK, JobID: id})
}

func (a *Agent) doExecPoll(conn *tls.Conn, fp, peerName string, m protocol.Message, audit sessionAudit) {
	j := a.jobs.getFor(m.JobID, fp)
	if j == nil {
		if a.jobs.get(m.JobID) != nil {
			a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: "[poll " + m.JobID + "]", Decision: "denied: job belongs to another controller"})
		}
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: "unknown or expired job: " + m.JobID})
		return
	}
	newOut, total, done, code := j.snapshot(m.Offset)
	if len(newOut) > 0 {
		protocol.WriteFrame(conn, protocol.FrameStdout, newOut)
	}
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExit, Offset: total, Running: !done, Code: code})
}

func logsFilter(m protocol.Message) eventlog.Filter {
	f := eventlog.Filter{Type: m.LogType, Grep: m.Grep, Limit: int(m.Limit)}
	if m.Since != "" {
		if ts, err := time.Parse(time.RFC3339, m.Since); err == nil {
			f.Since = ts
		}
	}
	return f
}

func (a *Agent) doLogs(conn *tls.Conn, m protocol.Message) {
	events, err := a.log.Read(logsFilter(m))
	if err != nil {
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: err.Error()})
		return
	}
	out := server.FrameWriter(conn, protocol.FrameStdout)
	for _, e := range events {
		b, _ := json.Marshal(e)
		out.Write(append(b, '\n'))
	}
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExit, Code: 0})
}

// Mode reports the agent's effective policy mode.
func (a *Agent) Mode() policy.Mode { return a.engine.Mode() }

func httpBase(relayURL string) string {
	b, err := config.RelayHTTPOrigin(relayURL)
	if err != nil {
		return strings.TrimRight(relayURL, "/")
	}
	return b
}

func (a *Agent) deregisterHTTP(base string) {
	a.closeAllLAN()
	qv := url.Values{"device": {a.DeviceID()}}
	if a.inst != "" {
		qv.Set("inst", a.inst)
	}
	req, err := http.NewRequest("POST", base+"/h/deregister?"+qv.Encode(), nil)
	if err != nil {
		return
	}
	admission.SetBearer(req, a.opts.Token)
	if resp, err := (&http.Client{Transport: relayhttp.Shared(), Timeout: 3 * time.Second}).Do(req); err == nil {
		resp.Body.Close()
	}
}

type httpPollResult struct {
	status            int
	msg               sessionauth.Open
	ordered, windowed bool
}

// pollHTTP owns one request, including its body. A node change or shutdown
// must interrupt a stalled read, but receiving headers is not completion.
func (a *Agent) pollHTTP(ctx context.Context, hc *http.Client, base string, q url.Values) (httpPollResult, error) {
	var watcher sync.WaitGroup
	defer watcher.Wait() // A retired poll must not consume the next switch.
	pollCtx, cancelPoll := context.WithCancel(ctx)
	defer cancelPoll()
	req, err := http.NewRequestWithContext(pollCtx, http.MethodGet, base+"/h/poll?"+q.Encode(), nil)
	if err != nil {
		return httpPollResult{}, err
	}
	admission.SetBearer(req, a.opts.Token)
	if a.pollWake != nil {
		watcher.Go(func() {
			select {
			case <-a.pollWake:
				cancelPoll()
			case <-pollCtx.Done():
			}
		})
	}
	resp, err := hc.Do(req)
	if err != nil {
		return httpPollResult{}, err
	}
	defer resp.Body.Close()

	result := httpPollResult{status: resp.StatusCode}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.StatusCode == http.StatusNoContent {
		return result, nil
	}
	if err := httpconn.DecodeControl(resp.Body, limits.RelayControlBodyBytes, &result.msg); err != nil {
		return httpPollResult{}, err
	}
	if err := pollCtx.Err(); err != nil {
		return httpPollResult{}, err
	}
	result.ordered = resp.Header.Get(httpconn.UpSeqCapabilityHeader) == "1"
	result.windowed = resp.Header.Get(httpconn.DownWindowCapabilityHeader) == "4"
	return result, nil
}

func (a *Agent) runHTTP(ctx context.Context) error {
	defer a.closeAllLAN()
	base := httpBase(a.currentRelayURL())
	fmt.Printf("wanctl agent %q online via %s (http transport)\n  fingerprint: %s\n", a.opts.Name, base, a.id.Fingerprint)
	hc := &http.Client{Transport: relayhttp.Shared(), Timeout: 35 * time.Second}
	q := url.Values{"device": {a.DeviceID()}, "device_id": {a.DeviceID()}, "name": {a.opts.Name}, "fp": {a.id.Fingerprint}, "inst": {a.inst}, "delegation": {"1"}, "scoped_exec": {"1"}}
	if platform := a.extensions.desktop.platform(ctx); platform != "" {
		q.Set("desktop_synthetic", platform)
	}
	backoff := a.httpPollBackoff
	if backoff <= 0 {
		backoff = 2 * time.Second
	}
	failures := 0
	var offlineSince time.Time
	var lastErrReason string
	report := func(format string, args ...any) {
		if failures == 1 || failures%30 == 0 {
			fmt.Fprintf(os.Stderr, "wanctl: "+format+" (%d consecutive)\n", append(args, failures)...)
		}
	}
	for {
		// Drain stale notifications before reading the current node. A switch
		// after that read must wake this poll.
		select {
		case <-a.pollWake:
		default:
		}
		nextBase := httpBase(a.currentRelayURL())
		if nextBase != base {
			a.deregisterHTTP(base)
			base = nextBase
			failures = 0
			offlineSince = time.Time{}
			lastErrReason = ""
			fmt.Printf("wanctl agent %q switched relay to %s (http transport)\n", a.opts.Name, base)
		}
		if ctx.Err() != nil {
			a.deregisterHTTP(base)
			return nil
		}
		for k, v := range a.versionFields() {
			q.Set(k, v)
		}
		poll, err := a.pollHTTP(ctx, hc, base, q)
		if ctx.Err() != nil {
			a.deregisterHTTP(base)
			return nil
		}
		if httpBase(a.currentRelayURL()) != base {
			continue
		}
		if err != nil {
			if failures == 0 {
				offlineSince = time.Now()
				lastErrReason = classifyReconnectReason(err)
			}
			failures++
			report("relay poll failed: %s", classifyReconnectReason(err))
			sleepCtx(ctx, backoff)
			continue
		}
		if poll.status == http.StatusUnauthorized {
			a.closeAllLAN()
			a.RecordLifecycle(metrics.LifecycleEvent{ReconnectReason: "401"})
			return fmt.Errorf("relay rejected token (401)")
		}
		if poll.status == http.StatusForbidden {
			a.closeAllLAN()
			if failures == 0 {
				offlineSince = time.Now()
				lastErrReason = "http_403"
			}
			failures++
			report("relay poll returned HTTP %d", poll.status)
			sleepCtx(ctx, backoff)
			continue
		}
		if poll.status == http.StatusConflict {
			a.closeAllLAN()
			a.RecordLifecycle(metrics.LifecycleEvent{ReconnectReason: "409"})
			return fmt.Errorf("another wanctl agent instance registered this device name; this instance is standing down")
		}
		if poll.status < 200 || poll.status > 299 {
			if failures == 0 {
				offlineSince = time.Now()
				lastErrReason = fmt.Sprintf("http_%d", poll.status)
			}
			failures++
			report("relay poll returned HTTP %d", poll.status)
			sleepCtx(ctx, backoff)
			continue
		}
		if failures > 0 {
			fmt.Fprintf(os.Stderr, "wanctl: relay poll recovered after %d consecutive failures\n", failures)
			offlineMS := time.Since(offlineSince).Milliseconds()
			if lastErrReason == "" {
				lastErrReason = "unknown"
			}
			a.RecordLifecycle(metrics.LifecycleEvent{
				ReconnectReason:   lastErrReason,
				OfflineDurationMS: offlineMS,
			})
			failures = 0
			offlineSince = time.Time{}
			lastErrReason = ""
		}
		msg := poll.msg
		sessionBase := base
		switch msg.Op {
		case "lan_open":
			a.spawn(func() { a.handleLANOpen(ctx, sessionBase, msg) })
		case "lan_revoke":
			a.revokeLANDirect(msg)
		default:
			if msg.ValidFor(a.DeviceID()) {
				a.spawn(func() { a.serveSessionHTTP(ctx, sessionBase, msg, poll.ordered, poll.windowed) })
			}
		}
	}
}

func (a *Agent) serveSessionHTTP(ctx context.Context, base string, open sessionauth.Open, ordered, windowed bool) {
	nc, err := httpconn.Dial(ctx, base, open.Session, "agent", a.opts.Token)
	if err != nil {
		return
	}
	if ordered {
		httpconn.MarkOrdered(nc)
	}
	if windowed {
		httpconn.MarkWindow(nc)
	}
	a.handleSessionAt(ctx, nc, base, open)
}

func (a *Agent) execInSession(ctx context.Context, fp string, m protocol.Message, out io.Writer) (code int, err, serr error) {
	for attempt := 0; ; attempt++ {
		sess, sessErr := a.session(fp)
		if sessErr != nil {
			return -1, nil, sessErr
		}
		code, err = sess.ExecInDirContext(ctx, m.Command, m.Cwd, out)
		if sess.Closed() {
			a.dropSession(fp, sess)
		}
		// Only ErrSessionUnusable guarantees nothing was submitted and may retry once.
		if errors.Is(err, server.ErrSessionUnusable) && attempt == 0 {
			continue
		}
		return code, err, nil
	}
}

func (a *Agent) dropSession(fp string, sess *server.ShellSession) {
	a.sessMu.Lock()
	if a.sessions[fp] == sess {
		delete(a.sessions, fp)
	}
	a.sessMu.Unlock()
	sess.Close()
}

func (a *Agent) session(fp string) (*server.ShellSession, error) {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	if sess, ok := a.sessions[fp]; ok && !sess.Closed() {
		return sess, nil
	}
	sess, err := server.NewShellSession(a.opts.Shell)
	if err != nil {
		return nil, err
	}
	a.sessions[fp] = sess
	return sess, nil
}

func consoleRPCResult(kind string, err error) protocol.Message {
	resp := protocol.Message{Kind: kind}
	if err != nil {
		resp.Data, _ = json.Marshal(err.Error())
	}
	return resp
}

// handleConsoleRPC dispatches one console RPC message without performing I/O on conn.
func (a *Agent) handleConsoleRPC(msg protocol.Message) protocol.Message {
	switch msg.Kind {
	case protocol.KindADBPair:
		if msg.PairPort < 1 || msg.PairPort > 65535 || len(msg.PairCode) != 6 || strings.TrimFunc(msg.PairCode, isDigit) != "" {
			return protocol.Message{Kind: protocol.KindError, Reason: "invalid pairing port or six-digit code"}
		}
		_, _, err := a.runADBPair(fmt.Sprintf("adb-pair %d %s", msg.PairPort, msg.PairCode), io.Discard)
		if a.log != nil {
			exit := 0
			if err != nil {
				exit = -1
			}
			a.log.Append(eventlog.Event{Type: "exec", Detail: fmt.Sprintf("adb-pair %d [redacted]", msg.PairPort), Decision: "console", Exit: &exit})
		}
		if err != nil {
			return protocol.Message{Kind: protocol.KindError, Reason: strings.ReplaceAll(err.Error(), msg.PairCode, "[redacted]")}
		}
		return protocol.Message{Kind: protocol.KindADBPair}

	case protocol.KindConsoleState:
		snap := a.console.State()
		snap.ADB = a.adbLink()
		data, _ := json.Marshal(snap)
		return protocol.Message{Kind: protocol.KindConsoleState, Data: json.RawMessage(data)}

	case protocol.KindDecide:
		verdict := "ok"
		if !a.console.Decide(msg.ApprovalID, msg.Verdict) {
			verdict = "not-found"
		}
		return protocol.Message{Kind: protocol.KindDecide, Verdict: verdict}

	case protocol.KindRuleAdd:
		if policy.Kind(msg.RuleKind) == policy.KindNetworkConnect {
			return consoleRPCResult(protocol.KindRuleAdd, errors.New("network.connect requires approval on the device"))
		}
		return consoleRPCResult(protocol.KindRuleAdd, a.console.AddRule(policy.Rule{
			Kind: policy.Kind(msg.RuleKind), Pattern: msg.Pattern, Dir: msg.Dir, Scope: policy.Scope(msg.Scope),
		}))

	case protocol.KindRuleRm:
		return consoleRPCResult(protocol.KindRuleRm, a.console.RemoveRule(msg.Index))

	case protocol.KindModeSet:
		a.console.SetMode(policy.Mode(msg.ConsoleMode))
		return protocol.Message{Kind: protocol.KindModeSet}

	case protocol.KindPairDecide:
		if !a.console.DecidePair(msg.FP, msg.Verdict == "y") {
			return consoleRPCResult(protocol.KindPairDecide, errors.New("no such pending pairing"))
		}
		return protocol.Message{Kind: protocol.KindPairDecide}

	case protocol.KindTrustRevoke:
		removedPortalAdmin := false
		if a.portalAdmins != nil && a.portalAdmins.Contains(msg.FP) {
			if err := a.portalAdmins.Remove(msg.FP); err != nil {
				return consoleRPCResult(protocol.KindTrustRevoke, err)
			}
			removedPortalAdmin = true
		}
		if err := a.known.Remove(msg.FP); err != nil {
			if removedPortalAdmin {
				_ = a.portalAdmins.Add(msg.FP)
			}
			return consoleRPCResult(protocol.KindTrustRevoke, err)
		}
		a.console.Notify()
		a.notifyTrustChanged(msg.FP, "", "revoked")
		a.revokeLANForFP(msg.FP)
		return protocol.Message{Kind: protocol.KindTrustRevoke}

	case protocol.KindTimeoutSet:
		applied := a.console.SetTimeout(time.Duration(msg.TimeoutSec) * time.Second)
		return protocol.Message{Kind: protocol.KindTimeoutSet, TimeoutSec: int(applied / time.Second)}

	case protocol.KindLogs:
		if a.log == nil {
			return protocol.Message{Kind: protocol.KindLogs, Data: json.RawMessage("[]")}
		}
		events, err := a.log.Read(logsFilter(msg))
		if err != nil {
			return consoleRPCResult(protocol.KindError, err)
		}
		if events == nil {
			events = []eventlog.Event{}
		}
		data, _ := json.Marshal(events)
		return protocol.Message{Kind: protocol.KindLogs, Data: json.RawMessage(data)}

	case protocol.KindApprovalPush:
		return a.approvalPush(msg.Data)

	case protocol.KindGrantOnce:
		return a.grantOnce(msg)

	default:
		return protocol.Message{Kind: protocol.KindError, Data: json.RawMessage(`"unknown RPC kind"`)}
	}
}

// pumpApprovalNotifs forwards console state changes as KindApprovalNotif frames
// until ctx is cancelled or a send fails.
func pumpApprovalNotifs(ctx context.Context, changes <-chan struct{}, svc *console.Service, send func(protocol.Message) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-changes:
			if !ok {
				return
			}
			// Push the full console State so the portal/SPA can re-render the
			// pending list, rules, and mode — including when the pending set
			// becomes empty (a resolved approval must clear from the UI).
			data, _ := json.Marshal(svc.State())
			if send(protocol.Message{Kind: protocol.KindApprovalNotif, Data: json.RawMessage(data)}) != nil {
				return
			}
		}
	}
}

// serveConsole handles an E2E console session with a portal. All writes go
// through a single write mutex so async approval notifications and RPC
// responses never interleave on the wire.
func (a *Agent) serveConsole(ctx context.Context, conn net.Conn) {
	// Derive a per-session context so the pump goroutine exits when this
	// session ends, regardless of the long-lived agent Run context.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wmu sync.Mutex
	send := func(m protocol.Message) error {
		wmu.Lock()
		defer wmu.Unlock()
		return protocol.WriteMessage(conn, m)
	}

	// Push approval notifications asynchronously.
	ch, unsub := a.console.Subscribe()
	defer unsub()
	a.spawn(func() { pumpApprovalNotifs(ctx, ch, a.console, send) })

	// On an approval phone this session also carries the owner's decisions
	// back to the portal, starting with any it has not settled yet.
	if a.phone != nil {
		detach := a.phone.attach(send)
		defer detach()
	}

	// Speak the same framed protocol the controller/portal uses (the hello/OK
	// handshake in handleSession was framed too) — NOT raw json.Encoder.
	for {
		msg, err := protocol.ReadMessage(conn)
		if err != nil {
			return
		}
		if msg.Kind == protocol.KindPackageInstall {
			updates := make(chan protocol.InstallProgress, 8)
			resp, work := a.beginInstall(msg, func(p protocol.InstallProgress) {
				select {
				case updates <- p:
				default:
				}
			})
			_ = send(resp)
			if work != nil {
				a.spawn(func() { defer close(updates); work() })
				a.spawn(func() {
					for {
						select {
						case <-ctx.Done():
							return
						case p, ok := <-updates:
							if !ok {
								return
							}
							if send(installMessage(p)) != nil {
								return
							}
						}
					}
				})
			}
			continue
		}
		resp := a.handleConsoleRPC(msg)
		// Audit who decided remotely (spec: approver=portal:<email>).
		if msg.Kind == protocol.KindDecide && msg.Approver != "" && resp.Kind != protocol.KindError {
			a.log.Append(eventlog.Event{Type: "connect", Detail: "remote decision " + msg.Verdict + " by " + msg.Approver})
		}
		_ = send(resp)
	}
}

// runConsolePrompt is a local CLI front-end for approval requests. It runs in a
// goroutine when the agent is launched in an interactive terminal. Only
// ordinary console decisions are shared with Portal. Desktop consent stays
// on the separate one-shot local channel on both carriers.
func (a *Agent) runConsolePrompt(ctx context.Context) {
	var ch <-chan struct{}
	if a.opts.Transport != "http" {
		changes, unsub := a.console.Subscribe()
		defer unsub()
		ch = changes
	}
	for {
		select {
		case <-ctx.Done():
			return
		case p := <-a.extensions.desktop.prompts:
			p.ask(os.Stdin, os.Stdout)
			continue
		case _, ok := <-ch:
			if !ok {
				return
			}
		}
		snap := a.console.State()
		for _, p := range snap.Pending {
			fmt.Print(approvalPrompt(p))
			var line string
			fmt.Scanln(&line)
			// console.Decide speaks the y/a/g/n vocabulary directly; anything
			// else (incl. empty) maps to deny.
			verdict := strings.TrimSpace(strings.ToLower(line))
			if verdict == "" {
				verdict = "n"
			}
			a.console.Decide(p.ID, verdict)
		}
	}
}

// approvalPrompt is what the device's own terminal shows for a pending request.
// The command is the controller's text, and a terminal would act on control
// characters in it — enough to show one command while the owner approves
// another — so they are made visible.
func approvalPrompt(p console.Pending) string {
	return "\n--- approval request ---\n" +
		"ID:  " + p.ID + "\n" +
		"Cmd: " + termsafe.Escape(p.Cmd) + "\n" +
		"Allow? [y] once  [a] remember dir  [g] remember global  [n] deny: "
}

// peerText is a controller's self-description with control characters
// removed: line breaks and tabs become spaces, everything else is dropped, and
// so is anything that is not UTF-8.
func peerText(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s))
}

// Busy reports whether restarting would interrupt active work (not idle shells/consoles).
func (a *Agent) Busy() bool {
	if a.desktop.Busy() || a.extensions.desktop.active.Load() > 0 || a.workspacesBusy() {
		return true
	}
	a.sessMu.Lock()
	for _, sess := range a.sessions {
		if !sess.Closed() && sess.Running() {
			a.sessMu.Unlock()
			return true
		}
	}
	a.sessMu.Unlock()
	if a.jobs != nil && a.jobs.runningCount() > 0 {
		return true
	}
	return a.awaitingOwner()
}

func (a *Agent) awaitingOwner() bool {
	if a.console == nil {
		return false
	}
	st := a.console.State()
	return len(st.Pending) > 0 || len(st.PendingPairings) > 0
}

// isPowerShell reports whether the resolved session shell is a PowerShell.
func isPowerShell(shell string) bool {
	s := strings.ToLower(shell)
	return strings.Contains(s, "powershell") || strings.Contains(s, "pwsh")
}

// DeviceID is the persistent routing identity. The fallback is only for embedded
// agents constructed without New (including legacy protocol tests).
func (a *Agent) DeviceID() string {
	if a.deviceID != "" {
		return a.deviceID
	}
	return a.opts.Name
}

// InstalledVersion returns the agent's current or newly installed release version.
func (a *Agent) InstalledVersion() string {
	a.installMu.Lock()
	defer a.installMu.Unlock()
	if a.installVersion != "" {
		return a.installVersion
	}
	return a.opts.Version
}
