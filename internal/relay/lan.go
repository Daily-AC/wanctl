package relay

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"wanctl/internal/protocol"
	"wanctl/internal/sessionauth"
	"wanctl/internal/transport"
)

const maxPendingLANTickets = 4096

type lanTicketEntry struct {
	requestID string
	ticket    string
	ownerNS   string
	deviceID  string
	inst      string
	expiresAt time.Time
	readyOnce sync.Once
	readyCh   chan struct{}
	addrs     []string
	reason    string
	cancelled bool
}

func newLANTicketSecret() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (r *Relay) pruneLANStateLocked(now time.Time) {
	for id, e := range r.lanTickets {
		if now.After(e.expiresAt) {
			e.cancelled = true
			e.readyOnce.Do(func() { close(e.readyCh) })
			delete(r.lanTickets, id)
		}
	}
	for k, ts := range r.lanRateDevice {
		if now.Sub(ts) >= protocol.LANTicketDeviceCooldown {
			delete(r.lanRateDevice, k)
		}
	}
	for ns, list := range r.lanRateNS {
		keep := list[:0]
		for _, ts := range list {
			if now.Sub(ts) < time.Minute {
				keep = append(keep, ts)
			}
		}
		if len(keep) == 0 {
			delete(r.lanRateNS, ns)
		} else {
			r.lanRateNS[ns] = keep
		}
	}
}

func (r *Relay) deleteLANTicket(reqID string) {
	r.lanMu.Lock()
	if e := r.lanTickets[reqID]; e != nil {
		e.cancelled = true
		e.readyOnce.Do(func() { close(e.readyCh) })
		delete(r.lanTickets, reqID)
	}
	r.lanMu.Unlock()
}

func (r *Relay) clearLANTicketsForDevice(ns, device string) {
	r.lanMu.Lock()
	for id, e := range r.lanTickets {
		if e.ownerNS == ns && e.deviceID == device {
			e.cancelled = true
			e.readyOnce.Do(func() { close(e.readyCh) })
			delete(r.lanTickets, id)
		}
	}
	r.lanMu.Unlock()
}

func (r *Relay) revokeLANTicketsForNamespace(ns, reason string) {
	if ns == "" {
		return
	}
	r.lanMu.Lock()
	for id, e := range r.lanTickets {
		if e.ownerNS == ns {
			e.cancelled = true
			e.readyOnce.Do(func() { close(e.readyCh) })
			delete(r.lanTickets, id)
		}
	}
	r.lanMu.Unlock()

	r.mu.Lock()
	var wsAgents []*agentConn
	for _, a := range r.agents {
		if a.ns == ns {
			wsAgents = append(wsAgents, a)
		}
	}
	r.mu.Unlock()
	for _, a := range wsAgents {
		msg := sessionauth.Open{
			Op:              "lan_revoke",
			CallerNamespace: ns,
			OwnerNamespace:  ns,
			Device:          a.device,
			Capabilities:    sessionauth.FullCapabilities,
			LANRequestID:    "*",
			LANReason:       reason,
		}
		go func(ac *agentConn, m sessionauth.Open) {
			_ = ac.send(m)
		}(a, msg)
	}

	r.hmu.Lock()
	for _, a := range r.hagents {
		if a.ns != ns {
			continue
		}
		msg := sessionauth.Open{
			Op:              "lan_revoke",
			CallerNamespace: ns,
			OwnerNamespace:  ns,
			Device:          a.device,
			Capabilities:    sessionauth.FullCapabilities,
			LANRequestID:    "*",
			LANReason:       reason,
		}
		select {
		case a.open <- msg:
		default:
			a.pendingLANRevoke = true
			a.pendingLANReason = reason
			close(a.changed)
			a.changed = make(chan struct{})
		}
	}
	r.hmu.Unlock()
}

func (r *Relay) revokeLANTicketsForDevice(ns, device, reason string) {
	if ns == "" || device == "" {
		return
	}
	r.clearLANTicketsForDevice(ns, device)
	key := ns + "/" + device
	msg := sessionauth.Open{
		Op:              "lan_revoke",
		CallerNamespace: ns,
		OwnerNamespace:  ns,
		Device:          device,
		Capabilities:    sessionauth.FullCapabilities,
		LANRequestID:    "*",
		LANReason:       reason,
	}

	r.mu.Lock()
	ac := r.agents[key]
	r.mu.Unlock()
	if ac != nil {
		go func(c *agentConn) {
			_ = c.send(msg)
		}(ac)
	}

	r.hmu.Lock()
	if ha := r.hagents[key]; ha != nil {
		select {
		case ha.open <- msg:
		default:
			ha.pendingLANRevoke = true
			ha.pendingLANReason = reason
			close(ha.changed)
			ha.changed = make(chan struct{})
		}
	}
	r.hmu.Unlock()
}

func (r *Relay) handleLANTicket(w http.ResponseWriter, req *http.Request) {
	if !requireMethod(w, req, http.MethodPost) {
		return
	}
	access, _, ok := r.authAccess(w, req)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if access.Delegated || (r.portalNS != "" && access.Namespace == r.portalNS) {
		http.Error(w, "lan direct is restricted to own-device non-delegated access", http.StatusForbidden)
		return
	}
	var body protocol.LANTicketRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	target := strings.TrimSpace(body.Target)
	if target == "" {
		http.Error(w, "target required", http.StatusBadRequest)
		return
	}
	targetKey, auth, reason, ok := r.dialAccessAllowed(access, target)
	if !ok {
		http.Error(w, dialRefusal(reason), http.StatusForbidden)
		return
	}
	if auth.OwnerNamespace != access.Namespace {
		http.Error(w, "lan direct is restricted to own devices", http.StatusForbidden)
		return
	}
	if !r.accountsEnabled(access.Namespace) {
		http.Error(w, accountDisabledBody, http.StatusForbidden)
		return
	}

	now := r.now()
	r.mu.Lock()
	ac := r.agents[targetKey]
	r.mu.Unlock()

	var ha *httpAgent
	if ac == nil {
		r.hmu.Lock()
		a := r.hagents[targetKey]
		if a != nil && now.Sub(a.lastSeen) <= httpAgentTTL {
			ha = a
		}
		r.hmu.Unlock()
	}
	if ac == nil && ha == nil {
		http.Error(w, "device offline", http.StatusNotFound)
		return
	}

	inst := ""
	if ac != nil {
		inst = ac.inst
	} else {
		r.hmu.Lock()
		inst = ha.inst
		r.hmu.Unlock()
	}

	r.lanMu.Lock()
	if r.lanTickets == nil {
		r.lanTickets = map[string]*lanTicketEntry{}
	}
	if r.lanRateDevice == nil {
		r.lanRateDevice = map[string]time.Time{}
	}
	if r.lanRateNS == nil {
		r.lanRateNS = map[string][]time.Time{}
	}
	r.pruneLANStateLocked(now)
	// Report the actual remaining window, including when both limits apply.
	var wait time.Duration
	if last, hit := r.lanRateDevice[targetKey]; hit {
		wait = protocol.LANTicketDeviceCooldown - now.Sub(last)
	}
	if times := r.lanRateNS[access.Namespace]; len(times) >= protocol.LANTicketNSMaxPerMin {
		oldest := slices.MinFunc(times, time.Time.Compare)
		nsWait := time.Minute - now.Sub(oldest)
		r.lanMu.Unlock()
		w.Header().Set(protocol.LANRateScopeHeader, "namespace")
		w.Header().Set("Retry-After", retryAfter(max(wait, nsWait)))
		http.Error(w, "lan ticket namespace rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	if wait > 0 {
		r.lanMu.Unlock()
		w.Header().Set("Retry-After", retryAfter(wait))
		http.Error(w, "lan ticket rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	if len(r.lanTickets) >= maxPendingLANTickets {
		r.lanMu.Unlock()
		http.Error(w, "too many pending lan tickets", http.StatusServiceUnavailable)
		return
	}
	r.lanRateDevice[targetKey] = now
	r.lanRateNS[access.Namespace] = append(r.lanRateNS[access.Namespace], now)

	reqID := newID()
	ticket := newLANTicketSecret()
	expiresAt := now.Add(protocol.LANTicketTTL)
	entry := &lanTicketEntry{
		requestID: reqID,
		ticket:    ticket,
		ownerNS:   auth.OwnerNamespace,
		deviceID:  auth.Device,
		inst:      inst,
		expiresAt: expiresAt,
		readyCh:   make(chan struct{}),
	}
	r.lanTickets[reqID] = entry
	r.lanMu.Unlock()

	openMsg := sessionauth.Open{
		Op:              "lan_open",
		CallerNamespace: access.Namespace,
		OwnerNamespace:  auth.OwnerNamespace,
		Device:          auth.Device,
		Capabilities:    sessionauth.FullCapabilities,
		LANRequestID:    reqID,
		LANTicket:       ticket,
		ExpiresAt:       expiresAt,
	}
	if ac != nil {
		if err := ac.send(openMsg); err != nil {
			r.deleteLANTicket(reqID)
			http.Error(w, "agent unreachable", http.StatusBadGateway)
			return
		}
	} else {
		select {
		case ha.open <- openMsg:
		default:
			r.deleteLANTicket(reqID)
			http.Error(w, "agent busy", http.StatusServiceUnavailable)
			return
		}
	}

	readyWait, timeoutReason := protocol.LANRaceTimeout, "timeout_200ms"
	if req.Header.Get(protocol.LANNegotiationHeader) == "1" {
		readyWait, timeoutReason = protocol.LANNegotiationTimeout, "ready_timeout"
	}
	select {
	case <-entry.readyCh:
	case <-r.after(readyWait):
		r.deleteLANTicket(reqID)
		writeJSON(w, protocol.LANTicketResponse{
			RequestID: reqID,
			Target:    targetKey,
			DeviceID:  auth.Device,
			Reason:    timeoutReason,
		})
		return
	case <-req.Context().Done():
		r.deleteLANTicket(reqID)
		return
	}

	r.lanMu.Lock()
	cancelled := entry.cancelled
	addrs := slices.Clone(entry.addrs)
	respReason := entry.reason
	delete(r.lanTickets, reqID)
	r.lanMu.Unlock()

	if cancelled {
		http.Error(w, "ticket revoked", http.StatusForbidden)
		return
	}
	if respReason != "" || len(addrs) == 0 {
		if respReason == "" {
			respReason = "no_candidate"
		}
		writeJSON(w, protocol.LANTicketResponse{
			RequestID: reqID,
			Target:    targetKey,
			DeviceID:  auth.Device,
			Reason:    respReason,
		})
		return
	}
	writeJSON(w, protocol.LANTicketResponse{
		RequestID: reqID,
		Ticket:    ticket,
		Target:    targetKey,
		DeviceID:  auth.Device,
		Addrs:     addrs,
		ExpiresAt: expiresAt,
	})
}

func (r *Relay) handleLANReady(w http.ResponseWriter, req *http.Request) {
	if !requireMethod(w, req, http.MethodPost) {
		return
	}
	ns, ok := r.auth(w, req)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.portalNS != "" && ns == r.portalNS {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var body protocol.LANReadyRequest
	if !decodeJSON(w, req, &body) || strings.TrimSpace(body.RequestID) == "" {
		http.Error(w, "request_id required", http.StatusBadRequest)
		return
	}
	if len(body.Addrs) > protocol.MaxLANCandidates {
		http.Error(w, "too many lan candidates", http.StatusBadRequest)
		return
	}
	validAddrs := make([]string, 0, len(body.Addrs))
	for _, raw := range body.Addrs {
		ap, ok := transport.ValidateLANCandidateAddr(raw)
		if !ok {
			r.lanMu.Lock()
			if e := r.lanTickets[body.RequestID]; e != nil && e.ownerNS == ns {
				e.cancelled = true
				e.readyOnce.Do(func() { close(e.readyCh) })
				delete(r.lanTickets, body.RequestID)
			}
			r.lanMu.Unlock()
			http.Error(w, "invalid lan candidate address", http.StatusBadRequest)
			return
		}
		validAddrs = append(validAddrs, ap.String())
	}

	reason := strings.TrimSpace(body.Reason)
	switch reason {
	case "", "disabled", "no_candidate", "ticket_rejected":
	default:
		reason = "no_candidate"
	}

	now := r.now()
	r.lanMu.Lock()
	entry := r.lanTickets[body.RequestID]
	if entry == nil || entry.cancelled || now.After(entry.expiresAt) {
		r.lanMu.Unlock()
		http.Error(w, "unknown or expired lan request", http.StatusNotFound)
		return
	}
	if entry.ownerNS != ns ||
		body.DeviceID != entry.deviceID ||
		(entry.inst != "" && body.Inst != entry.inst) {
		r.lanMu.Unlock()
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	entry.addrs = validAddrs
	entry.reason = reason
	entry.readyOnce.Do(func() { close(entry.readyCh) })
	r.lanMu.Unlock()

	w.WriteHeader(http.StatusOK)
}
