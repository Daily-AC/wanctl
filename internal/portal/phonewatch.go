package portal

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"wanctl/internal/console"
	"wanctl/internal/protocol"
)

// The approval phone workflow (ADR 0015): while a namespace's designated phone
// is online, watch every owned online device, raise its approval wait, push
// pending requests to the phone, and forward replies (or turn post-expiry
// approvals into one-shot grants).
const (
	phoneApprovalWait  = approvalWait
	phonePushTimeout   = 8 * time.Second
	phoneCardRetention = 24 * time.Hour
	phoneMaxCards      = 256 // per namespace; oldest evicted first
	// A request disappearing within this slack of Expires timed out; earlier means handled elsewhere.
	phoneExpirySlack = 5 * time.Second
)

// phoneSession is the console session surface needed by the approval phone.
type phoneSession interface {
	deviceSession
	decideFound(id, verdict, approver string) (bool, error)
	grantOnce(kind, pattern, fp, cwd string, ttl time.Duration, approver string) error
	approvalPush(card protocol.ApprovalCard, timeout time.Duration) error
	replies() (<-chan protocol.Message, func())
	state() (console.State, error)
	approvalGeneration() <-chan struct{}
}

type phoneSupervisor struct {
	sessionFor func(ctx context.Context, ns, device string) (phoneSession, error)
	// linkFor dials a dedicated (unpooled) session for the phone link; the func closes it.
	linkFor  func(ctx context.Context, ns, device string) (phoneSession, func(), error)
	dropConn func(ns, device string)
	adminReq adminRequestFunc
	logf     func(string, ...any)
	now      func() time.Time

	reconcileEvery time.Duration
	retryMin       time.Duration
	retryMax       time.Duration
	waitRetryFn    func(context.Context, time.Duration) bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wake   chan struct{}

	mu     sync.Mutex
	spaces map[string]*phoneSpace
	cards  map[string]*phoneCard
}

type phoneSpace struct {
	ns        string
	phone     string // route name
	phoneName string // display name for approver=phone:<name>
	online    bool
	session   phoneSession // dedicated link session while online
	link      func()       // stops reply listener and closes session
	targets   map[string]*phoneTarget
	names     map[string]string // route name -> display name
}

type phoneTarget = watchHandle

// phoneCard binds a pushed card ID to its target request and phone so replies
// can only decide cards this portal issued to that namespace's current phone.
type phoneCard struct {
	card                 protocol.ApprovalCard
	ns                   string
	device               string
	phone                string
	pendingID            string
	pairFP               string
	seenAt               time.Time
	answered             bool
	disappearedAt        time.Time
	disappearanceUnknown bool
	generation           <-chan struct{} // connection on which this request was observed
}

func newPhoneSupervisor(s *Server) *phoneSupervisor {
	return &phoneSupervisor{
		sessionFor: func(ctx context.Context, ns, device string) (phoneSession, error) {
			return s.deviceConnFor(ctx, ns, device)
		},
		linkFor: func(ctx context.Context, ns, device string) (phoneSession, func(), error) {
			d, err := s.dialDeviceConn(ctx, ns, device)
			if err != nil {
				return nil, nil, err
			}
			return d, d.close, nil
		},
		dropConn:       s.dropConn,
		adminReq:       s.adminReq,
		logf:           log.Printf,
		now:            time.Now,
		reconcileEvery: approvalReconcileInterval,
		retryMin:       approvalRetryMin,
		retryMax:       approvalRetryMax,
		waitRetryFn:    waitContext,
		wake:           make(chan struct{}, 1),
		spaces:         make(map[string]*phoneSpace),
		cards:          make(map[string]*phoneCard),
	}
}

func (p *phoneSupervisor) start(parent context.Context) {
	p.ctx, p.cancel = context.WithCancel(parent)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		runReconcileLoop(p.ctx, p.reconcileEvery, p.wake, p.reconcile,
			func(err error) { p.logf("approval phone reconcile: %v", err) }, p.stopAll)
	}()
}

func (p *phoneSupervisor) stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

func (p *phoneSupervisor) triggerReconcile() { signalWake(p.wake) }

func (p *phoneSupervisor) launch(fn func(context.Context)) {
	if p.ctx == nil || p.ctx.Err() != nil {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		fn(p.ctx)
	}()
}

type phoneDeviceRow = relayDevice

func (p *phoneSupervisor) loadPhones() (map[string]string, error) {
	var out struct {
		Phones []struct {
			Namespace string `json:"namespace"`
			Device    string `json:"device"`
		} `json:"phones"`
	}
	if err := adminDecodeGet(p.adminReq, "list approval phones", "/admin/approval-phone", nil, &out); err != nil {
		return nil, err
	}
	phones := make(map[string]string, len(out.Phones))
	for _, ph := range out.Phones {
		if ph.Namespace != "" && ph.Device != "" {
			phones[ph.Namespace] = ph.Device
		}
	}
	return phones, nil
}

// ownedDevices lists devices owned by ns (excluding shared devices).
func (p *phoneSupervisor) ownedDevices(ns string) ([]phoneDeviceRow, error) {
	devices, err := fetchNamespaceDevices(p.adminReq, "list devices for "+ns, ns)
	if err != nil {
		return nil, err
	}
	owned := devices[:0]
	for _, d := range devices {
		if d.ownedBy(ns) && d.Name != "" {
			owned = append(owned, d)
		}
	}
	return owned, nil
}

func (p *phoneSupervisor) reconcile() error {
	phones, err := p.loadPhones()
	if err != nil {
		return err
	}
	p.mu.Lock()
	var gone []string
	for ns, sp := range p.spaces {
		if phones[ns] != sp.phone {
			gone = append(gone, ns)
		}
	}
	p.mu.Unlock()
	for _, ns := range gone {
		p.teardown(ns, true)
	}

	for _, ns := range slices.Sorted(maps.Keys(phones)) {
		if err := p.reconcileSpace(ns, phones[ns]); err != nil {
			p.logf("approval phone %s: %v", ns, err)
		}
	}
	p.pruneCards()
	return nil
}

func (p *phoneSupervisor) reconcileSpace(ns, phone string) error {
	devices, err := p.ownedDevices(ns)
	if err != nil {
		return err
	}
	var phoneRow *phoneDeviceRow
	online := map[string]bool{}
	for i := range devices {
		if devices[i].Name == phone {
			phoneRow = &devices[i]
		}
		if devices[i].Online {
			online[devices[i].Name] = true
		}
	}

	p.mu.Lock()
	sp := p.spaces[ns]
	if sp == nil {
		sp = &phoneSpace{ns: ns, phone: phone, targets: map[string]*phoneTarget{}}
		p.spaces[ns] = sp
	}
	sp.names = map[string]string{}
	for _, d := range devices {
		if d.DisplayName != "" {
			sp.names[d.Name] = d.DisplayName
		}
	}
	if phoneRow != nil {
		sp.phoneName = sp.displayName(phone)
	}
	wasOnline := sp.online
	p.mu.Unlock()

	if phoneRow == nil || !phoneRow.Online {
		if wasOnline {
			p.teardown(ns, false)
		}
		return nil
	}
	if !wasOnline {
		if err := p.bringUp(ns, phone); err != nil {
			return fmt.Errorf("phone %s not reachable: %w", phone, err)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if sp = p.spaces[ns]; sp == nil || !sp.online {
		return nil
	}
	for device := range online {
		if sp.targets[device] == nil {
			p.startTargetLocked(sp, device)
		}
	}
	for device, t := range sp.targets {
		if !online[device] {
			p.markDisappearanceUnknownLocked(ns, device)
			t.cancel()
			delete(sp.targets, device)
		}
	}
	return nil
}

// bringUp probes the phone on a dedicated (unpooled) console session before
// watching targets, so pooled portal timeouts cannot tear down the phone link.
func (p *phoneSupervisor) bringUp(ns, phone string) error {
	ctx, cancel := context.WithTimeout(p.ctx, phonePushTimeout)
	session, closeSession, err := p.linkFor(ctx, ns, phone)
	cancel()
	if err != nil {
		return err
	}
	check := make(chan error, 1)
	go func() { _, err := session.state(); check <- err }()
	select {
	case err := <-check:
		if err != nil {
			closeSession()
			return err
		}
	case <-time.After(phonePushTimeout):
		closeSession()
		return errors.New("no answer")
	}

	replies, unsubscribe := session.replies()
	linkCtx, linkCancel := context.WithCancel(p.ctx)
	p.mu.Lock()
	sp := p.spaces[ns]
	if sp == nil || sp.phone != phone {
		p.mu.Unlock()
		linkCancel()
		unsubscribe()
		closeSession()
		return nil
	}
	sp.online = true
	sp.session = session
	sp.link = func() {
		linkCancel()
		closeSession()
	}
	p.mu.Unlock()
	p.logf("approval phone %s/%s online", ns, phone)

	p.launch(func(context.Context) {
		defer unsubscribe()
		for {
			select {
			case <-linkCtx.Done():
				return
			case m, ok := <-replies:
				if !ok {
					p.phoneLost(ns, phone, errors.New("console session closed"))
					return
				}
				p.handleReply(ns, phone, m)
			}
		}
	})
	return nil
}

func (sp *phoneSpace) displayName(device string) string {
	if n := sp.names[device]; n != "" {
		return n
	}
	return device
}

func (p *phoneSupervisor) startTargetLocked(sp *phoneSpace, device string) {
	ctx, cancel := context.WithCancel(p.ctx)
	t := &phoneTarget{cancel: cancel, done: make(chan struct{})}
	sp.targets[device] = t
	ns := sp.ns
	seenPending, seenPairing := map[string]string{}, map[string]string{}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer close(t.done)
		_ = residentWatch{
			ns: ns, device: device, wait: phoneApprovalWait,
			sessionFor: func(ctx context.Context, ns, device string) (deviceSession, error) {
				return p.sessionFor(ctx, ns, device)
			},
			retryMin:  p.retryMin,
			retryMax:  p.retryMax,
			waitRetry: p.waitRetryFn,
			logf:      p.logf,
			logPrefix: "approval phone",
			onDisconnect: func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				p.markDisappearanceUnknownLocked(ns, device)
			},
			onState: func(ctx context.Context, session deviceSession, state console.State, wait time.Duration) {
				p.onTargetState(ns, device, session, state, wait, seenPending, seenPairing)
			},
		}.run(ctx)
	}()
}

// onTargetState pushes new requests and settles disappeared ones.
func (p *phoneSupervisor) onTargetState(ns, device string, session deviceSession, state console.State, wait time.Duration, seenPending, seenPairing map[string]string) {
	var generation <-chan struct{}
	if source, ok := session.(interface{ approvalGeneration() <-chan struct{} }); ok {
		generation = source.approvalGeneration()
	}

	names := map[string]string{}
	for _, c := range state.Trusted {
		names[c.FP] = c.Name
	}
	current := map[string]bool{}
	for _, pend := range state.Pending {
		current[pend.ID] = true
		if _, ok := seenPending[pend.ID]; ok {
			continue
		}
		pc := p.trackCard(ns, device, pend.ID, "", protocol.ApprovalCard{
			Kind: pend.Kind, Peer: names[pend.Peer], PeerFP: pend.Peer,
			Cmd: pend.Cmd, Path: pend.Path, Cwd: pend.Cwd, Created: pend.Created,
		}, wait, generation)
		if pc == nil {
			continue
		}
		seenPending[pend.ID] = pc.card.ID
		if err := p.push(ns, pc.phone, pc.card); err != nil {
			// Refuse immediately so the controller does not hang for the full wait.
			if derr := session.decide(pend.ID, "n", "system:approval-phone-unreachable"); derr != nil {
				p.logf("approval phone %s: refuse %s on %s: %v", ns, pend.ID, device, derr)
			}
			p.phoneLost(ns, pc.phone, err)
		}
	}
	p.settleMissing(seenPending, current, generation)

	currentPairs := map[string]bool{}
	for _, pair := range state.PendingPairings {
		currentPairs[pair.FP] = true
		if _, ok := seenPairing[pair.FP]; ok {
			continue
		}
		peer := pair.Name
		if pair.Label != "" && pair.Label != pair.Name {
			peer = pair.Name + "（" + pair.Label + "）"
		}
		pc := p.trackCard(ns, device, "", pair.FP, protocol.ApprovalCard{
			Kind: "pair", Peer: peer, PeerFP: pair.FP, Created: pair.Created,
		}, approvalPairingWait, generation)
		if pc == nil {
			continue
		}
		seenPairing[pair.FP] = pc.card.ID
		if err := p.push(ns, pc.phone, pc.card); err != nil {
			p.phoneLost(ns, pc.phone, err)
		}
	}
	p.settleMissing(seenPairing, currentPairs, generation)
}

func (p *phoneSupervisor) trackCard(ns, device, pendingID, pairFP string, card protocol.ApprovalCard, window time.Duration, gen <-chan struct{}) *phoneCard {
	pc := p.newCard(ns, device, card, window)
	if pc == nil {
		return nil
	}
	p.mu.Lock()
	pc.pendingID, pc.pairFP, pc.generation = pendingID, pairFP, gen
	p.mu.Unlock()
	return pc
}

func (p *phoneSupervisor) settleMissing(seen map[string]string, current map[string]bool, generation <-chan struct{}) {
	for id, cardID := range seen {
		if !current[id] {
			delete(seen, id)
			p.settle(cardID, generation)
		}
	}
}

// newCard records a pending card addressed to the namespace's current phone.
func (p *phoneSupervisor) newCard(ns, device string, card protocol.ApprovalCard, window time.Duration) *phoneCard {
	id, err := randomHexID()
	if err != nil {
		return nil
	}
	now := p.now()
	card.ID = id
	card.State = protocol.ApprovalPending
	card.Expires = now.Add(window)
	if card.Created.IsZero() {
		card.Created = now
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	sp := p.spaces[ns]
	if sp == nil {
		return nil
	}
	card.Device = sp.displayName(device)
	pc := &phoneCard{card: card, ns: ns, device: device, phone: sp.phone, seenAt: now}
	p.cards[card.ID] = pc
	return pc
}

// settle transitions a disappeared pending card to expired (eligible for late
// grant) or done/handled (answered elsewhere).
func (p *phoneSupervisor) settle(cardID string, generation <-chan struct{}) {
	p.mu.Lock()
	pc := p.cards[cardID]
	if pc == nil || pc.answered || pc.card.State != protocol.ApprovalPending {
		p.mu.Unlock()
		return
	}
	if !pc.observationCurrent(generation) {
		pc.disappearanceUnknown = true
	} else {
		pc.disappearedAt = p.now()
	}
	if !p.answeredElsewhere(*pc) {
		pc.card.State = protocol.ApprovalExpired
	} else {
		pc.card.State = protocol.ApprovalDone
		pc.card.Result = protocol.ResultHandled
		pc.answered = true
	}
	card, ns, phone := pc.card, pc.ns, pc.phone
	p.mu.Unlock()
	if err := p.push(ns, phone, card); err != nil {
		p.logf("approval phone %s: update card: %v", ns, err)
	}
}

// answeredElsewhere distinguishes a request answered early (or lost across an
// observation gap) from one that ran out its wait (ADR 0015).
func (p *phoneSupervisor) answeredElsewhere(pc phoneCard) bool {
	return pc.disappearanceUnknown || pc.disappearedAt.IsZero() || pc.disappearedAt.Before(pc.card.Expires.Add(-phoneExpirySlack))
}

func (p *phoneSupervisor) push(ns, phone string, card protocol.ApprovalCard) error {
	p.mu.Lock()
	var session phoneSession
	if sp := p.spaces[ns]; sp != nil && sp.phone == phone && sp.online {
		session = sp.session
	}
	p.mu.Unlock()
	if session == nil {
		return errPhoneLinkDown
	}
	return session.approvalPush(card, phonePushTimeout)
}

var errPhoneLinkDown = errors.New("approval phone not linked")

// handleReply applies a phone decision if the card belongs to this phone and
// namespace and is within the retention window (ADR 0015).
func (p *phoneSupervisor) handleReply(ns, phone string, m protocol.Message) {
	id, verdict := m.ApprovalID, m.Verdict
	if verdict != "y" && verdict != "n" {
		return
	}
	p.mu.Lock()
	sp, pc := p.spaces[ns], p.cards[id]
	valid := pc != nil && sp != nil && sp.phone == phone && pc.ns == ns && pc.phone == phone &&
		p.now().Sub(pc.seenAt) < phoneCardRetention
	if !valid {
		p.mu.Unlock()
		_ = p.push(ns, phone, protocol.ApprovalCard{ID: id, State: protocol.ApprovalDone, Result: protocol.ResultGone})
		return
	}
	if pc.answered {
		card := pc.card
		p.mu.Unlock()
		_ = p.push(ns, phone, card)
		return
	}
	pc.answered = true
	approver := "phone:" + sp.phoneName
	snap := *pc
	p.mu.Unlock()

	result := p.apply(snap, verdict, approver)

	p.mu.Lock()
	pc.card.State, pc.card.Result = protocol.ApprovalDone, result
	card := pc.card
	p.mu.Unlock()
	p.logf("approval phone %s: %s %s on %s by %s: %s", ns, snap.card.Kind, verdictWord(verdict), snap.card.Device, approver, result)
	if err := p.push(ns, phone, card); err != nil {
		p.logf("approval phone %s: confirm card: %v", ns, err)
	}
}

func verdictWord(v string) string {
	if v == "y" {
		return "allow"
	}
	return "deny"
}

func verdictResult(v string) string {
	if v == "y" {
		return protocol.ResultAllowed
	}
	return protocol.ResultDenied
}

// apply delivers a decision to the target device and returns its outcome.
func (p *phoneSupervisor) apply(pc phoneCard, verdict, approver string) string {
	ctx, cancel := context.WithTimeout(p.ctx, phonePushTimeout)
	defer cancel()
	session, err := p.sessionFor(ctx, pc.ns, pc.device)
	if err != nil {
		p.logf("approval phone %s: reach %s: %v", pc.ns, pc.device, err)
		return protocol.ResultGone
	}
	if pc.pairFP != "" {
		if pc.card.State != protocol.ApprovalPending {
			return protocol.ResultGone
		}
		err := session.pairDecide(pc.pairFP, verdict)
		if errors.Is(err, errPairingGone) {
			if pc.disappearedAt.IsZero() {
				pc.disappearedAt = p.now()
			}
			if p.answeredElsewhere(pc) {
				return protocol.ResultHandled
			}
			return protocol.ResultGone
		}
		if err != nil {
			p.logf("approval phone %s: pairing on %s: %v", pc.ns, pc.card.Device, err)
			return protocol.ResultGone
		}
		return verdictResult(verdict)
	}
	if pc.card.State == protocol.ApprovalPending {
		found, err := session.decideFound(pc.pendingID, verdict, approver)
		if err != nil {
			p.logf("approval phone %s: decide on %s: %v", pc.ns, pc.card.Device, err)
			return protocol.ResultGone
		}
		if found {
			return verdictResult(verdict)
		}
		p.mu.Lock()
		if current := p.cards[pc.card.ID]; current != nil {
			pc.disappearanceUnknown = current.disappearanceUnknown || !current.observationCurrent(session.approvalGeneration())
			current.disappearanceUnknown = pc.disappearanceUnknown
			if !pc.disappearanceUnknown && current.disappearedAt.IsZero() {
				current.disappearedAt = p.now()
			}
			pc.disappearedAt = current.disappearedAt
		}
		p.mu.Unlock()
		if p.answeredElsewhere(pc) {
			return protocol.ResultHandled
		}
	}
	if verdict != "y" {
		return protocol.ResultDenied
	}
	// An expiry established on a live observation remains evidence after a
	// reconnect; a still-pending card must establish disappearance on its own
	// observation generation.
	if p.answeredElsewhere(pc) || (pc.card.State != protocol.ApprovalExpired && !pc.observationCurrent(session.approvalGeneration())) {
		return protocol.ResultHandled
	}
	label := pc.card.Cmd
	if pc.card.Kind != "exec" && pc.card.Kind != "exec-elevated" {
		label = pc.card.Path
	}
	if err := session.grantOnce(pc.card.Kind, label, pc.card.PeerFP, pc.card.Cwd, protocol.LateGrantWindow, approver); err != nil {
		p.logf("approval phone %s: late grant on %s: %v", pc.ns, pc.card.Device, err)
		return protocol.ResultGone
	}
	return protocol.ResultGranted
}

func (p *phoneSupervisor) phoneLost(ns, phone string, cause error) {
	p.mu.Lock()
	sp := p.spaces[ns]
	lost := sp != nil && sp.phone == phone && sp.online
	p.mu.Unlock()
	if !lost {
		return
	}
	p.logf("approval phone %s/%s offline: %v", ns, phone, cause)
	p.launch(func(context.Context) {
		p.teardown(ns, false)
		p.triggerReconcile()
	})
}

// teardown stops every watch in ns and closes their pooled sessions so devices
// revert to refusing unwatched requests immediately.
func (p *phoneSupervisor) teardown(ns string, forget bool) {
	p.mu.Lock()
	sp := p.spaces[ns]
	if sp == nil {
		p.mu.Unlock()
		return
	}
	p.markDisappearanceUnknownLocked(ns, "")
	targets, link := sp.targets, sp.link
	sp.targets = map[string]*phoneTarget{}
	sp.online, sp.link, sp.session = false, nil, nil
	if forget {
		delete(p.spaces, ns)
	}
	p.mu.Unlock()
	if link != nil {
		link()
	}
	for device, t := range targets {
		t.stop()
		p.dropConn(ns, device)
	}
}

func (p *phoneSupervisor) stopAll() {
	p.mu.Lock()
	namespaces := slices.Collect(maps.Keys(p.spaces))
	p.mu.Unlock()
	for _, ns := range namespaces {
		p.teardown(ns, true)
	}
}

func (p *phoneSupervisor) pruneCards() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	byNS := map[string][]*phoneCard{}
	for id, pc := range p.cards {
		if now.Sub(pc.seenAt) >= phoneCardRetention {
			delete(p.cards, id)
			continue
		}
		byNS[pc.ns] = append(byNS[pc.ns], pc)
	}
	for _, list := range byNS {
		if len(list) <= phoneMaxCards {
			continue
		}
		sort.Slice(list, func(i, j int) bool { return list[i].seenAt.Before(list[j].seenAt) })
		for _, pc := range list[:len(list)-phoneMaxCards] {
			delete(p.cards, pc.card.ID)
		}
	}
}

func (p *phoneSupervisor) status(ns string) (device string, online bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sp := p.spaces[ns]; sp != nil {
		return sp.phone, sp.online
	}
	return "", false
}

var errPhoneIncapable = errors.New("device cannot take approvals")

// testPush sends a test card to verify the device accepts approval_push.
func (p *phoneSupervisor) testPush(ctx context.Context, ns, device, name string) error {
	ctx, cancel := context.WithTimeout(ctx, phonePushTimeout)
	defer cancel()
	session, err := p.sessionFor(ctx, ns, device)
	if err != nil {
		return err
	}
	id, err := randomHexID()
	if err != nil {
		return err
	}
	err = session.approvalPush(protocol.ApprovalCard{
		ID: id, State: protocol.ApprovalTest, Device: name, Created: p.now(),
	}, phonePushTimeout)
	var refused *deviceRefusedError
	if errors.As(err, &refused) {
		return fmt.Errorf("%w: %s", errPhoneIncapable, refused.reason)
	}
	return err
}

// markDisappearanceUnknownLocked invalidates timing for still-pending cards on
// an observation gap while preserving already-observed expirations.
func (p *phoneSupervisor) markDisappearanceUnknownLocked(ns, device string) {
	for _, pc := range p.cards {
		if pc.ns == ns && (device == "" || pc.device == device) && pc.card.State == protocol.ApprovalPending {
			pc.disappearanceUnknown = true
		}
	}
}

// observationCurrent binds an observation to one connection generation.
func (pc phoneCard) observationCurrent(generation <-chan struct{}) bool {
	if pc.generation == nil || pc.generation != generation {
		return false
	}
	select {
	case <-pc.generation:
		return false
	default:
		return true
	}
}
