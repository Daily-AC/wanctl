package portal

import (
	"context"
	"errors"
	"log"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/console"
	"wanctl/internal/lark"
)

const (
	larkHealthErrorRunes = 512
	// Rate-limit follow-up dial failure logs per device by elapsed time after
	// logging the immediate first failure.
	larkDialLogInterval = time.Hour
)

// cardSender is the outbound Feishu surface used by the orchestrator.
type cardSender interface {
	SendCard(ctx context.Context, email string, card any) (messageID, chatID string, err error)
	UpdateCard(ctx context.Context, messageID string, card any) error
}

type larkSupervisor struct {
	sender       cardSender
	grants       *lark.Grants
	sessionFor   sessionForFunc
	adminReq     adminRequestFunc
	portalOrigin string
	logf         func(string, ...any)

	reconcileEvery time.Duration
	retryMin       time.Duration
	retryMax       time.Duration
	now            func() time.Time
	waitRetryFn    func(context.Context, time.Duration) bool

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	watchers map[string]*larkWatcher
	stopped  map[string]larkWatcherStopped
	dialLogs map[string]time.Time
	wake     chan struct{}

	actionMu sync.Mutex
	actions  map[string]larkActionRecord
	closing  bool

	healthMu sync.RWMutex
	health   map[string]larkDeliveryHealth

	wg sync.WaitGroup
}

type larkRuntime struct {
	cancel     context.CancelFunc
	supervisor *larkSupervisor
	consumerWG sync.WaitGroup
}

type larkActionRecord struct {
	ns        string
	device    string
	email     string
	messageID string
	expiresAt time.Time
	pending   *console.Pending
	pairing   *console.PendingPairing

	inFlight       bool
	naturalClaimed bool
	naturalDone    chan struct{}
	waitNatural    <-chan struct{}
}

type larkDeliveryHealth struct {
	AttemptedAt         time.Time `json:"attempted_at"`
	Result              string    `json:"result"`
	Kind                string    `json:"kind"`
	Error               string    `json:"error,omitempty"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
}

type larkWatcher struct {
	watchHandle
	sup    *larkSupervisor
	ns     string
	device string

	mu     sync.RWMutex
	config deviceLarkApproval
}

// larkWatcherStopped records a watcher stopped on a permanent dial error so
// reconcile leaves it stopped until its config or device registration changes.
type larkWatcherStopped struct {
	StopReason string
	StoppedAt  time.Time
	config     deviceLarkApproval
}

type larkWatcherStop struct {
	cause  error
	config deviceLarkApproval
}

func (e *larkWatcherStop) Error() string { return e.cause.Error() }
func (e *larkWatcherStop) Unwrap() error { return e.cause }

type seenPending struct {
	pending   console.Pending
	nonce     string
	messageID string
}

type seenPairing struct {
	pairing   console.PendingPairing
	nonce     string
	messageID string
}

func newLarkSupervisor(s *Server, sender cardSender, grants *lark.Grants) *larkSupervisor {
	return &larkSupervisor{
		sender: sender,
		grants: grants,
		sessionFor: func(ctx context.Context, ns, device string) (deviceSession, error) {
			return s.deviceConnFor(ctx, ns, device)
		},
		adminReq:       s.adminReq,
		portalOrigin:   s.publicOrigin,
		logf:           log.Printf,
		reconcileEvery: approvalReconcileInterval,
		retryMin:       approvalRetryMin,
		retryMax:       approvalRetryMax,
		now:            time.Now,
		waitRetryFn:    waitContext,
		watchers:       make(map[string]*larkWatcher),
		stopped:        make(map[string]larkWatcherStopped),
		dialLogs:       make(map[string]time.Time),
		actions:        make(map[string]larkActionRecord),
		health:         make(map[string]larkDeliveryHealth),
		wake:           make(chan struct{}, 1),
	}
}

// Start runs the resident approval workflows: approval phone whenever the
// console dialer is configured, and Feishu when both app credentials are set.
func (s *Server) Start(parent context.Context) {
	s.larkMu.Lock()
	if s.larkStarted {
		s.larkMu.Unlock()
		return
	}
	s.larkStarted = true
	if s.dialer != nil && s.phone == nil {
		s.phone = newPhoneSupervisor(s)
		s.phone.start(parent)
	}
	appID := os.Getenv("WANCTL_LARK_APP_ID")
	appSecret := os.Getenv("WANCTL_LARK_APP_SECRET")
	if appID == "" || appSecret == "" {
		s.larkMu.Unlock()
		log.Printf("lark approval disabled: WANCTL_LARK_APP_ID and WANCTL_LARK_APP_SECRET are not both configured")
		return
	}

	ctx, cancel := context.WithCancel(parent)
	supervisor := newLarkSupervisor(s, lark.NewClient(appID, appSecret), lark.NewGrants())
	runtime := &larkRuntime{cancel: cancel, supervisor: supervisor}
	consumer, consumerErr := lark.NewConsumer(appID, appSecret, supervisor.actionHandler)
	supervisor.start(ctx)
	if consumerErr == nil {
		runtime.consumerWG.Add(1)
	}
	s.larkRuntime = runtime
	s.larkMu.Unlock()

	if consumerErr != nil {
		log.Printf("lark callback consumer disabled: %v", consumerErr)
		return
	}
	go func() {
		defer runtime.consumerWG.Done()
		if err := consumer.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("lark callback consumer stopped: %v", err)
		}
	}()
}

// Close stops resident approval goroutines and closes pooled console sessions.
func (s *Server) Close() {
	s.larkMu.Lock()
	runtime, phone := s.larkRuntime, s.phone
	s.larkRuntime, s.phone = nil, nil
	s.larkMu.Unlock()
	if phone != nil {
		phone.stop()
	}
	if runtime != nil {
		runtime.cancel()
		runtime.supervisor.stop()
		runtime.supervisor.wait()
		runtime.consumerWG.Wait()
	}

	s.mu.Lock()
	for key, conn := range s.conns {
		conn.close()
		delete(s.conns, key)
	}
	s.mu.Unlock()
}

func (s *Server) triggerLarkReconcile() {
	s.larkMu.Lock()
	runtime := s.larkRuntime
	s.larkMu.Unlock()
	if runtime != nil {
		runtime.supervisor.triggerReconcile()
	}
}

func (s *larkSupervisor) start(parent context.Context) {
	s.ctx, s.cancel = context.WithCancel(parent)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		runReconcileLoop(s.ctx, s.reconcileEvery, s.wake, s.reconcile,
			func(err error) { s.logf("lark approval reconcile: %v", err) }, s.cancelAllWatchers)
	}()
}

func (s *larkSupervisor) stop() {
	s.actionMu.Lock()
	s.closing = true
	s.actionMu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *larkSupervisor) wait()             { s.wg.Wait() }
func (s *larkSupervisor) triggerReconcile() { signalWake(s.wake) }

func (s *larkSupervisor) reconcile() error {
	configs, err := s.loadConfigs()
	if err != nil {
		return err
	}
	s.applyConfigs(configs)
	return nil
}

// loadConfigs enumerates namespaces because /admin/devices/lark is namespace-scoped.
func (s *larkSupervisor) loadConfigs() ([]deviceLarkApproval, error) {
	var users struct {
		Namespaces []string `json:"namespaces"`
	}
	if err := adminDecodeGet(s.adminReq, "list namespaces", "/admin/users", nil, &users); err != nil {
		return nil, err
	}
	sort.Strings(users.Namespaces)

	configs := make([]deviceLarkApproval, 0)
	for _, ns := range users.Namespaces {
		var registered map[string]string
		if s.hasStoppedWatcher(ns) {
			var err error
			if registered, err = s.loadRegisteredDevices(ns); err != nil {
				return nil, err
			}
		}
		var out struct {
			Devices []deviceLarkApproval `json:"devices"`
		}
		if err := adminDecodeGet(s.adminReq, "list lark devices for "+ns, "/admin/devices/lark", url.Values{"namespace": {ns}}, &out); err != nil {
			return nil, err
		}
		for i := range out.Devices {
			out.Devices[i].Namespace = ns
			out.Devices[i].RegisteredFingerprint = registered[out.Devices[i].Device]
			if out.Devices[i].ApprovalEnabled {
				configs = append(configs, out.Devices[i])
			}
		}
	}
	return configs, nil
}

func (s *larkSupervisor) hasStoppedWatcher(ns string) bool {
	prefix := ns + "/"
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.stopped {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func (s *larkSupervisor) loadRegisteredDevices(ns string) (map[string]string, error) {
	devices, err := fetchNamespaceDevices(s.adminReq, "list registered devices for "+ns, ns)
	if err != nil {
		return nil, err
	}
	registered := make(map[string]string, len(devices))
	for _, d := range devices {
		if orDefault(d.Owner, ns) == ns && d.Name != "" && d.Fingerprint != "" {
			registered[d.Name] = d.Fingerprint
		}
	}
	return registered, nil
}

func (s *larkSupervisor) recordHealth(ns, device, kind string, err error) {
	key := larkDeviceKey(ns, device)
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	health := s.health[key]
	// Reconnecting only clears a dial failure; do not mask a failed card delivery.
	if kind == "dial" && err == nil && health.Kind != "" && health.Kind != "dial" {
		return
	}
	health.AttemptedAt = time.Now().UTC()
	health.Kind = kind
	if err == nil {
		health.Result, health.Error, health.ConsecutiveFailures = "success", "", 0
	} else {
		health.Result = "failure"
		health.Error = truncateLarkHealthError(err.Error())
		health.ConsecutiveFailures++
	}
	if s.health == nil {
		s.health = make(map[string]larkDeliveryHealth)
	}
	s.health[key] = health
}

func (s *larkSupervisor) deliveryHealth(ns, device string) *larkDeliveryHealth {
	s.healthMu.RLock()
	health, ok := s.health[larkDeviceKey(ns, device)]
	s.healthMu.RUnlock()
	if !ok {
		return nil
	}
	return &health
}

func (s *larkSupervisor) clearHealth(key string) {
	s.healthMu.Lock()
	delete(s.health, key)
	s.healthMu.Unlock()
}

func truncateLarkHealthError(message string) string {
	runes := []rune(message)
	if len(runes) <= larkHealthErrorRunes {
		return message
	}
	return string(runes[:larkHealthErrorRunes]) + "..."
}

func (s *larkSupervisor) applyConfigs(configs []deviceLarkApproval) {
	desired := make(map[string]deviceLarkApproval, len(configs))
	for _, cfg := range configs {
		if cfg.Namespace != "" && cfg.Device != "" && cfg.NotifyEmail != "" && cfg.ApprovalEnabled {
			desired[larkDeviceKey(cfg.Namespace, cfg.Device)] = cfg
		}
	}

	s.mu.Lock()
	var stopping []*larkWatcher
	var stoppingKeys []string
	// Keep permanently stopped watchers stopped until config or registration changes.
	for key, stop := range s.stopped {
		cfg, ok := desired[key]
		if !ok {
			delete(s.stopped, key)
			continue
		}
		if cfg == stop.config {
			delete(desired, key)
			continue
		}
		delete(s.stopped, key)
	}
	for key, watcher := range s.watchers {
		cfg, ok := desired[key]
		if !ok {
			delete(s.watchers, key)
			stopping = append(stopping, watcher)
			stoppingKeys = append(stoppingKeys, key)
			continue
		}
		watcher.setConfig(cfg)
		delete(desired, key)
	}
	for key, cfg := range desired {
		s.startWatcherLocked(key, cfg)
	}
	s.mu.Unlock()

	for i, watcher := range stopping {
		watcher.stop()
		s.clearHealth(stoppingKeys[i])
	}
	s.pruneActions(time.Now())
}

func (s *larkSupervisor) startWatcherLocked(key string, cfg deviceLarkApproval) {
	ctx, cancel := context.WithCancel(s.ctx)
	watcher := &larkWatcher{
		watchHandle: watchHandle{cancel: cancel, done: make(chan struct{})},
		sup:         s, ns: cfg.Namespace, device: cfg.Device, config: cfg,
	}
	s.watchers[key] = watcher
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := watcher.run(ctx)
		close(watcher.done)
		s.watcherDone(key, watcher, err)
	}()
}

func (s *larkSupervisor) watcherDone(key string, watcher *larkWatcher, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watchers[key] != watcher {
		return
	}
	delete(s.watchers, key)
	if !isPermanentLarkDialError(err) {
		return
	}
	var stop *larkWatcherStop
	cfg := watcher.getConfig()
	if errors.As(err, &stop) {
		cfg = stop.config
	}
	if current := watcher.getConfig(); current != cfg {
		s.startWatcherLocked(key, current)
		return
	}
	s.stopped[key] = larkWatcherStopped{StopReason: err.Error(), StoppedAt: s.currentTime(), config: cfg}
	// Publish through delivery health so the portal surfaces the stop reason.
	s.recordHealth(watcher.ns, watcher.device, "dial", err)
}

func (s *larkSupervisor) cancelAllWatchers() {
	s.mu.Lock()
	watchers := make([]*larkWatcher, 0, len(s.watchers))
	for key, watcher := range s.watchers {
		delete(s.watchers, key)
		watchers = append(watchers, watcher)
	}
	s.mu.Unlock()
	for _, w := range watchers {
		w.cancel()
	}
	for _, w := range watchers {
		<-w.done
	}
}

func (w *larkWatcher) setConfig(cfg deviceLarkApproval) {
	w.mu.Lock()
	w.config = cfg
	w.mu.Unlock()
}

func (w *larkWatcher) getConfig() deviceLarkApproval {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.config
}

func (w *larkWatcher) run(ctx context.Context) error {
	seenPending := make(map[string]seenPending)
	seenPairings := make(map[string]seenPairing)
	dialFailures := 0
	return residentWatch{
		ns: w.ns, device: w.device, wait: approvalWait,
		sessionFor: w.sup.sessionFor,
		retryMin:   w.sup.retryMin,
		retryMax:   w.sup.retryMax,
		waitRetry:  w.sup.waitRetryFn,
		logf:       w.sup.logf,
		logPrefix:  "lark approval",
		onDial: func(err error) error {
			w.sup.recordHealth(w.ns, w.device, "dial", err)
			if err == nil {
				dialFailures = 0
				return nil
			}
			dialFailures++
			if w.sup.shouldLogDial(larkDeviceKey(w.ns, w.device), w.sup.currentTime()) {
				w.sup.logf("lark approval cannot reach %s (dial attempt %d): %v",
					larkDeviceKey(w.ns, w.device), dialFailures, err)
			}
			if isPermanentLarkDialError(err) {
				return &larkWatcherStop{cause: err, config: w.getConfig()}
			}
			return nil
		},
		onState: func(ctx context.Context, _ deviceSession, state console.State, wait time.Duration) {
			w.reconcileState(ctx, state, seenPending, seenPairings, wait)
		},
	}.run(ctx)
}

func isPermanentLarkDialError(err error) bool {
	var registrationErr *deviceRegistrationError
	return errors.As(err, &registrationErr)
}

func (s *larkSupervisor) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *larkSupervisor) shouldLogDial(key string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dialLogs == nil {
		s.dialLogs = make(map[string]time.Time)
	}
	if last := s.dialLogs[key]; !last.IsZero() && now.Sub(last) < larkDialLogInterval {
		return false
	}
	s.dialLogs[key] = now
	return true
}

func (w *larkWatcher) sendCard(ctx context.Context, email, kind, itemID, pendingID, pairingFP string, ttl time.Duration, build func(nonce string) any, pending *console.Pending, pairing *console.PendingPairing) (nonce, messageID string, sent bool) {
	key := larkDeviceKey(w.ns, w.device)
	grant, err := w.sup.grants.Issue(w.ns, w.device, pendingID, pairingFP, "", ttl)
	if err != nil {
		w.sup.recordHealth(w.ns, w.device, kind, err)
		w.sup.logf("lark %s issue grant for %s/%s: %v", kind, key, itemID, err)
		return "", "", false
	}
	messageID, chatID, err := w.sup.sender.SendCard(ctx, email, build(grant.Nonce))
	if err != nil {
		w.sup.recordHealth(w.ns, w.device, kind, err)
		w.sup.logf("lark %s send card for %s/%s: %v", kind, key, itemID, err)
		return "", "", false
	}
	w.sup.recordHealth(w.ns, w.device, kind, nil)
	if _, err := w.sup.grants.BindChat(grant.Nonce, chatID); err != nil {
		w.sup.logf("lark %s bind card for %s/%s: %v", kind, key, itemID, err)
		_ = w.sup.sender.UpdateCard(ctx, messageID, lark.ActionFailedCard("卡片授权绑定失败，请返回门户处理"))
		return grant.Nonce, messageID, true
	}
	w.sup.storeAction(grant.Nonce, larkActionRecord{
		ns: w.ns, device: w.device, email: email, messageID: messageID,
		expiresAt: grant.ExpiresAt, pending: pending, pairing: pairing,
	})
	return grant.Nonce, messageID, true
}

func (w *larkWatcher) resolveCard(ctx context.Context, kind, itemID, nonce, messageID string, card any) {
	if !w.sup.claimNaturalUpdate(nonce) {
		return
	}
	err := w.sup.sender.UpdateCard(ctx, messageID, card)
	w.sup.finishNaturalUpdate(nonce)
	if err != nil {
		w.sup.logf("lark %s resolve card for %s/%s: %v", kind, larkDeviceKey(w.ns, w.device), itemID, err)
	}
}

func (w *larkWatcher) reconcileState(ctx context.Context, state console.State, pendingSeen map[string]seenPending, pairingSeen map[string]seenPairing, wait time.Duration) {
	cfg := w.getConfig()
	currentPending := make(map[string]struct{}, len(state.Pending))
	for _, p := range state.Pending {
		currentPending[p.ID] = struct{}{}
		if _, ok := pendingSeen[p.ID]; ok {
			continue
		}
		cp := p
		if nonce, msgID, sent := w.sendCard(ctx, cfg.NotifyEmail, "approval", p.ID, p.ID, "", wait,
			func(nonce string) any { return lark.ApprovalCard(w.device, p, nonce, w.sup.deviceURL(w.device), wait) },
			&cp, nil); sent {
			pendingSeen[p.ID] = seenPending{pending: p, nonce: nonce, messageID: msgID}
		}
	}
	for id, seen := range pendingSeen {
		if _, ok := currentPending[id]; !ok {
			w.resolveCard(ctx, "approval", id, seen.nonce, seen.messageID,
				lark.ResolvedCard(w.device, seen.pending, "已结束（已处理或超时）", "设备"))
			delete(pendingSeen, id)
		}
	}

	currentPairings := make(map[string]struct{}, len(state.PendingPairings))
	for _, p := range state.PendingPairings {
		currentPairings[p.FP] = struct{}{}
		if _, ok := pairingSeen[p.FP]; ok {
			continue
		}
		cp := p
		if nonce, msgID, sent := w.sendCard(ctx, cfg.NotifyEmail, "pairing", p.FP, "", p.FP, approvalPairingWait,
			func(nonce string) any {
				return lark.PairingCard(w.device, p, nonce, w.sup.deviceURL(w.device), cfg.PairingFromCard)
			}, nil, &cp); sent {
			pairingSeen[p.FP] = seenPairing{pairing: p, nonce: nonce, messageID: msgID}
		}
	}
	for fp, seen := range pairingSeen {
		if _, ok := currentPairings[fp]; !ok {
			w.resolveCard(ctx, "pairing", fp, seen.nonce, seen.messageID,
				lark.ResolvedPairingCard(w.device, seen.pairing, "已结束（已处理或超时）", "设备"))
			delete(pairingSeen, fp)
		}
	}
	w.sup.pruneActions(time.Now())
}

// deviceURL builds an absolute portal link for Lark cards (clients cannot
// resolve relative URLs); falls back to config.DefaultPortal or path-only.
func (s *larkSupervisor) deviceURL(device string) string {
	origin := s.portalOrigin
	if origin == "" {
		origin = strings.TrimRight(config.DefaultPortal, "/")
	}
	return origin + "/#device/" + url.PathEscape(device)
}

func (s *larkSupervisor) storeAction(nonce string, record larkActionRecord) {
	s.actionMu.Lock()
	record.naturalDone = make(chan struct{})
	s.actions[nonce] = record
	s.actionMu.Unlock()
}

// claimNaturalUpdate arbitrates the card-update race between a callback driving
// the decision and the watcher resolving a disappeared request.
func (s *larkSupervisor) claimNaturalUpdate(nonce string) bool {
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	record, ok := s.actions[nonce]
	if !ok {
		return true
	}
	if record.inFlight {
		return false
	}
	record.naturalClaimed = true
	s.actions[nonce] = record
	return true
}

func (s *larkSupervisor) finishNaturalUpdate(nonce string) {
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	record, ok := s.actions[nonce]
	if !ok || !record.naturalClaimed || record.naturalDone == nil {
		return
	}
	close(record.naturalDone)
	record.naturalDone = nil
	s.actions[nonce] = record
}

func (s *larkSupervisor) forgetAction(nonce string) {
	s.actionMu.Lock()
	delete(s.actions, nonce)
	s.actionMu.Unlock()
}

func (s *larkSupervisor) pruneActions(now time.Time) {
	s.actionMu.Lock()
	for nonce, record := range s.actions {
		if !now.Before(record.expiresAt) {
			delete(s.actions, nonce)
		}
	}
	s.actionMu.Unlock()
}

func (s *larkSupervisor) actionHandler(ctx context.Context, action lark.CardAction) lark.CardReply {
	grant, err := s.grants.Consume(action.Nonce, action.ChatID, action.EventID)
	if err != nil {
		// Toast only: never update an attacker-supplied message ID on an unauthorized callback.
		return lark.CardReply{ToastText: grantFailureToast(err)}
	}

	s.actionMu.Lock()
	record, ok := s.actions[action.Nonce]
	if ok {
		record.inFlight = true
		if record.naturalClaimed && record.naturalDone != nil {
			record.waitNatural = record.naturalDone
		}
		s.actions[action.Nonce] = record
	}
	s.actionMu.Unlock()
	if !ok {
		return lark.CardReply{ToastText: "该审批已失效，请返回门户查看当前状态"}
	}

	if !s.launch(func(ctx context.Context) { s.resolveAction(ctx, action, grant, record) }) {
		return lark.CardReply{ToastText: "服务正在关闭，请返回门户处理"}
	}
	if action.Verdict == "n" {
		return lark.CardReply{ToastText: "已收到，正在拒绝"}
	}
	return lark.CardReply{ToastText: "已收到，正在处理"}
}

func grantFailureToast(err error) string {
	switch {
	case errors.Is(err, lark.ErrChatMismatch):
		return "这张卡不属于当前会话，操作已拒绝"
	case errors.Is(err, lark.ErrNonceConsumed):
		return "该审批已处理，请勿重复操作"
	case errors.Is(err, lark.ErrGrantExpired):
		return "该审批已过期，请返回门户查看当前状态"
	case errors.Is(err, lark.ErrEventDuplicate):
		return "该操作已收到，请勿重复点击"
	case errors.Is(err, lark.ErrGrantUnbound):
		return "卡片尚未完成授权绑定，请返回门户处理"
	case errors.Is(err, lark.ErrGrantNotFound):
		return "该审批已失效或服务已重启"
	default:
		return "卡片授权无效，操作已拒绝"
	}
}

func (s *larkSupervisor) launch(fn func(context.Context)) bool {
	s.actionMu.Lock()
	if s.closing || s.ctx == nil {
		s.actionMu.Unlock()
		return false
	}
	s.wg.Add(1)
	ctx := s.ctx
	s.actionMu.Unlock()
	go func() {
		defer s.wg.Done()
		fn(ctx)
	}()
	return true
}

func (s *larkSupervisor) resolveAction(ctx context.Context, action lark.CardAction, grant lark.Grant, record larkActionRecord) {
	session, err := s.sessionFor(ctx, grant.NS, grant.Device)
	actor, result := "lark:"+record.email, "已处理"
	if err == nil {
		switch {
		case grant.PendingID != "":
			err = session.decide(grant.PendingID, action.Verdict, actor)
			result = "已允许"
			if action.Verdict == "n" {
				result = "已拒绝"
			}
		case grant.PairingFP != "":
			err = session.pairDecide(grant.PairingFP, action.Verdict)
			result = "已拒绝"
			if action.Verdict == "y" {
				result = "已信任"
			}
		default:
			err = errors.New("callback target is missing")
		}
	}
	if err != nil {
		result, actor = "请求已失效（设备未接受决策）", "系统"
		s.logf("lark callback decision for %s: %v", larkDeviceKey(grant.NS, grant.Device), err)
	}
	if record.waitNatural != nil {
		select {
		case <-ctx.Done():
			return
		case <-record.waitNatural:
		}
	}

	var card any
	if record.pending != nil {
		card = lark.ResolvedCard(grant.Device, *record.pending, result, actor)
	} else {
		card = lark.ResolvedPairingCard(grant.Device, *record.pairing, result, actor)
	}
	// Use record.messageID (from our send), never callback-supplied action.MessageID.
	if err := s.sender.UpdateCard(ctx, record.messageID, card); err != nil {
		s.logf("lark callback result card update for %s: %v", larkDeviceKey(grant.NS, grant.Device), err)
	}
	s.forgetAction(action.Nonce)
}
