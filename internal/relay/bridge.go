package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/limits"
	"wanctl/internal/sessionauth"
	"wanctl/internal/wsconn"

	"github.com/coder/websocket"
)

const agentSessionOpenTimeout = 15 * time.Second

// httpSessionConn adapts one role of an HTTP session to the byte stream used by
// the WebSocket transport. It only moves opaque chunks between the queues.
type httpSessionConn struct {
	readQ  *sideQueue
	writeQ *sideQueue
	close  func()
	// settle runs after a read lets go of the queue. This reader is as much a
	// holder of a direction as an HTTP poll is, and if it is the last one to
	// let go it has to be the one that retires the session.
	settle func()

	readMu    sync.Mutex
	readBatch chunkBatch
	readIdx   int
	readOff   int
	once      sync.Once
}

func (c *httpSessionConn) releaseReadBatchLocked() {
	if c.readBatch.Total == 0 {
		return
	}
	for i := c.readIdx; i < c.readBatch.Count(); i++ {
		c.readBatch.At(i).Slab.Release()
	}
	c.readBatch = chunkBatch{}
	c.readIdx = 0
	c.readOff = 0
}

func (c *httpSessionConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if c.settle != nil {
		defer c.settle()
	}
	for c.readBatch.Total == 0 {
		batch, closed, _ := c.readQ.pollDrainBatch(context.Background(), downPollWait)
		if batch.Total > 0 {
			c.readBatch = batch
			c.readIdx = 0
			c.readOff = 0
			break
		}
		if closed {
			return 0, io.EOF
		}
	}
	cur := c.readBatch.At(c.readIdx)
	n := copy(p, cur.Data[c.readOff:])
	c.readOff += n
	if c.readOff == len(cur.Data) {
		cur.Slab.Release()
		c.readIdx++
		c.readOff = 0
		if c.readIdx >= c.readBatch.Count() {
			c.readBatch = chunkBatch{}
			c.readIdx = 0
		}
	}
	return n, nil
}

func (c *httpSessionConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !c.writeQ.push(p) {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func (c *httpSessionConn) Close() error {
	c.once.Do(c.close)
	c.readMu.Lock()
	c.releaseReadBatchLocked()
	c.readMu.Unlock()
	return nil
}

var (
	errNamespaceSessions = fmt.Errorf("too many open sessions for this account (%d); a session whose controller went away is released within about a minute, so wait and try again", httpSessionsPerNS)
	errRelaySessions     = errors.New("the relay has too many open sessions; try again later")
)

// newHTTPSession registers session sid, or refuses with errNamespaceSessions
// or errRelaySessions when the dialing namespace or the relay already holds as
// many as it may. Every path that opens an HTTP session comes through here,
// and the count is taken under the same lock as the registration, so
// concurrent dials cannot overshoot it.
func (r *Relay) newHTTPSession(sid string, auth sessionauth.Open, access delegation.Access, token string) (*httpSession, error) {
	s := &httpSession{
		toClient:     r.newSideQueue(),
		toAgent:      r.newSideQueue(),
		callerNS:     auth.CallerNamespace,
		credentialID: auth.CredentialID,
		ownerNS:      auth.OwnerNamespace,
		lastActive:   r.now(),
	}
	s.clientSeen = s.lastActive
	// Both directions are charged to the namespace that dialed, which opened
	// the session and can end it. The portal dials on behalf of every account,
	// so its sessions draw on the relay's budget alone.
	ns := auth.CallerNamespace
	if r.portalNS != "" && ns == r.portalNS {
		ns = ""
	}
	s.toClient.attach(r.resident, ns)
	s.toAgent.attach(r.resident, ns)
	r.hmu.Lock()
	var refused error
	switch {
	case len(r.hsess) >= r.maxSessions:
		refused = errRelaySessions
	case ns != "" && r.countNamespaceSessionsLocked(ns) >= httpSessionsPerNS:
		refused = errNamespaceSessions
	default:
		r.hsess[sid] = s
	}
	r.hmu.Unlock()
	if refused != nil {
		s.free()
		return nil, refused
	}
	s.lease = r.beginAccessLease(sid, auth.OwnerNamespace+"/"+auth.Device, access, token, auth.Capabilities)
	s.lease.addCloser(func() {
		r.hmu.Lock()
		if r.hsess[sid] == s {
			delete(r.hsess, sid)
		}
		r.hmu.Unlock()
		s.free()
	})
	select {
	case <-s.lease.done:
		return nil, errAccountAccessInactive
	default:
	}
	return s, nil
}

var errAccountAccessInactive = errors.New("account access inactive")

func httpSessionErrorStatus(err error) int {
	if errors.Is(err, errAccountAccessInactive) {
		return http.StatusForbidden
	}
	return http.StatusTooManyRequests
}

// countNamespaceSessionsLocked counts the HTTP sessions namespace ns dialed
// that the relay still holds. Caller holds hmu.
func (r *Relay) countNamespaceSessionsLocked(ns string) int {
	n := 0
	for _, s := range r.hsess {
		if s.callerNS == ns {
			n++
		}
	}
	return n
}

// closeHTTPSessionDrainable ends a session the gentle way: the queues stop
// accepting bytes and report EOF once empty, but the session stays registered
// so whichever peer is still reading collects the backlog instead of watching
// it 404. See handleHClose.
func (r *Relay) closeHTTPSessionDrainable(sid string, s *httpSession) {
	if s == nil {
		return
	}
	r.hmu.Lock()
	if r.hsess[sid] == s && s.closedAt.IsZero() {
		s.closedAt = r.now()
	}
	r.hmu.Unlock()
	s.close()
	r.releaseDrainedSession(sid, s)
}

func (r *Relay) closeHTTPSession(sid string, s *httpSession) {
	if s == nil {
		return
	}
	r.hmu.Lock()
	if r.hsess[sid] == s {
		delete(r.hsess, sid)
	}
	r.hmu.Unlock()
	s.free()
	if s.lease != nil {
		s.lease.close()
	}
}

func (r *Relay) httpSessionConn(sid string, s *httpSession, role string) io.ReadWriteCloser {
	readQ, writeQ := s.toClient, s.toAgent
	if role == "agent" {
		readQ, writeQ = s.toAgent, s.toClient
	}
	return &httpSessionConn{
		readQ:  readQ,
		writeQ: writeQ,
		// The WebSocket leg ending is an ordinary end of session, so the HTTP
		// peer keeps its queued bytes until it has read them, exactly as it
		// does when that peer posts /h/close itself. Nothing reads this side's
		// direction any more, so that one goes at once.
		close: func() {
			readQ.free()
			r.closeHTTPSessionDrainable(sid, s)
		},
		settle: func() { r.releaseDrainedSession(sid, s) },
	}
}

func (r *Relay) handleWSDialToHTTP(w http.ResponseWriter, req *http.Request, targetKey string, auth sessionauth.Open, access delegation.Access, token string) {
	r.hmu.Lock()
	a := r.hagents[targetKey]
	if a == nil || r.now().Sub(a.lastSeen) > httpAgentTTL {
		r.hmu.Unlock()
		http.Error(w, "device offline", http.StatusNotFound)
		return
	}
	if !agentServes(access, a.delegation, a.scopedExec) {
		r.hmu.Unlock()
		http.Error(w, "device agent must be upgraded for delegated access", http.StatusConflict)
		return
	}
	sid := newID()
	auth.Session = sid
	r.hmu.Unlock()
	s, err := r.newHTTPSession(sid, auth, access, token)
	if err != nil {
		http.Error(w, err.Error(), httpSessionErrorStatus(err))
		return
	}
	r.hmu.Lock()
	s.clientBridged = true
	r.hmu.Unlock()

	select {
	case a.open <- auth:
	default:
		r.closeHTTPSession(sid, s)
		http.Error(w, "agent busy", http.StatusServiceUnavailable)
		return
	}
	if r.audit != nil {
		r.audit.Audit(auth.OwnerNamespace, auth.Device, "dial")
	}
	c, err := websocket.Accept(w, req, nil)
	if err != nil {
		r.closeHTTPSession(sid, s)
		return
	}
	limits.ClearHijackedDeadline(req.Context())
	clientNC := wsconn.FromAccepted(req.Context(), c)
	s.lease.addCloser(func() { clientNC.Close() })
	pipe(clientNC, r.httpSessionConn(sid, s, "client"))
}

func (r *Relay) handleHDialToWS(w http.ResponseWriter, targetKey string, auth sessionauth.Open, access delegation.Access, token string) {
	r.mu.Lock()
	ac := r.agents[targetKey]
	r.mu.Unlock()
	if ac == nil {
		http.Error(w, "device offline", http.StatusNotFound)
		return
	}

	if !agentServes(access, ac.delegation, ac.scopedExec) {
		http.Error(w, "device agent must be upgraded for delegated access", http.StatusConflict)
		return
	}
	sid := newID()
	auth.Op = "open"
	auth.Session = sid
	auth.URL = "/session/" + sid
	s, err := r.newHTTPSession(sid, auth, access, token)
	if err != nil {
		http.Error(w, err.Error(), httpSessionErrorStatus(err))
		return
	}
	ps := &pendingSession{agentSide: make(chan io.ReadWriteCloser, 1), done: make(chan struct{}), ownerNS: auth.OwnerNamespace}
	r.mu.Lock()
	r.pending[sid] = ps
	r.mu.Unlock()
	if err := ac.send(auth); err != nil {
		r.finishPendingSession(sid, ps)
		r.closeHTTPSession(sid, s)
		http.Error(w, "agent unreachable", http.StatusBadGateway)
		return
	}
	go r.bridgeHTTPControllerToWS(sid, s, ps)
	if r.audit != nil {
		r.audit.Audit(auth.OwnerNamespace, auth.Device, "dial")
	}
	writeJSON(w, map[string]string{"session": sid})
}

func (r *Relay) bridgeHTTPControllerToWS(sid string, s *httpSession, ps *pendingSession) {
	defer r.finishPendingSession(sid, ps)
	select {
	case agentNC := <-ps.agentSide:
		s.lease.addCloser(func() { agentNC.Close() })
		pipe(r.httpSessionConn(sid, s, "agent"), agentNC)
	case <-r.after(agentSessionOpenTimeout):
		r.closeHTTPSession(sid, s)
	case <-s.toClient.done:
	}
}

func (r *Relay) finishPendingSession(sid string, ps *pendingSession) {
	close(ps.done)
	r.mu.Lock()
	if r.pending[sid] == ps {
		delete(r.pending, sid)
	}
	r.mu.Unlock()
}

func (r *Relay) liveDevices(ns string) []string {
	devices := map[string]struct{}{}
	r.mu.Lock()
	for _, a := range r.agents {
		if a.ns == ns {
			devices[a.device] = struct{}{}
		}
	}
	r.mu.Unlock()

	now := r.now()
	r.hmu.Lock()
	for _, a := range r.hagents {
		if a.ns == ns && now.Sub(a.lastSeen) <= httpAgentTTL {
			devices[a.device] = struct{}{}
		}
	}
	r.hmu.Unlock()
	for _, dev := range r.satelliteLiveDevices(ns) {
		devices[dev] = struct{}{}
	}

	out := make([]string, 0, len(devices))
	for device := range devices {
		out = append(out, device)
	}
	sort.Strings(out)
	return out
}

func (r *Relay) livePeers(ns string) ([]string, map[string]string) {
	devices := r.liveDevices(ns)
	aliases := r.liveLabels(ns)
	for id, label := range aliases {
		if id == label {
			delete(aliases, id)
		}
	}
	if r.aliases == nil || len(devices) == 0 {
		return devices, aliases
	}
	stored, err := r.aliases.ListDeviceAliases(ns)
	if err != nil {
		return devices, aliases
	}
	for _, device := range devices {
		if alias := stored[device]; alias != "" && alias != device {
			aliases[device] = alias
		}
	}
	return devices, aliases
}
