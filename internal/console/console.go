// Package console is the transport-neutral device console: a policy.Approver
// backed by a pending-approval queue plus rule/mode/log accessors. The agent
// uses it both as its approver and as the backend for remote (portal) console
// sessions. The CLI terminal and a remote portal feed decisions into the same
// queue — first answer wins.
package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"wanctl/internal/eventlog"
	"wanctl/internal/policy"
)

// Info is static device identity shown in the console.
type Info struct {
	Platform    string `json:"platform,omitempty"`
	ADBPair     bool   `json:"adb_pair,omitempty"`
	Device      string `json:"device"`
	Fingerprint string `json:"fingerprint"`
	Relay       string `json:"relay"`
}

// Pending is one approval awaiting a decision (JSON-safe view).
type Pending struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"`
	Cmd     string    `json:"cmd"`
	Path    string    `json:"path"`
	Cwd     string    `json:"cwd"`
	Peer    string    `json:"peer"`
	Created time.Time `json:"created"`
}

// PendingPairing is an unknown controller awaiting a trust decision (TOFU),
// surfaced to the portal so a human approves it on the web instead of at the
// device terminal.
type PendingPairing struct {
	FP      string    `json:"fp"`
	Name    string    `json:"name"`
	Label   string    `json:"label"` // controller's self-description (who/why)
	Created time.Time `json:"created"`
}

// TrustedController is one already-trusted controller, shown so the owner can
// revoke it.
type TrustedController struct {
	FP       string `json:"fp"`
	Name     string `json:"name"`
	Label    string `json:"label"`
	LastSeen string `json:"last_seen"`
}

// State is a full snapshot for a console front-end.
type State struct {
	Info            Info                `json:"info"`
	Mode            policy.Mode         `json:"mode"`
	Rules           []policy.Rule       `json:"rules"`
	Pending         []Pending           `json:"pending"`
	PendingPairings []PendingPairing    `json:"pending_pairings"`
	Trusted         []TrustedController `json:"trusted"`
	// ADB is the Android agent's adb elevation link, for the portal's ADB
	// card; absent on other platforms and from agents before v0.20.2.
	ADB *ADBLink `json:"adb,omitempty"`
}

// ADBLink is the adb elevation channel's state as the device last probed it:
// "off" (提权通道 switched off in the app), or one of elevate's Link states
// (connected, no_port, unpaired, confirm, error).
type ADBLink struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

type pending struct {
	ctx     context.Context
	view    Pending
	decided chan policy.Decision
}

type pendingPair struct {
	view    PendingPairing
	decided chan struct{} // closed once a verdict is recorded
	trust   bool          // valid after decided is closed
	expires time.Time     // TTL for retroactive approval (URL flow)
}

const (
	pairTTL          = 5 * time.Minute  // undecided pairing and uncollected approval TTL
	maxPendingPairs  = 16               // cap waiting fingerprints to prevent memory/notify flood
	pairNotifyWindow = 30 * time.Minute // per-fingerprint & global pairing push rate window
	DefaultTimeout   = 60 * time.Second
	MinTimeout       = 10 * time.Second
	MaxTimeout       = 10 * time.Minute
)

// ErrTooManyPairings is returned when maxPendingPairs requests are already waiting.
var ErrTooManyPairings = errors.New("too many pairing requests are already waiting for the device owner; try again later")

// Service is the queue-backed console + approver.
type Service struct {
	engine  *policy.Engine
	log     *eventlog.Logger
	info    Info
	timeout time.Duration

	mu        sync.Mutex
	pend      map[string]*pending
	pairs     map[string]*pendingPair // keyed by controller fingerprint
	subs      map[chan struct{}]struct{}
	trustedFn func() []TrustedController           // supplies the trusted-controller list (set by the agent)
	pendingFn func(Pending)                        // best-effort observer; never runs on the approval path
	pairingFn func(PendingPairing)                 // best-effort observer; called only for a new pairing entry
	notified  map[string]time.Time                 // fingerprints recently reported to pairingFn (pairNotifyWindow)
	after     func(time.Duration) <-chan time.Time // optional timer seam for tests; nil uses time.After
}

// SetAfter installs a timer function used by Ask to wait for approval expiry
// (nil restores time.After). Intended for deterministic tests.
func (s *Service) SetAfter(fn func(time.Duration) <-chan time.Time) {
	s.mu.Lock()
	s.after = fn
	s.mu.Unlock()
}

// SetTimeout updates and returns the approval wait (0 -> DefaultTimeout, clamped to [MinTimeout, MaxTimeout]).
func (s *Service) SetTimeout(d time.Duration) time.Duration {
	if d == 0 {
		d = DefaultTimeout
	}
	d = min(max(d, MinTimeout), MaxTimeout)
	s.mu.Lock()
	s.timeout = d
	s.mu.Unlock()
	return d
}

// Timeout reports the current approval wait.
func (s *Service) Timeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timeout
}

// SetTrustedSource installs a callback returning the currently trusted
// controllers, so State can include them for the revoke UI.
func (s *Service) SetTrustedSource(fn func() []TrustedController) {
	s.mu.Lock()
	s.trustedFn = fn
	s.mu.Unlock()
}

// SetPendingHook observes newly queued approvals without participating in the
// decision. The hook always runs in its own goroutine.
func (s *Service) SetPendingHook(fn func(Pending)) {
	s.mu.Lock()
	s.pendingFn = fn
	s.mu.Unlock()
}

// SetPairingHook observes newly created pairing requests. Repeated dials that
// refresh the same pending fingerprint do not produce another event.
func (s *Service) SetPairingHook(fn func(PendingPairing)) {
	s.mu.Lock()
	s.pairingFn = fn
	s.mu.Unlock()
}

// New builds a console service bound to a policy engine and (optional) event log.
func New(engine *policy.Engine, log *eventlog.Logger, info Info) *Service {
	return &Service{
		engine: engine, log: log, info: info, timeout: DefaultTimeout,
		pend: map[string]*pending{}, pairs: map[string]*pendingPair{}, subs: map[chan struct{}]struct{}{},
		notified: map[string]time.Time{},
	}
}

// AskPair registers (or refreshes) a pending pairing for fp. Collected verdicts
// are single-use (deleted on read so a revoked key cannot replay an approval);
// undecided entries stay alive for pairTTL to allow retroactive portal approval.
// Returns ErrTooManyPairings when maxPendingPairs requests are already waiting.
func (s *Service) AskPair(fp, name, label string) (bool, error) {
	return s.askPair(fp, name, label, true)
}

// AskPairNonBlocking publishes the same owner approval request but immediately
// returns its current decision. URL-only clients must receive the pairing link
// before their bounded task deadline, even while a portal console is watching.
func (s *Service) AskPairNonBlocking(fp, name, label string) (bool, error) {
	return s.askPair(fp, name, label, false)
}

func (s *Service) askPair(fp, name, label string, waitForDecision bool) (bool, error) {
	s.mu.Lock()
	s.pruneExpiredPairsLocked()
	p := s.pairs[fp]
	created := false
	if p != nil {
		// Already decided? Return its verdict, which this collects.
		select {
		case <-p.decided:
			trust := p.trust
			delete(s.pairs, fp)
			s.mu.Unlock()
			return trust, nil
		default:
		}
		// Same fp dialing again — refresh metadata + TTL, reuse the entry.
		if name != "" {
			p.view.Name = name
		}
		if label != "" {
			p.view.Label = label
		}
		p.expires = time.Now().Add(pairTTL)
	} else {
		if s.undecidedPairsLocked() >= maxPendingPairs {
			s.mu.Unlock()
			return false, ErrTooManyPairings
		}
		created = true
		p = &pendingPair{
			view:    PendingPairing{FP: fp, Name: name, Label: label, Created: time.Now()},
			decided: make(chan struct{}),
			expires: time.Now().Add(pairTTL),
		}
		s.pairs[fp] = p
	}
	hasFrontend := waitForDecision && len(s.subs) > 0
	pairingFn := s.pairingFn
	report := created && pairingFn != nil && s.claimPairNotifyLocked(fp)
	pairingView := p.view
	decided := p.decided
	wait := s.timeout
	s.mu.Unlock()
	s.notify()
	if report {
		go pairingFn(pairingView)
	}

	if !hasFrontend {
		// Headless or no portal tab attending; let the controller fail fast and
		// surface a URL to the user. The entry persists (pairTTL) for offline
		// approval.
		return false, nil
	}
	select {
	case <-decided:
		s.mu.Lock()
		trust := p.trust
		if s.pairs[fp] == p {
			delete(s.pairs, fp) // collected, see AskPair
		}
		s.mu.Unlock()
		return trust, nil
	case <-time.After(wait):
		// Front-end was attending but didn't decide in time. Entry persists for
		// retroactive approval; this dial reports a reject + URL.
		return false, nil
	}
}

// undecidedPairsLocked counts the requests still waiting for the owner. Caller
// holds s.mu.
func (s *Service) undecidedPairsLocked() int {
	n := 0
	for _, p := range s.pairs {
		select {
		case <-p.decided:
		default:
			n++
		}
	}
	return n
}

// claimPairNotifyLocked reports whether a new request from fp may notify the
// owner, and records it if so. Caller holds s.mu. The record is pruned to the
// window on every call, and never holds more than maxPendingPairs entries.
func (s *Service) claimPairNotifyLocked(fp string) bool {
	now := time.Now()
	for k, at := range s.notified {
		if now.Sub(at) >= pairNotifyWindow {
			delete(s.notified, k)
		}
	}
	if _, recent := s.notified[fp]; recent || len(s.notified) >= maxPendingPairs {
		return false
	}
	s.notified[fp] = now
	return true
}

// DecidePair delivers a trust verdict for a pending pairing. Returns false if
// the fingerprint is unknown or already decided. On approval the entry is kept
// (so the next AskPair from the same fp returns true immediately and the agent
// can AddLabeled to known_clients). On denial the entry is dropped so a future
// retry produces a fresh URL the user can act on differently.
func (s *Service) DecidePair(fp string, trust bool) bool {
	s.mu.Lock()
	// Prune first: a verdict can arrive from a page that has been open longer
	// than the request lived. pairTTL is the window for answering, so past it
	// the answer is refused rather than silently granting trust for a request
	// the user can no longer see in context.
	s.pruneExpiredPairsLocked()
	p := s.pairs[fp]
	if p == nil {
		s.mu.Unlock()
		return false
	}
	select {
	case <-p.decided:
		s.mu.Unlock()
		return false // already decided
	default:
	}
	p.trust = trust
	close(p.decided)
	if !trust {
		delete(s.pairs, fp)
	} else {
		// The approval waits pairTTL for its controller to collect it, and
		// no longer: an approval left lying around would admit that key
		// whenever it next showed up.
		p.expires = time.Now().Add(pairTTL)
	}
	s.mu.Unlock()
	s.notify()
	return true
}

// pruneExpiredPairsLocked drops pair entries past their TTL: requests nobody
// answered, and approvals nobody collected. Caller holds s.mu.
func (s *Service) pruneExpiredPairsLocked() {
	now := time.Now()
	for fp, p := range s.pairs {
		if now.After(p.expires) {
			delete(s.pairs, fp)
		}
	}
}

// Ask implements policy.Approver: enqueue and block until a front-end decides
// or the timeout elapses (then deny).
//
// If no console front-end is subscribed (headless: no portal session, no TTY
// prompt), we deny immediately rather than blocking until timeout. Operators
// pre-load allow-rules so that legitimate operations are never enqueued at all.
func (s *Service) Ask(req policy.Request) policy.Decision {
	return s.AskContext(context.Background(), req)
}

// AskContext withdraws the console entry before returning on cancellation.
// A decision racing a handoff cannot approve or remember the old request.
func (s *Service) AskContext(ctx context.Context, req policy.Request) policy.Decision {
	s.mu.Lock()
	hasFrontend := len(s.subs) > 0
	wait := s.timeout
	after := s.after
	s.mu.Unlock()
	if after == nil {
		after = time.After
	}
	if !hasFrontend || ctx.Err() != nil {
		// No console front-end is listening (headless: no portal session, no TTY
		// prompt). Deny by default rather than blocking until timeout; operators
		// pre-load rules to allow specific operations.
		return policy.Decision{Allow: false}
	}
	id := newID()
	p := &pending{
		ctx: ctx,
		view: Pending{
			// CommandLabel, not the raw command: a `-script` run arrives as a
			// 24 KB base64 blob, and a front-end that draws it asks a human to
			// approve something nobody can read. The label is the same token
			// the remembered rule will carry, so card and rule agree.
			ID: id, Kind: string(req.Kind), Cmd: policy.CommandLabel(req.Cmd), Path: req.Path,
			Cwd: req.Cwd, Peer: req.Peer, Created: time.Now(),
		},
		decided: make(chan policy.Decision, 1),
	}
	s.mu.Lock()
	s.pend[id] = p
	pendingFn := s.pendingFn
	s.mu.Unlock()
	s.notify()
	if pendingFn != nil {
		go pendingFn(p.view)
	}
	defer func() {
		s.mu.Lock()
		delete(s.pend, id)
		s.mu.Unlock()
		s.notify()
	}()
	select {
	case <-ctx.Done():
		return policy.Decision{}
	case d := <-p.decided:
		if ctx.Err() != nil {
			return policy.Decision{}
		}
		return d
	case <-after(wait):
		return policy.Decision{Allow: false}
	}
}

// State returns a snapshot for a front-end, pruning expired pairs first (#79).
func (s *Service) State() State {
	s.mu.Lock()
	s.pruneExpiredPairsLocked()
	pend := make([]Pending, 0, len(s.pend))
	for _, p := range s.pend {
		pend = append(pend, p.view)
	}
	pairs := make([]PendingPairing, 0, len(s.pairs))
	for _, p := range s.pairs {
		// Hide already-decided entries from the front-end (they linger only so
		// the next AskPair can drain the verdict).
		select {
		case <-p.decided:
		default:
			pairs = append(pairs, p.view)
		}
	}
	trustedFn := s.trustedFn
	s.mu.Unlock()
	var trusted []TrustedController
	if trustedFn != nil {
		trusted = trustedFn()
	}
	return State{Info: s.info, Mode: s.engine.Mode(), Rules: s.engine.List(), Pending: pend, PendingPairings: pairs, Trusted: trusted}
}

// Decide delivers a verdict to a pending request. Returns false if unknown.
// Verdict maps y/a/g/n exactly like the console approver. The agent gate is the
// single source of truth for remembering rules, so we never Add here.
func (s *Service) Decide(id, verdict string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pend[id]
	if p == nil || p.ctx.Err() != nil {
		return false
	}
	d := policy.ParseVerdict(verdict, policy.Kind(p.view.Kind))
	select {
	case p.decided <- d:
	default:
	}
	return true
}

// AddRule / RemoveRule / SetMode proxy the engine and notify subscribers.
func (s *Service) AddRule(r policy.Rule) error { err := s.engine.Add(r); s.notify(); return err }
func (s *Service) RemoveRule(i int) error      { err := s.engine.Remove(i); s.notify(); return err }
func (s *Service) SetMode(m policy.Mode)       { s.engine.SetMode(m); s.notify() }

// Logs returns the last `limit` events (0 -> 100).
func (s *Service) Logs(limit int) []eventlog.Event {
	if s.log == nil {
		return nil
	}
	if limit <= 0 {
		limit = 100
	}
	ev, _ := s.log.Read(eventlog.Filter{Limit: limit})
	return ev
}

// Subscribe returns a channel pinged on any state change, plus a cancel func.
func (s *Service) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}

// Notify pushes a state-changed signal to subscribers (used after the agent
// mutates trust outside the console, e.g. revoking a controller).
func (s *Service) Notify() { s.notify() }

func (s *Service) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func newID() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
