package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"wanctl/internal/eventlog"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/transport"
)

// Approval phone (ADR 0015, decision 3) and one-shot late approvals (decision 2).
// Under --approvals-stdio, the portal pushes approval cards over the console
// session, the agent writes each as one stdout line to the Android app, and
// decisions return over stdin as unsolicited replies on the same console session.

// approvalLinePrefix starts every stdout notification line. Controller-chosen
// strings reach stdout only via %q after peerText control stripping, and cards
// are JSON-marshaled, so each card is strictly one line.
const approvalLinePrefix = "wanctl-approval "

// errNotApprovalPhone distinguishes the Android app from every other device
// when the portal probes for approval-phone designation.
const errNotApprovalPhone = "this device cannot take approvals: only the wanctl Android app runs its agent with --approvals-stdio"

const (
	maxApprovalCard = 16 << 10
	maxDecisionLine = 1 << 10
	maxOutbox       = 64
	outboxTTL       = time.Hour
)

// approvalPhone is the agent's half of the stdio link to the Android app.
type approvalPhone struct {
	out   io.Writer
	outMu sync.Mutex // one card per write, never interleaved

	in        io.Reader
	done      <-chan struct{} // agent shutdown
	readOnce  sync.Once
	decisions chan phoneDecision

	mu       sync.Mutex
	now      func() time.Time // nil means time.Now; tests override
	outbox   map[string]phoneDecision
	consoles map[int]func(protocol.Message) error
	nextID   int
}

type phoneDecision struct {
	id, verdict string
	at          time.Time
}

func (d phoneDecision) reply() protocol.Message {
	return protocol.Message{Kind: protocol.KindApprovalReply, ApprovalID: d.id, Verdict: d.verdict}
}

func newApprovalPhone(out io.Writer, in io.Reader, done <-chan struct{}) *approvalPhone {
	return &approvalPhone{
		out: out, in: in, done: done,
		decisions: make(chan phoneDecision, 8),
		outbox:    map[string]phoneDecision{},
		consoles:  map[int]func(protocol.Message) error{},
	}
}

func clockNow(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

func isExecKind(k policy.Kind) bool {
	return k == policy.KindExec || k == policy.KindExecElevated
}

// approvalPush hands a card from the portal to the app. Non-app devices refuse.
func (a *Agent) approvalPush(data json.RawMessage) protocol.Message {
	if a.phone == nil {
		return protocol.Message{Kind: protocol.KindError, Reason: errNotApprovalPhone}
	}
	card, err := decodeApprovalCard(data)
	if err != nil {
		return protocol.Message{Kind: protocol.KindError, Reason: err.Error()}
	}
	if err := a.phone.show(card); err != nil {
		return protocol.Message{Kind: protocol.KindError, Reason: "approval card not handed to the app: " + err.Error()}
	}
	return protocol.Message{Kind: protocol.KindApprovalPush}
}

func decodeApprovalCard(data json.RawMessage) (protocol.ApprovalCard, error) {
	var card protocol.ApprovalCard
	if len(data) > maxApprovalCard {
		return card, fmt.Errorf("approval card too large: %d bytes, limit %d", len(data), maxApprovalCard)
	}
	if err := json.Unmarshal(data, &card); err != nil {
		return card, fmt.Errorf("approval card is not a card object: %v", err)
	}
	if card.ID == "" {
		return card, errors.New("approval card has no id")
	}
	switch card.State {
	case protocol.ApprovalPending, protocol.ApprovalExpired, protocol.ApprovalDone, protocol.ApprovalTest:
	default:
		return card, fmt.Errorf("approval card has unknown state %q", card.State)
	}
	return card, nil
}

// show writes one card line; a done card also settles its outbox entry.
func (p *approvalPhone) show(card protocol.ApprovalCard) error {
	b, err := json.Marshal(card)
	if err != nil {
		return err
	}
	if card.State == protocol.ApprovalDone {
		p.mu.Lock()
		delete(p.outbox, card.ID)
		p.mu.Unlock()
	}
	line := make([]byte, 0, len(approvalLinePrefix)+len(b)+1)
	line = append(append(append(line, approvalLinePrefix...), b...), '\n')
	return p.writeLine(line)
}

func (p *approvalPhone) writeLine(line []byte) error {
	p.outMu.Lock()
	defer p.outMu.Unlock()
	_, err := p.out.Write(line)
	return err
}

// serveDecisions delivers app decisions until ctx ends. The blocking stdin
// read runs on an unowned goroutine so Close doesn't deadlock waiting on a pipe.
func (p *approvalPhone) serveDecisions(ctx context.Context) {
	p.readOnce.Do(func() { go p.readDecisions() })
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-p.decisions:
			if !ok {
				return
			}
			p.decide(d)
		}
	}
}

func (p *approvalPhone) readDecisions() {
	defer close(p.decisions)
	br := bufio.NewReaderSize(p.in, maxDecisionLine)
	for {
		line, err := br.ReadSlice('\n')
		for errors.Is(err, bufio.ErrBufferFull) {
			line = nil
			_, err = br.ReadSlice('\n')
		}
		if d, ok := parseDecision(line); ok {
			select {
			case p.decisions <- d:
			case <-p.done:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func parseDecision(line []byte) (phoneDecision, bool) {
	var in struct {
		ID      string `json:"id"`
		Verdict string `json:"verdict"`
	}
	if json.Unmarshal(bytes.TrimSpace(line), &in) != nil || in.ID == "" {
		return phoneDecision{}, false
	}
	if in.Verdict != "y" && in.Verdict != "n" {
		return phoneDecision{}, false
	}
	return phoneDecision{id: in.ID, verdict: in.Verdict}, true
}

// decide buffers a decision until the portal settles it and sends it to every live console.
func (p *approvalPhone) decide(d phoneDecision) {
	p.mu.Lock()
	d.at = clockNow(p.now)
	p.pruneOutboxLocked(d.at)
	if _, known := p.outbox[d.id]; !known && len(p.outbox) >= maxOutbox {
		oldest := ""
		for id, o := range p.outbox {
			if oldest == "" || o.at.Before(p.outbox[oldest].at) {
				oldest = id
			}
		}
		delete(p.outbox, oldest)
	}
	p.outbox[d.id] = d
	sends := make([]func(protocol.Message) error, 0, len(p.consoles))
	for _, send := range p.consoles {
		sends = append(sends, send)
	}
	p.mu.Unlock()
	for _, send := range sends {
		_ = send(d.reply())
	}
}

// attach registers a console session and replays unsettled decisions in order.
func (p *approvalPhone) attach(send func(protocol.Message) error) (detach func()) {
	p.mu.Lock()
	id := p.nextID
	p.nextID++
	p.consoles[id] = send
	p.pruneOutboxLocked(clockNow(p.now))
	unsettled := make([]phoneDecision, 0, len(p.outbox))
	for _, d := range p.outbox {
		unsettled = append(unsettled, d)
	}
	p.mu.Unlock()
	slices.SortFunc(unsettled, func(x, y phoneDecision) int { return x.at.Compare(y.at) })
	for _, d := range unsettled {
		_ = send(d.reply())
	}
	return func() {
		p.mu.Lock()
		delete(p.consoles, id)
		p.mu.Unlock()
	}
}

func (p *approvalPhone) pruneOutboxLocked(now time.Time) {
	for id, d := range p.outbox {
		if now.Sub(d.at) >= outboxTTL {
			delete(p.outbox, id)
		}
	}
}

const (
	maxLateGrants   = 32
	maxAskedScripts = 64
	askedScriptTTL  = 24 * time.Hour
)

// lateGrants holds in-memory one-shot grants installed by late approvals
// (ADR 0015, decision 2); restart clears them to fail safe.
type lateGrants struct {
	mu      sync.Mutex
	now     func() time.Time
	grants  []*lateGrant // in install order
	scripts []askedScript
}

type lateGrant struct {
	kind    policy.Kind
	fp      string
	cwd     string // canonical directory for execution grants
	key     string
	expires time.Time
}

type askedScript struct {
	kind         policy.Kind
	fp           string
	label, token string
	at           time.Time
}

// grantKey returns the comparison key for req, or ok=false if ungrantable.
func grantKey(req policy.Request) (key string, ok bool) {
	switch req.Kind {
	case policy.KindExec, policy.KindExecElevated:
		return policy.CommandPattern(req.Cmd), true
	case policy.KindRead, policy.KindWrite:
		return req.Path, true
	case policy.KindLogs:
		return "", true
	}
	return "", false
}

func (a *Agent) grantOnce(msg protocol.Message) protocol.Message {
	window := lateGrantWindow(msg.TimeoutSec)
	if err := a.grants.install(policy.Kind(msg.RuleKind), msg.Pattern, msg.FP, msg.Approver, msg.Cwd, window); err != nil {
		return protocol.Message{Kind: protocol.KindError, Reason: err.Error()}
	}
	if a.log != nil {
		a.log.Append(eventlog.Event{
			Type: "connect", PeerFP: msg.FP,
			Detail: fmt.Sprintf("late approval %s %s by %s, once within %s", msg.RuleKind, msg.Pattern, msg.Approver, shortDuration(window)),
		})
	}
	return protocol.Message{Kind: protocol.KindGrantOnce}
}

func lateGrantWindow(sec int) time.Duration {
	// Compare in seconds so huge TimeoutSec cannot overflow time.Duration.
	switch max := int(protocol.LateGrantWindow / time.Second); {
	case sec == 0 || sec > max:
		return protocol.LateGrantWindow
	case sec < 1:
		return time.Second
	}
	return time.Duration(sec) * time.Second
}

func shortDuration(d time.Duration) string {
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

func (g *lateGrants) install(kind policy.Kind, label, fp, approver, cwd string, window time.Duration) error {
	switch kind {
	case policy.KindExec, policy.KindExecElevated, policy.KindRead, policy.KindWrite:
		if label == "" {
			return fmt.Errorf("a late approval for %s must name the command or path it releases", kind)
		}
	case policy.KindLogs:
		if label != "" {
			return errors.New("a late approval for logs names no command or path")
		}
	default:
		return fmt.Errorf("unknown request kind %q", kind)
	}
	if !transport.ValidFingerprint(fp) {
		return fmt.Errorf("invalid controller fingerprint %q", fp)
	}
	if approver == "" {
		return errors.New("a late approval must name its approver")
	}
	if isExecKind(kind) {
		if !filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd {
			return errors.New("an execution approval must name its canonical working directory")
		}
	} else {
		cwd = ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := clockNow(g.now)
	g.pruneLocked(now)
	key := label
	if isExecKind(kind) {
		var err error
		if key, err = g.resolveLocked(kind, fp, label); err != nil {
			return err
		}
	}
	g.grants = slices.DeleteFunc(g.grants, func(x *lateGrant) bool {
		return x.kind == kind && x.fp == fp && x.key == key && x.cwd == cwd
	})
	if len(g.grants) >= maxLateGrants {
		g.grants = slices.Delete(g.grants, 0, 1)
	}
	g.grants = append(g.grants, &lateGrant{kind: kind, fp: fp, key: key, cwd: cwd, expires: now.Add(window)})
	return nil
}

// resolveLocked maps an abbreviated script card label back to its full asked
// token so prefix-colliding scripts cannot share a grant. Ambiguous labels are
// refused; unknown labels stay as-is (valid for plain commands, fails safe for
// scripts across restarts). Caller holds g.mu.
func (g *lateGrants) resolveLocked(kind policy.Kind, fp, label string) (string, error) {
	token := ""
	for _, s := range g.scripts {
		if s.kind != kind || s.fp != fp || s.label != label {
			continue
		}
		if token != "" && token != s.token {
			return "", fmt.Errorf("%s names more than one script this controller asked to run; approve it while it is still waiting instead", label)
		}
		token = s.token
	}
	if token == "" {
		return label, nil
	}
	return token, nil
}

func (g *lateGrants) asked(req policy.Request) {
	if !isExecKind(req.Kind) {
		return
	}
	label, token := policy.CommandLabel(req.Cmd), policy.CommandPattern(req.Cmd)
	if label == token {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := clockNow(g.now)
	g.pruneLocked(now)
	g.scripts = slices.DeleteFunc(g.scripts, func(s askedScript) bool {
		return s.kind == req.Kind && s.fp == req.Peer && s.token == token
	})
	if len(g.scripts) >= maxAskedScripts {
		g.scripts = slices.Delete(g.scripts, 0, 1)
	}
	g.scripts = append(g.scripts, askedScript{kind: req.Kind, fp: req.Peer, label: label, token: token, at: now})
}

func (g *lateGrants) find(req policy.Request) *lateGrant {
	key, ok := grantKey(req)
	cwd := ""
	if isExecKind(req.Kind) {
		cwd = req.Cwd
		if cwd == "" {
			return nil
		}
	}
	if !ok || req.Peer == "" {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(clockNow(g.now))
	for _, x := range g.grants {
		if x.kind == req.Kind && x.fp == req.Peer && x.key == key && x.cwd == cwd {
			return x
		}
	}
	return nil
}

func (g *lateGrants) take(grant *lateGrant) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(clockNow(g.now))
	n := len(g.grants)
	g.grants = slices.DeleteFunc(g.grants, func(x *lateGrant) bool { return x == grant })
	return len(g.grants) < n
}

func (g *lateGrants) pruneLocked(now time.Time) {
	g.grants = slices.DeleteFunc(g.grants, func(x *lateGrant) bool { return !now.Before(x.expires) })
	g.scripts = slices.DeleteFunc(g.scripts, func(s askedScript) bool { return now.Sub(s.at) >= askedScriptTTL })
}

// useLateGrant consumes a matching grant only after checks pass so an inactive
// delegation cannot burn a valid grant.
func (a *Agent) useLateGrant(req policy.Request, checks []func() bool) (ok bool, decision string, handled bool) {
	grant := a.grants.find(req)
	if grant == nil {
		return false, "", false
	}
	if !checksPass(checks) {
		return false, "delegation inactive", true
	}
	if !a.grants.take(grant) {
		return false, "", false
	}
	return true, "late-approved", true
}

// canonicalApprovalDir accepts absolute paths whose physical and logical
// EvalSymlinks match, preventing shell-cd vs chdir parent-traversal mismatches.
func canonicalApprovalDir(dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	logical, err := filepath.EvalSymlinks(filepath.Clean(dir))
	if err != nil || filepath.Clean(physical) != filepath.Clean(logical) {
		return ""
	}
	return filepath.Clean(physical)
}
