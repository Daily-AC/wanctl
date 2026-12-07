package agent

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
	"wanctl/internal/sessionauth"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"
)

type activeLANState struct {
	requestID string
	expiresAt time.Time

	mu        sync.Mutex
	ticket    string
	used      bool
	revoked   bool
	fp        string
	cancel    context.CancelFunc
	listeners []net.Listener
	conn      net.Conn
}

var errLANReadyRejected = errors.New("lan ready rejected")

func (a *Agent) lanDirectEnabled() bool {
	return config.LANDirectEnabled()
}

func (a *Agent) localLANIPs() []netip.Addr {
	if a.lanLocalIPsFn != nil {
		return a.lanLocalIPsFn()
	}
	return transport.LocalPrivateLANIPs()
}

func (a *Agent) listenLAN(ips []netip.Addr) ([]net.Listener, []string, error) {
	if a.lanListenFn != nil {
		return a.lanListenFn(ips)
	}
	return transport.ListenLAN(ips)
}

func (a *Agent) allowLANOpen(now time.Time) bool {
	a.lanMu.Lock()
	defer a.lanMu.Unlock()
	if !a.lanRateLast.IsZero() && now.Sub(a.lanRateLast) < protocol.LANTicketDeviceCooldown {
		return false
	}
	keep := a.lanRateMin[:0]
	for _, ts := range a.lanRateMin {
		if now.Sub(ts) < time.Minute {
			keep = append(keep, ts)
		}
	}
	if len(keep) >= protocol.LANTicketNSMaxPerMin {
		a.lanRateMin = keep
		return false
	}
	a.lanRateLast = now
	a.lanRateMin = append(keep, now)
	return true
}

func (a *Agent) postLANReady(ctx context.Context, relayURL string, body protocol.LANReadyRequest) error {
	base := httpBase(relayURL)
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/lan/ready", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	admission.SetBearer(req, a.opts.Token)
	resp, err := (&http.Client{Transport: relayhttp.Shared(), Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errLANReadyRejected
	}
	return nil
}

func (a *Agent) closeLANState(st *activeLANState) {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.revoked = true
	st.ticket = ""
	cancel := st.cancel
	listeners := st.listeners
	st.listeners = nil
	conn := st.conn
	st.conn = nil
	st.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, ln := range listeners {
		_ = ln.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
}

func (a *Agent) removeLANState(reqID string, st *activeLANState) {
	a.lanMu.Lock()
	if cur := a.lanActive[reqID]; cur == st {
		delete(a.lanActive, reqID)
	}
	a.lanMu.Unlock()
	a.closeLANState(st)
}

func (a *Agent) revokeLANDirect(msg sessionauth.Open) {
	if msg.LANRequestID == "" || msg.LANRequestID == "*" {
		a.closeAllLAN()
		return
	}
	a.lanMu.Lock()
	st := a.lanActive[msg.LANRequestID]
	delete(a.lanActive, msg.LANRequestID)
	a.lanMu.Unlock()
	a.closeLANState(st)
}

func (a *Agent) revokeLANForFP(fp string) {
	if fp == "" {
		return
	}
	a.lanMu.Lock()
	var matched []*activeLANState
	for id, st := range a.lanActive {
		st.mu.Lock()
		hit := st.fp == fp
		st.mu.Unlock()
		if hit {
			matched = append(matched, st)
			delete(a.lanActive, id)
		}
	}
	a.lanMu.Unlock()
	for _, st := range matched {
		a.closeLANState(st)
	}
}

func (a *Agent) closeAllLAN() {
	a.lanMu.Lock()
	states := make([]*activeLANState, 0, len(a.lanActive))
	for id, st := range a.lanActive {
		states = append(states, st)
		delete(a.lanActive, id)
	}
	a.lanMu.Unlock()
	for _, st := range states {
		a.closeLANState(st)
	}
}

func validLANOpen(msg sessionauth.Open, deviceID string, now time.Time) bool {
	if msg.Op != "lan_open" || msg.LANRequestID == "" || msg.LANTicket == "" {
		return false
	}
	if msg.OwnerNamespace == "" || msg.CallerNamespace != msg.OwnerNamespace {
		return false
	}
	if msg.Device == "" || msg.Device != deviceID {
		return false
	}
	if msg.GrantID != "" || msg.ExecOnly != "" || msg.ControllerFingerprint != "" {
		return false
	}
	if msg.ExpiresAt.IsZero() || !now.Before(msg.ExpiresAt) {
		return false
	}
	return msg.Capabilities.Valid()
}

func (a *Agent) handleLANOpen(ctx context.Context, relayURL string, open sessionauth.Open) {
	if !a.lanDirectEnabled() {
		_ = a.postLANReady(ctx, relayURL, protocol.LANReadyRequest{
			RequestID: open.LANRequestID,
			DeviceID:  a.DeviceID(),
			Inst:      a.inst,
			Reason:    "disabled",
		})
		return
	}
	now := time.Now()
	if !validLANOpen(open, a.DeviceID(), now) || !a.allowLANOpen(now) {
		if open.LANRequestID != "" {
			_ = a.postLANReady(ctx, relayURL, protocol.LANReadyRequest{
				RequestID: open.LANRequestID,
				DeviceID:  a.DeviceID(),
				Inst:      a.inst,
				Reason:    "ticket_rejected",
			})
		}
		return
	}
	ips := a.localLANIPs()
	if len(ips) == 0 {
		_ = a.postLANReady(ctx, relayURL, protocol.LANReadyRequest{
			RequestID: open.LANRequestID,
			DeviceID:  a.DeviceID(),
			Inst:      a.inst,
			Reason:    "no_candidate",
		})
		return
	}
	listeners, addrs, err := a.listenLAN(ips)
	if err != nil || len(listeners) == 0 || len(addrs) == 0 {
		_ = a.postLANReady(ctx, relayURL, protocol.LANReadyRequest{
			RequestID: open.LANRequestID,
			DeviceID:  a.DeviceID(),
			Inst:      a.inst,
			Reason:    "no_candidate",
		})
		return
	}

	lanCtx, lanCancel := context.WithCancel(ctx)
	st := &activeLANState{
		requestID: open.LANRequestID,
		expiresAt: open.ExpiresAt,
		ticket:    open.LANTicket,
		cancel:    lanCancel,
		listeners: listeners,
	}
	a.lanMu.Lock()
	if a.lanActive == nil {
		a.lanActive = map[string]*activeLANState{}
	}
	a.lanActive[open.LANRequestID] = st
	a.lanMu.Unlock()
	defer a.removeLANState(open.LANRequestID, st)

	if err := a.postLANReady(lanCtx, relayURL, protocol.LANReadyRequest{
		RequestID: open.LANRequestID,
		DeviceID:  a.DeviceID(),
		Inst:      a.inst,
		Addrs:     addrs,
	}); err != nil {
		return
	}

	// Accept at most 1 connection across all ephemeral listeners within 2s,
	// then immediately close every listener so zero listening sockets remain.
	connCh := make(chan net.Conn, 1)
	var closeOnce sync.Once
	closeListeners := func() {
		closeOnce.Do(func() {
			for _, ln := range listeners {
				_ = ln.Close()
			}
		})
	}
	acceptTimer := time.AfterFunc(protocol.LANAcceptTimeout, closeListeners)
	stopWatch := context.AfterFunc(lanCtx, closeListeners)
	var accepted atomic.Bool
	var acceptWG sync.WaitGroup
	for _, ln := range listeners {
		acceptWG.Add(1)
		go func(l net.Listener) {
			defer acceptWG.Done()
			c, err := l.Accept()
			if err != nil {
				return
			}
			if accepted.CompareAndSwap(false, true) {
				closeListeners()
				connCh <- c
				return
			}
			_ = c.Close()
		}(ln)
	}
	acceptWG.Wait()
	acceptTimer.Stop()
	stopWatch()
	closeListeners()

	var rawConn net.Conn
	select {
	case rawConn = <-connCh:
	default:
		return
	}
	if lanCtx.Err() != nil {
		_ = rawConn.Close()
		return
	}

	hsCtx, hsCancel := context.WithTimeout(lanCtx, protocol.LANAcceptTimeout)
	tlsStart := time.Now()
	tlsConn, fp, err := transport.ServerHandshake(hsCtx, rawConn, a.id)
	tlsMS := time.Since(tlsStart).Milliseconds()
	hsCancel()
	if err != nil {
		_ = rawConn.Close()
		return
	}
	defer tlsConn.Close()

	// Strict known_clients gate (NO TOFU, NO AutoYes, NO KindReject) and
	// single-use ticket verification; any failure closes immediately and silently.
	stopClose := context.AfterFunc(lanCtx, func() { _ = tlsConn.Close() })
	defer stopClose()
	_ = tlsConn.SetReadDeadline(time.Now().Add(protocol.LANAcceptTimeout))
	first, err := protocol.ReadMessage(tlsConn)
	if err != nil || first.Kind != protocol.KindLANTicket || first.LANTicket == "" {
		return
	}
	if !a.known.Has(fp) {
		return
	}

	a.lanMu.Lock()
	cur := a.lanActive[open.LANRequestID]
	a.lanMu.Unlock()
	if cur != st {
		return
	}
	st.mu.Lock()
	ticketOK := !st.revoked && !st.used && !time.Now().After(st.expiresAt) &&
		len(first.LANTicket) == len(st.ticket) &&
		subtle.ConstantTimeCompare([]byte(first.LANTicket), []byte(st.ticket)) == 1
	if ticketOK {
		st.used = true
		st.ticket = ""
		st.fp = fp
		st.conn = tlsConn
	}
	st.mu.Unlock()
	if !ticketOK {
		return
	}

	_ = tlsConn.SetReadDeadline(time.Time{})
	if err := protocol.WriteMessage(tlsConn, protocol.Message{Kind: protocol.KindOK}); err != nil {
		return
	}
	if !stopClose() {
		return
	}
	a.known.Touch(fp)
	a.serveLANSession(lanCtx, tlsConn, fp, open, tlsMS)
}

func (a *Agent) serveLANSession(ctx context.Context, conn *tls.Conn, fp string, auth sessionauth.Open, tlsMS int64) {
	defer wsconn.CloseOnCancel(ctx, conn)()

	fbStart := time.Now()
	hello, err := protocol.ReadMessage(conn)
	fbMS := time.Since(fbStart).Milliseconds()
	if err != nil {
		stage, code := metrics.ClassifyError(err)
		if stage == metrics.ErrStageNone {
			stage = metrics.ErrStageHello
		}
		a.recordAgentSession(metrics.SessionEvent{
			Path:        metrics.PathLAN,
			TLSMS:       tlsMS,
			FirstByteMS: fbMS,
			ErrStage:    stage,
			ErrCode:     code,
		})
		return
	}
	if hello.Kind != protocol.KindHello && hello.Kind != protocol.KindWorkspaceHello {
		a.recordAgentSession(metrics.SessionEvent{
			Path:        metrics.PathLAN,
			TLSMS:       tlsMS,
			FirstByteMS: fbMS,
			ErrStage:    metrics.ErrStageHello,
			ErrCode:     "rejected",
		})
		return
	}
	if ctx.Err() != nil || !a.known.Has(fp) || !a.lanDirectEnabled() {
		return
	}
	hello.Name, hello.Label = peerText(hello.Name), peerText(hello.Label)
	audit := auditSession(auth)
	audit.sessionCheck = func() bool {
		return ctx.Err() == nil && a.known.Has(fp) && a.lanDirectEnabled()
	}
	if hello.Kind == protocol.KindWorkspaceHello {
		audit.workspaceCheck = audit.sessionCheck
	}
	if err := protocol.WriteMessage(conn, protocol.Message{
		Kind:           protocol.KindOK,
		Name:           a.opts.Name,
		WorkspaceReuse: hello.Kind == protocol.KindWorkspaceHello,
	}); err != nil {
		return
	}
	a.recordAgentSession(metrics.SessionEvent{
		Path:        metrics.PathLAN,
		TLSMS:       tlsMS,
		FirstByteMS: fbMS,
	})
	a.logSessionEvent(audit, eventlog.Event{
		Type:     "connect",
		PeerFP:   fp,
		PeerName: hello.Name,
		Decision: "accepted:lan",
	})
	if hello.Kind == protocol.KindWorkspaceHello {
		defer a.attachWorkspaceLink()()
	}
	a.serveAuthorized(conn, fp, hello.Name, auth.Capabilities, nil, audit)
}
