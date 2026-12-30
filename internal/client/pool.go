package client

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"io"
	"maps"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
)

const (
	defaultPoolIdleTTL       = 30 * time.Second
	defaultPoolMaxIdlePerKey = 2
	defaultPoolMaxTotalIdle  = 16
	defaultPeerCacheTTL      = 5 * time.Second
	maxResolveCacheEntries   = 512
	maxPeerCacheEntries      = 128
)

// PoolOptions configures a SessionPool. Zero or negative values fall back to
// safe defaults.
type PoolOptions struct {
	IdleTTL       time.Duration // max time an idle mTLS conn stays pooled (default 30s)
	MaxIdlePerKey int           // max idle conns per isolated key (default 2)
	MaxTotalIdle  int           // max idle conns across all keys (default 16)
	PeerCacheTTL  time.Duration // short TTL for /peers and /resolve caches (default 5s)
}

type peerCacheKey struct {
	relayURL  string
	tokenHash [32]byte
	transport string
}

type resolveCacheKey struct {
	relayURL  string
	tokenHash [32]byte
	transport string
	rawTarget string
}

// poolKey isolates pooled mTLS sessions so different callers, namespaces,
// tokens, transports, labels, names, pins, or targets never share a socket.
// Raw tokens are never stored in keys or exposed in formatted output.
type poolKey struct {
	relayURL  string
	tokenHash [32]byte
	transport string
	lan       bool
	callerFP  string
	label     string
	name      string
	pinFP     string
	target    string // canonical "owner/device"
}

type peerCacheEntry struct {
	info     peerInfo
	storedAt time.Time
}

type resolveCacheEntry struct {
	target       string
	legacyTarget string
	nodeID       string
	nodeURL      string
	storedAt     time.Time
}

func (e resolveCacheEntry) dialRelay(fallback string) string {
	if e.nodeURL != "" {
		return e.nodeURL
	}
	return fallback
}

// idleReader parks a single Read of up to one 5-byte protocol frame header on
// an idle WebSocket TLS conn so peer/relay closes are noticed immediately with
// zero network traffic and before any mutating request writes onto a dead conn.
type idleReader struct {
	conn   *tls.Conn
	buf    [5]byte
	n      int
	off    int
	err    error
	done   chan struct{}
	active bool
}

type pooledEntry struct {
	key        poolKey
	conn       *tls.Conn
	idleSince  time.Time
	watch      *idleReader
	checkedOut atomic.Bool
	inPool     bool // guarded by SessionPool.mu
}

type pooledConn struct {
	*tls.Conn
	watch *idleReader
}

func (c *pooledConn) Read(p []byte) (int, error) {
	if w := c.watch; w != nil {
		if w.active {
			<-w.done
			w.active = false
		}
		if w.off < w.n {
			n := copy(p, w.buf[w.off:w.n])
			w.off += n
			if w.off == w.n && w.err == nil {
				c.watch = nil
			}
			return n, nil
		}
		err := w.err
		c.watch = nil
		if err != nil {
			return 0, err
		}
	}
	return c.Conn.Read(p)
}

// SessionPool caches authenticated KindHello mTLS sessions and short-TTL relay
// peer/resolve lookups for reuse across sequential Client RPCs. Pooling is
// opt-in via Client.UseSessionPool and safe for concurrent use.
type SessionPool struct {
	idleTTL       time.Duration
	maxIdlePerKey int
	maxTotalIdle  int
	peerCacheTTL  time.Duration
	clock         func() time.Time // nil in production; set in deterministic tests

	mu      sync.Mutex
	closed  bool
	conns   map[poolKey][]*pooledEntry
	total   int
	peers   map[peerCacheKey]peerCacheEntry
	resolve map[resolveCacheKey]resolveCacheEntry
	timer   *time.Timer
}

// NewSessionPool returns a SessionPool configured with default limits and TTLs.
func NewSessionPool() *SessionPool {
	return NewSessionPoolWith(PoolOptions{})
}

// NewSessionPoolWith returns a SessionPool with explicit options.
func NewSessionPoolWith(opts PoolOptions) *SessionPool {
	if opts.IdleTTL <= 0 {
		opts.IdleTTL = defaultPoolIdleTTL
	}
	if opts.MaxIdlePerKey <= 0 {
		opts.MaxIdlePerKey = defaultPoolMaxIdlePerKey
	}
	if opts.MaxTotalIdle <= 0 {
		opts.MaxTotalIdle = defaultPoolMaxTotalIdle
	}
	if opts.MaxIdlePerKey > opts.MaxTotalIdle {
		opts.MaxIdlePerKey = opts.MaxTotalIdle
	}
	if opts.PeerCacheTTL <= 0 {
		opts.PeerCacheTTL = defaultPeerCacheTTL
	}
	return &SessionPool{
		idleTTL:       opts.IdleTTL,
		maxIdlePerKey: opts.MaxIdlePerKey,
		maxTotalIdle:  opts.MaxTotalIdle,
		peerCacheTTL:  opts.PeerCacheTTL,
		conns:         make(map[poolKey][]*pooledEntry),
		peers:         make(map[peerCacheKey]peerCacheEntry),
		resolve:       make(map[resolveCacheKey]resolveCacheEntry),
	}
}

// UseSessionPool attaches pool to c so standard KindHello RPCs and peer/target
// resolution reuse warm authenticated connections and short-TTL cache entries.
// Pass nil to disable pooling on c.
func (c *Client) UseSessionPool(pool *SessionPool) { c.pool = pool }

var ErrOutcomeUnknown = errors.New("outcome_unknown")

// UseSingleAttemptPool is for a controller that has already accepted a local
// request. Even a stale pooled carrier must not cause another submission.
func (c *Client) UseSingleAttemptPool(pool *SessionPool) {
	c.pool = pool
	c.singleAttempt = true
}

func (p *SessionPool) now() time.Time {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now()
}

func (p *SessionPool) idleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

func (p *SessionPool) get(key poolKey) *pooledEntry {
	var evicted []*pooledEntry
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	now := p.now()
	list := p.conns[key]
	var chosen *pooledEntry
	for len(list) > 0 {
		// LIFO: prefer the most recently used conn (least likely to be NAT-reaped).
		last := len(list) - 1
		e := list[last]
		list[last] = nil
		list = list[:last]
		e.inPool = false
		p.total--
		if now.Sub(e.idleSince) >= p.idleTTL {
			evicted = append(evicted, e)
			continue
		}
		if !e.checkedOut.CompareAndSwap(false, true) {
			// watchIdle already claimed and is closing this entry.
			continue
		}
		if e.watch != nil {
			select {
			case <-e.watch.done:
				// Peer sent EOF or unsolicited bytes before checkout completed.
				evicted = append(evicted, e)
				continue
			default:
			}
		}
		chosen = e
		break
	}
	if len(list) == 0 {
		delete(p.conns, key)
	} else {
		p.conns[key] = list
	}
	if p.total == 0 {
		p.scheduleTimerLocked(now)
	}
	p.mu.Unlock()
	closeEntries(evicted, false)
	return chosen
}

func (p *SessionPool) put(key poolKey, conn *tls.Conn) {
	if p == nil || conn == nil {
		closeTLSConn(conn)
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		closeTLSConn(conn)
		return
	}
	now := p.now()
	evicted := p.evictExpiredLocked(now)

	if list := p.conns[key]; len(list) >= p.maxIdlePerKey {
		drop := len(list) - p.maxIdlePerKey + 1
		for i := range drop {
			old := list[i]
			old.inPool = false
			evicted = append(evicted, old)
			list[i] = nil
		}
		p.total -= drop
		list = append(list[:0], list[drop:]...)
		if len(list) == 0 {
			delete(p.conns, key)
		} else {
			p.conns[key] = list
		}
	}
	for p.total >= p.maxTotalIdle {
		old := p.popOldestLocked()
		if old == nil {
			break
		}
		evicted = append(evicted, old)
	}

	entry := &pooledEntry{key: key, conn: conn, idleSince: now, inPool: true}
	// Watch idle non-HTTP (WebSocket) connections with a zero-traffic parked
	// read. HTTP connections avoid idle /h/down polling and reject writes on
	// closed sessions with HTTP 401/404/410 on /h/up instead.
	if key.transport != "http" || key.lan {
		r := &idleReader{conn: conn, done: make(chan struct{}), active: true}
		entry.watch = r
		go p.watchIdle(entry, r)
	}
	p.conns[key] = append(p.conns[key], entry)
	p.total++
	p.scheduleTimerLocked(now)
	p.mu.Unlock()
	closeEntries(evicted, false)
}

func (p *SessionPool) watchIdle(entry *pooledEntry, r *idleReader) {
	n, err := r.conn.Read(r.buf[:])
	r.n = n
	r.err = err
	close(r.done)
	if entry.checkedOut.CompareAndSwap(false, true) {
		p.removeEntry(entry)
		closeTLSConn(entry.conn)
	}
}

func (p *SessionPool) removeEntry(entry *pooledEntry) {
	p.mu.Lock()
	if !entry.inPool {
		p.mu.Unlock()
		return
	}
	list := p.conns[entry.key]
	for i, e := range list {
		if e == entry {
			copy(list[i:], list[i+1:])
			list[len(list)-1] = nil
			list = list[:len(list)-1]
			entry.inPool = false
			p.total--
			break
		}
	}
	if len(list) == 0 {
		delete(p.conns, entry.key)
	} else {
		p.conns[entry.key] = list
	}
	p.scheduleTimerLocked(p.now())
	p.mu.Unlock()
}

func (p *SessionPool) popOldestLocked() *pooledEntry {
	var (
		oldestKey poolKey
		oldestIdx = -1
		oldestAt  time.Time
	)
	for k, list := range p.conns {
		if len(list) == 0 {
			continue
		}
		// Entries in each key's slice are appended in non-decreasing idleSince order.
		if oldestIdx == -1 || list[0].idleSince.Before(oldestAt) {
			oldestKey = k
			oldestIdx = 0
			oldestAt = list[0].idleSince
		}
	}
	if oldestIdx == -1 {
		return nil
	}
	list := p.conns[oldestKey]
	old := list[0]
	copy(list, list[1:])
	list[len(list)-1] = nil
	list = list[:len(list)-1]
	if len(list) == 0 {
		delete(p.conns, oldestKey)
	} else {
		p.conns[oldestKey] = list
	}
	old.inPool = false
	p.total--
	return old
}

func (p *SessionPool) evictExpiredLocked(now time.Time) []*pooledEntry {
	var evicted []*pooledEntry
	for k, list := range p.conns {
		keep := list[:0]
		for _, e := range list {
			if now.Sub(e.idleSince) >= p.idleTTL {
				e.inPool = false
				p.total--
				evicted = append(evicted, e)
				continue
			}
			keep = append(keep, e)
		}
		for i := len(keep); i < len(list); i++ {
			list[i] = nil
		}
		if len(keep) == 0 {
			delete(p.conns, k)
		} else {
			p.conns[k] = keep
		}
	}
	return evicted
}

func (p *SessionPool) evictExpired() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	now := p.now()
	evicted := p.evictExpiredLocked(now)
	p.pruneCachesLocked(now)
	p.scheduleTimerLocked(now)
	p.mu.Unlock()
	closeEntries(evicted, false)
}

func (p *SessionPool) pruneCachesLocked(now time.Time) {
	for k, e := range p.peers {
		if now.Sub(e.storedAt) >= p.peerCacheTTL {
			delete(p.peers, k)
		}
	}
	for k, e := range p.resolve {
		if now.Sub(e.storedAt) >= p.peerCacheTTL {
			delete(p.resolve, k)
		}
	}
}

func (p *SessionPool) scheduleTimerLocked(now time.Time) {
	if p.clock != nil || p.closed || p.total == 0 {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		return
	}
	var earliest time.Time
	for _, list := range p.conns {
		if len(list) == 0 {
			continue
		}
		exp := list[0].idleSince.Add(p.idleTTL)
		if earliest.IsZero() || exp.Before(earliest) {
			earliest = exp
		}
	}
	delay := earliest.Sub(now)
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	if p.timer == nil {
		p.timer = time.AfterFunc(delay, p.evictExpired)
	} else {
		p.timer.Reset(delay)
	}
}

func (p *SessionPool) drainConnsLocked() []*pooledEntry {
	evicted := make([]*pooledEntry, 0, p.total)
	for k, list := range p.conns {
		for _, e := range list {
			e.inPool = false
			evicted = append(evicted, e)
		}
		delete(p.conns, k)
	}
	p.total = 0
	return evicted
}

// Invalidate drops cached peer/resolve entries and closes idle pooled
// connections associated with target (either a bare name/alias or a canonical
// "owner/device"). An empty target clears all cached entries and idle conns.
func (p *SessionPool) Invalidate(target string) {
	if p == nil {
		return
	}
	target = strings.TrimSpace(target)
	var evicted []*pooledEntry
	p.mu.Lock()
	if target == "" {
		evicted = p.drainConnsLocked()
		clear(p.peers)
		clear(p.resolve)
	} else {
		targets := map[string]struct{}{target: {}}
		for k, v := range p.resolve {
			if k.rawTarget == target || v.target == target {
				targets[v.target] = struct{}{}
				delete(p.resolve, k)
			}
		}
		for k, list := range p.conns {
			if _, hit := targets[k.target]; hit || matchesBareTarget(k.target, target) {
				for _, e := range list {
					e.inPool = false
					evicted = append(evicted, e)
				}
				p.total -= len(list)
				delete(p.conns, k)
			}
		}
		p.invalidatePeersLocked(target, targets)
	}
	p.scheduleTimerLocked(p.now())
	p.mu.Unlock()
	closeEntries(evicted, false)
}

func (p *SessionPool) invalidateScope(scope peerCacheKey) {
	if p == nil {
		return
	}
	var evicted []*pooledEntry
	p.mu.Lock()
	delete(p.peers, scope)
	for k := range p.resolve {
		if k.relayURL == scope.relayURL && k.tokenHash == scope.tokenHash && k.transport == scope.transport {
			delete(p.resolve, k)
		}
	}
	for k, list := range p.conns {
		if k.relayURL == scope.relayURL && k.tokenHash == scope.tokenHash && k.transport == scope.transport {
			for _, e := range list {
				e.inPool = false
				evicted = append(evicted, e)
			}
			p.total -= len(list)
			delete(p.conns, k)
		}
	}
	p.scheduleTimerLocked(p.now())
	p.mu.Unlock()
	closeEntries(evicted, false)
}

func (p *SessionPool) invalidatePeersLocked(target string, targets map[string]struct{}) {
	owner, _, qualified := splitOwnerDevice(target)
	if !qualified {
		clear(p.peers)
		return
	}
	for pk, e := range p.peers {
		if e.info.Namespace == owner {
			delete(p.peers, pk)
			continue
		}
		for _, sd := range e.info.Shared {
			if _, hit := targets[sd.Target]; hit {
				delete(p.peers, pk)
				break
			}
		}
	}
}

func matchesBareTarget(canonical, target string) bool {
	if strings.Contains(target, "/") {
		return false
	}
	_, dev, ok := splitOwnerDevice(canonical)
	return ok && dev == target
}

// Close closes every idle pooled connection, clears caches, and stops future
// caching. In-flight checked-out connections continue until their RPC finishes
// and are then closed instead of returned to the pool.
func (p *SessionPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	evicted := p.drainConnsLocked()
	clear(p.peers)
	clear(p.resolve)
	p.mu.Unlock()
	closeEntries(evicted, true)
}

func (p *SessionPool) getPeerInfo(key peerCacheKey) (peerInfo, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return peerInfo{}, false
	}
	e, ok := p.peers[key]
	if !ok {
		return peerInfo{}, false
	}
	if p.now().Sub(e.storedAt) >= p.peerCacheTTL {
		delete(p.peers, key)
		return peerInfo{}, false
	}
	return clonePeerInfo(e.info), true
}

func (p *SessionPool) putPeerInfo(key peerCacheKey, info peerInfo) {
	cloned := clonePeerInfo(info)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	now := p.now()
	if len(p.peers) >= maxPeerCacheEntries {
		p.pruneCachesLocked(now)
		if len(p.peers) >= maxPeerCacheEntries {
			var oldestKey peerCacheKey
			var oldestAt time.Time
			first := true
			for k, e := range p.peers {
				if first || e.storedAt.Before(oldestAt) {
					oldestKey, oldestAt, first = k, e.storedAt, false
				}
			}
			delete(p.peers, oldestKey)
		}
	}
	p.peers[key] = peerCacheEntry{info: cloned, storedAt: now}
}

func (p *SessionPool) getResolved(key resolveCacheKey) (resolveCacheEntry, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return resolveCacheEntry{}, false
	}
	e, ok := p.resolve[key]
	if !ok {
		return resolveCacheEntry{}, false
	}
	if p.now().Sub(e.storedAt) >= p.peerCacheTTL {
		delete(p.resolve, key)
		return resolveCacheEntry{}, false
	}
	return e, true
}

func (p *SessionPool) putResolved(key resolveCacheKey, res resolvedTarget) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	now := p.now()
	if len(p.resolve) >= maxResolveCacheEntries {
		p.pruneCachesLocked(now)
		if len(p.resolve) >= maxResolveCacheEntries {
			var oldestKey resolveCacheKey
			var oldestAt time.Time
			first := true
			for k, e := range p.resolve {
				if first || e.storedAt.Before(oldestAt) {
					oldestKey, oldestAt, first = k, e.storedAt, false
				}
			}
			delete(p.resolve, oldestKey)
		}
	}
	p.resolve[key] = resolveCacheEntry{
		target:       res.target,
		legacyTarget: res.legacyTarget,
		nodeID:       res.nodeID,
		nodeURL:      res.nodeURL,
		storedAt:     now,
	}
}

func clonePeerInfo(in peerInfo) peerInfo {
	out := peerInfo{Namespace: in.Namespace, Desktop: maps.Clone(in.Desktop), Display: maps.Clone(in.Display)}
	if in.Devices != nil {
		out.Devices = append([]string(nil), in.Devices...)
	}
	if in.Aliases != nil {
		out.Aliases = make(map[string]string, len(in.Aliases))
		for k, v := range in.Aliases {
			out.Aliases[k] = v
		}
	}
	if in.Shared != nil {
		out.Shared = append([]SharedDevice(nil), in.Shared...)
	}
	return out
}

func closeTLSConn(conn *tls.Conn) error {
	if conn == nil {
		return nil
	}
	// Close the carrier first so TLS close_notify cannot stall on an idle or dead peer.
	// Return the carrier close error (e.g. httpconn surfaces any background /h/up 4xx refusal).
	var ncErr error
	if nc := conn.NetConn(); nc != nil {
		ncErr = nc.Close()
	}
	_ = conn.Close()
	return ncErr
}

func closeEntries(evicted []*pooledEntry, wait bool) {
	for _, e := range evicted {
		closeTLSConn(e.conn)
	}
	if !wait {
		return
	}
	for _, e := range evicted {
		if e.watch != nil {
			<-e.watch.done
		}
	}
}

func (c *Client) tokenDigest() [32]byte {
	return sha256.Sum256([]byte(c.token))
}

func (c *Client) effectiveScopeRelay() string {
	c.nodeMu.Lock()
	sel := c.selectedRelayURL
	c.nodeMu.Unlock()
	if sel != "" {
		return sel
	}
	return c.relayURL
}

func (c *Client) peerKey() peerCacheKey {
	return c.peerKeyFor(c.effectiveScopeRelay())
}

func (c *Client) peerKeyFor(relayURL string) peerCacheKey {
	return peerCacheKey{relayURL: relayURL, tokenHash: c.tokenDigest(), transport: c.transport}
}

func (c *Client) resolveKey(rawTarget string) resolveCacheKey {
	return c.resolveKeyFor(c.effectiveScopeRelay(), rawTarget)
}

func (c *Client) resolveKeyFor(relayURL, rawTarget string) resolveCacheKey {
	return resolveCacheKey{
		relayURL:  relayURL,
		tokenHash: c.tokenDigest(),
		transport: c.transport,
		rawTarget: strings.TrimSpace(rawTarget),
	}
}

func (c *Client) poolKeyFor(canonical string) (poolKey, bool) {
	return c.poolKeyForRelay(canonical, c.relayURL)
}

func (c *Client) poolKeyForRelay(canonical, relayURL string) (poolKey, bool) {
	if c.id == nil || canonical == "" {
		return poolKey{}, false
	}
	pin, ok := c.Pinned(canonical)
	if !ok || pin.Fingerprint == "" {
		return poolKey{}, false
	}
	return poolKey{
		relayURL:  relayURL,
		tokenHash: c.tokenDigest(),
		transport: c.transport,
		callerFP:  c.id.Fingerprint,
		label:     c.label,
		name:      c.name,
		pinFP:     pin.Fingerprint,
		target:    canonical,
	}, true
}

func (c *Client) invalidateOnDialError(ctx context.Context, raw, canonical string, err error) {
	if c.pool == nil || err == nil || ctx.Err() != nil {
		return
	}
	if isAuthDialError(err) {
		c.pool.invalidateScope(c.peerKey())
		return
	}
	if raw != "" {
		c.pool.Invalidate(raw)
	}
	if canonical != "" && canonical != raw {
		c.pool.Invalidate(canonical)
	}
	if raw == "" && canonical == "" {
		c.pool.invalidateScope(c.peerKey())
	}
}

func isAuthDialError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "dial relay (401)") || strings.Contains(s, "dial relay (403)")
}

// connLease owns one KindHello connection for a single RPC and returns it to
// SessionPool when released cleanly.
type connLease struct {
	client    *Client
	conn      net.Conn
	tlsConn   *tls.Conn
	hc        *helloConn
	pc        *pooledConn
	key       poolKey
	pool      *SessionPool
	path      string
	timing    dialTiming
	reused    bool
	stopWatch func() bool
	released  bool
}

func (l *connLease) effectivePath(c *Client) string {
	if l != nil && (l.path == metrics.PathLAN || l.key.lan) {
		return metrics.PathLAN
	}
	return c.telemetryPath()
}

func (l *connLease) proxyUsed(fallback *Client) bool {
	if l != nil && (l.path == metrics.PathLAN || l.key.lan) {
		return false
	}
	if l != nil && l.key.relayURL != "" {
		return config.ProxyActiveFor(l.key.relayURL)
	}
	if fallback != nil {
		return fallback.relayProxyUsed()
	}
	return false
}

func watchNetConnCancel(ctx context.Context, nc net.Conn) func() bool {
	if ctx.Done() == nil {
		return func() bool { return false }
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = nc.Close()
		close(done)
	})
	return func() bool {
		if !stop() {
			<-done
			return true
		}
		return false
	}
}

func (l *connLease) armCancel(ctx context.Context) {
	if l.tlsConn == nil || ctx.Done() == nil {
		return
	}
	l.stopWatch = watchNetConnCancel(ctx, l.tlsConn.NetConn())
}

func (l *connLease) release(clean bool) error {
	if l == nil || l.released {
		return nil
	}
	l.released = true
	cancelled := false
	if l.stopWatch != nil {
		cancelled = l.stopWatch()
	}
	if clean && !cancelled && l.pool != nil && l.tlsConn != nil {
		if l.hc != nil && (!l.hc.checked || l.hc.err != nil) {
			clean = false
		}
		if l.pc != nil && l.pc.watch != nil {
			clean = false
		}
		if clean {
			if pin, ok := l.client.Pinned(l.key.target); ok && pin.Fingerprint == l.key.pinFP {
				l.pool.put(l.key, l.tlsConn)
				return nil
			}
		}
	}
	if l.tlsConn != nil {
		if l.pool != nil {
			return closeTLSConn(l.tlsConn)
		}
		return l.tlsConn.Close()
	}
	return nil
}

func (p *SessionPool) hasIdleForScope(scope peerCacheKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.total == 0 {
		return false
	}
	now := p.now()
	for k, list := range p.conns {
		if len(list) > 0 && k.relayURL == scope.relayURL && k.tokenHash == scope.tokenHash && k.transport == scope.transport && now.Sub(list[len(list)-1].idleSince) < p.idleTTL {
			return true
		}
	}
	return false
}

func (c *Client) tryCheckout(canonical, legacyTarget, relayURL string) (*connLease, error) {
	if err := c.migrateLegacyPin(canonical, legacyTarget); err != nil {
		return nil, err
	}
	key, ok := c.poolKeyForRelay(canonical, relayURL)
	if !ok {
		return nil, nil
	}
	var pe *pooledEntry
	if c.lanDirectEnabled() {
		lanKey := key
		lanKey.lan = true
		if pe = c.pool.get(lanKey); pe != nil {
			key = lanKey
		}
	}
	if pe == nil {
		pe = c.pool.get(key)
	}
	if pe == nil {
		return nil, nil
	}
	path := ""
	if key.lan {
		path = metrics.PathLAN
	}
	pc := &pooledConn{Conn: pe.conn, watch: pe.watch}
	return &connLease{
		client:  c,
		conn:    pc,
		tlsConn: pe.conn,
		pc:      pc,
		key:     key,
		pool:    c.pool,
		path:    path,
		reused:  true,
	}, nil
}

func (c *Client) acquire(ctx context.Context, target string, pipelined, freshOnly bool) (*connLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	baseRelay, err := c.activeRelayURL(ctx)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(target)
	if c.pool != nil && !freshOnly {
		if entry, ok := c.pool.getResolved(c.resolveKeyFor(baseRelay, trimmed)); ok {
			lease, err := c.tryCheckout(entry.target, entry.legacyTarget, entry.dialRelay(baseRelay))
			if err != nil || lease != nil {
				return lease, err
			}
		} else if c.pool.hasIdleForScope(c.peerKeyFor(baseRelay)) || entryHasAnyScope(c.pool, c.tokenDigest(), c.transport) {
			// Refresh the short-TTL resolve mapping so an existing idle mTLS
			// session (up to IdleTTL) is still reused after PeerCacheTTL expires.
			res, err := c.resolveInfo(ctx, target)
			if err != nil {
				return nil, err
			}
			lease, err := c.tryCheckout(res.target, res.legacyTarget, res.dialRelay(baseRelay))
			if err != nil || lease != nil {
				return lease, err
			}
		}
	}
	nc, canonical, dialURL, err := c.dialTargetWithRelay(ctx, target)
	if err != nil {
		return nil, err
	}
	timing := extractDialTiming(nc, c)
	stopCancel := watchNetConnCancel(ctx, nc)
	var (
		tlsConn *tls.Conn
		hc      *helloConn
		conn    net.Conn
	)
	if pipelined {
		tlsConn, err = c.sendHello(ctx, nc, canonical, protocol.KindHello)
		if err == nil {
			hc = &helloConn{Conn: tlsConn}
			conn = hc
		}
	} else {
		tlsConn, err = c.finishHandshake(ctx, nc, canonical, protocol.KindHello)
		if err == nil {
			conn = tlsConn
		}
	}
	cancelled := stopCancel()
	if err != nil {
		return nil, err
	}
	if cancelled {
		closeTLSConn(tlsConn)
		return nil, ctx.Err()
	}
	timing = extractDialTiming(nc, c)
	lease := &connLease{client: c, conn: conn, tlsConn: tlsConn, hc: hc, path: timing.path, timing: timing}
	if c.pool != nil {
		if key, ok := c.poolKeyForRelay(canonical, dialURL); ok {
			key.lan = timing.path == metrics.PathLAN
			lease.key = key
			lease.pool = c.pool
		}
	}
	return lease, nil
}

func entryHasAnyScope(p *SessionPool, tokenHash [32]byte, transport string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.total == 0 {
		return false
	}
	now := p.now()
	for k, list := range p.conns {
		if len(list) > 0 && k.tokenHash == tokenHash && k.transport == transport && now.Sub(list[len(list)-1].idleSince) < p.idleTTL {
			return true
		}
	}
	return false
}

// remoteProtocolError marks an explicit application-level protocol error sent
// by the remote agent (never a stale pooled transport failure).
type remoteProtocolError struct{ msg string }

func (e *remoteProtocolError) Error() string { return e.msg }

type trackingWriter struct {
	w     io.Writer
	wrote *bool
}

func (t trackingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		*t.wrote = true
	}
	return t.w.Write(p)
}

// isHTTPUpRefused reports whether the HTTP relay carrier rejected a write with
// 401/404/410 before enqueuing any byte toward the device.
func isHTTPUpRefused(err error) bool {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		s := cur.Error()
		if strings.Contains(s, "up chunk: relay returned 401") ||
			strings.Contains(s, "up chunk: relay returned 404") ||
			strings.Contains(s, "up chunk: relay returned 410") {
			return true
		}
	}
	return false
}

func isHTTPUpUnauthorized(err error) bool {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if strings.Contains(cur.Error(), "up chunk: relay returned 401") {
			return true
		}
	}
	return false
}

// isWriteUndelivered reports write errors guaranteed to have occurred before
// the request reached the device (safe to retry once on a fresh dial even for
// mutating RPCs).
func isWriteUndelivered(err error) bool {
	return isHTTPUpRefused(err) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe)
}

// isRetryableStaleErr reports whether err on a reused pooled connection for a
// read-only, idempotent RPC indicates a stale/closed transport rather than an
// explicit remote refusal or protocol error.
func isRetryableStaleErr(err error) bool {
	if err == nil {
		return false
	}
	var (
		rej      *RejectError
		unsup    *UnsupportedError
		fileErr  *FileOpError
		protoErr *remoteProtocolError
	)
	if errors.As(err, &rej) || errors.As(err, &unsup) || errors.As(err, &fileErr) || errors.As(err, &protoErr) {
		return false
	}
	if errors.Is(err, protocol.ErrDesktopWindowsOnly) {
		return false
	}
	return true
}

func (c *Client) onStaleRetry(errs ...error) {
	if c.pool == nil {
		return
	}
	for _, err := range errs {
		if isHTTPUpUnauthorized(err) {
			c.pool.invalidateScope(c.peerKey())
			return
		}
	}
}
