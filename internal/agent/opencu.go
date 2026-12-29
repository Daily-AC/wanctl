package agent

import (
	"context"
	"encoding/json"
	"io"

	"wanctl/internal/desktop"
	"wanctl/internal/eventlog"
	"wanctl/internal/pluginhost"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
)

func (a *Agent) doOpenCU(conn io.ReadWriter, fp, peer string, m protocol.Message, audit sessionAudit, start desktop.OpenCUStart, checks ...func() bool) <-chan peerRead {
	ctx, cancel := context.WithCancel(a.shutdown())
	defer cancel()
	pending := watchDesktopPeer(conn, cancel)
	action, release, err := a.beginDesktopAction(ctx, fp)
	if err != nil {
		rejectWriter(conn, m.RequestID)
		return pending
	}
	ctx = action
	summary := desktop.Summary("act", m.Desktop, false)
	decision := "not-executed"
	var session *uint32
	ctx = desktop.WithSessionObserver(ctx, func(id uint32) { session = &id })
	approve := func(fresh bool) bool {
		if ctx.Err() != nil || !checksPass(checks) {
			return false
		}
		request := policy.Request{Kind: policy.KindExec, Cmd: summary, Peer: fp}
		var ok bool
		if fresh {
			// A person's stop cannot be cleared by bypass, saved rules or late grants.
			// Do not remember this decision as a rule, even if the UI offers that choice.
			decision = "denied: OpenCU stopped; fresh approval required"
			if a.askContext(ctx, request).Allow && ctx.Err() == nil {
				ok = true
				decision = "approved: OpenCU resumed by person"
			}
		} else {
			ok, decision = a.gateContext(ctx, request, checks...)
		}
		return ok && ctx.Err() == nil && checksPass(checks)
	}
	res := a.desktop.DoOpenCU(ctx, fp, m.RequestID, *m.Desktop, approve, start)
	// Local cleanup is complete. A stalled peer must not hold the writer.
	release()
	code := 0
	var toolResult struct {
		IsError bool `json:"isError"`
	}
	if res.OpenCU != nil {
		_ = json.Unmarshal(res.OpenCU.Result, &toolResult)
	}
	if res.Status != "completed" || toolResult.IsError {
		code = 1
	}
	a.logSessionEvent(audit, eventlog.Event{Type: "exec", PeerFP: fp, PeerName: peer, Detail: summary + " [" + res.Status + "]", Decision: decision, Exit: &code, DesktopSession: session})
	a.notifyExecFinished(summary, "", peer, code)
	_ = desktop.WriteResult(conn, res, nil)
	return pending
}

func (a *Agent) PrepareDesktopUpdate() func() {
	a.installMu.Lock()
	resume := a.desktop.PauseForUpdate()
	return func() { resume(); a.installMu.Unlock() }
}

// CloseDesktop is bounded cleanup for the production exit/re-exec path, which
// must not wait for an unrelated terminal prompt blocked in Scanln.
func (a *Agent) CloseDesktop() {
	if stop := a.extensions.desktop.stop; stop != nil {
		// View-only and still-pending grants do not have a writer lease.
		stop()
	}
	if control := a.extensions.desktop.control; control != nil {
		control.Revoke(pluginhost.Stopped)
	}
	a.desktop.Close()
}
