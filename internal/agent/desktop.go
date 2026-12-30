package agent

import (
	"context"
	"crypto/tls"
	"io"

	"wanctl/internal/desktop"
	"wanctl/internal/eventlog"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/server"
)

func desktopCaptureHooks() server.CaptureHooks {
	return server.CaptureHooks{
		SessionZero: desktop.SessionZero,
		RunHelper: func(ctx context.Context, action string, req protocol.DesktopRequest) (protocol.DesktopResult, []byte, error) {
			return desktop.RunHelper(ctx, desktop.Job{Action: action, Request: req})
		},
		CheckCaptureSession: desktop.CheckCaptureSession,
	}
}

func (a *Agent) doDesktop(conn *tls.Conn, fp, peerName string, m protocol.Message, audit sessionAudit, checks ...func() bool) <-chan peerRead {
	return a.doDesktopUsing(conn, fp, peerName, m, audit, desktop.Supported, desktop.RunHelper, checks...)
}

// The seam keeps protocol, approval and disconnect tests independent of a
// real desktop; only the production wrapper chooses the native helper.
func (a *Agent) doDesktopUsing(conn io.ReadWriter, fp, peerName string, m protocol.Message, audit sessionAudit, supported bool, run desktop.Runner, checks ...func() bool) <-chan peerRead {
	// A new non-Windows agent preserves this connection for the old screenshot
	// verb; an old agent's unknown-request response closes it instead.
	if control := a.extensions.desktop.control; m.Action == "act" && control != nil && control.Controls() {
		rejectWriter(conn, m.RequestID)
		return nil
	}
	androidOpenCU := a.openCUStart != nil && m.Action == "act" && m.Desktop.IsOpenCU()
	if !supported && !androidOpenCU {
		_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: protocol.DesktopWindowsOnly})
		return nil
	}
	if err := desktop.Validate(m.Action, m.Desktop); err != nil {
		_ = desktop.WriteResult(conn, protocol.DesktopResult{RequestID: m.RequestID, Status: "rejected", Error: err.Error(), FailedIndex: -1}, nil)
		return nil
	}
	if m.Desktop.IsOpenCU() {
		start := a.openCUStart
		if start == nil {
			start = desktop.StartOpenCU
		}
		return a.doOpenCU(conn, fp, peerName, m, audit, start, checks...)
	}
	ctx, cancel := context.WithCancel(a.shutdown())
	defer cancel()
	// Observe cancellation while approval is pending too. This stream accepts
	// one desktop call at a time; pipelining another request cancels the batch
	// before handing that request back to the normal request loop.
	pending := watchDesktopPeer(conn, cancel)
	release := func() {}
	if m.Action == "act" {
		var err error
		ctx, release, err = a.beginDesktopAction(ctx, fp)
		if err != nil {
			rejectWriter(conn, m.RequestID)
			return pending
		}
	}
	command := desktop.Summary(m.Action, m.Desktop, false)
	detail := desktop.Summary(m.Action, m.Desktop, true)
	decision := "not-executed"
	denied := false
	approve := func(call context.Context) bool {
		var ok bool
		ok, decision = a.gateContext(call, policy.Request{Kind: policy.KindExec, Cmd: command, Peer: fp}, checks...)
		if ok && (!checksPass(checks) || call.Err() != nil) {
			ok, decision = false, "delegation inactive"
		}
		denied = !ok
		return ok
	}
	label := peerName
	if a.known != nil {
		if peer, ok := a.known.Get(fp); ok && peer.Label != "" {
			label = peer.Label + " (" + peer.Name + ")"
		}
	}
	label = fp[:min(len(fp), 20)] + " · " + label
	var session *uint32
	ctx = desktop.WithSessionObserver(ctx, func(id uint32) { session = &id })
	res, data := a.desktop.DoWithApproval(ctx, fp, label, m.Action, m.RequestID, m.Desktop, approve, run)
	// Only device work belongs under the writer reservation.
	release()
	if denied {
		a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: detail, Decision: decision})
		_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindReject, Reason: "command denied by device policy: " + command})
		return pending
	}
	code := 0
	if res.Status != "completed" {
		code = 1
	}
	// No OS window titles, typed text, launch arguments, or helper output enter
	// these surfaces. Status alone is sufficient to audit interrupted batches.
	a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peerName, Detail: detail + " [" + res.Status + "]", Decision: decision, Exit: &code, DesktopSession: session})
	a.notifyExecFinished(detail, "", peerName, code)
	_ = desktop.WriteResult(conn, res, data)
	return pending
}

func watchDesktopPeer(conn io.Reader, cancel context.CancelFunc) <-chan peerRead {
	ch := make(chan peerRead, 1)
	go func() { m, err := protocol.ReadMessage(conn); cancel(); ch <- peerRead{msg: m, err: err} }()
	return ch
}
