package agent

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/desktop"
	"wanctl/internal/eventlog"
	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
	"wanctl/internal/sessionauth"
)

type sessionAudit struct {
	grantID, credentialID, sessionID string
	workspaceCheck                   func() bool
	sessionCheck                     func() bool
	// execOnly is the one command a scoped command token may run; empty for
	// every other session. See docs/adr/0021-scoped-command-token.md.
	execOnly string
}

// scopedRequestAllowed is the device's half of a scoped command token: the
// request must be exactly "run this command, once, synchronously", and nothing
// else. It compares the whole message against the one canonical form instead
// of listing forbidden fields, so a field the protocol grows later is refused
// until someone decides it is safe. SpillAfter only chooses what happens to
// the output of that same command, so it is the one field left free. A cancel
// is accepted because a controller may send one after its command finished.
func scopedRequestAllowed(m protocol.Message, command string) bool {
	if m.Kind == protocol.KindCancel {
		return reflect.DeepEqual(m, protocol.Message{Kind: protocol.KindCancel})
	}
	if m.SpillAfter < 0 {
		return false
	}
	return reflect.DeepEqual(m, protocol.Message{Kind: protocol.KindExec, Command: command, OneShot: true, SpillAfter: m.SpillAfter})
}

func (a *Agent) relayCheckNoContent(ctx context.Context, path string, query url.Values) bool {
	return a.relayCheckNoContentAt(ctx, a.currentRelayURL(), path, query)
}

func (a *Agent) relayCheckNoContentAt(ctx context.Context, relayURL, path string, query url.Values) bool {
	if relayURL == "" {
		relayURL = a.currentRelayURL()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpBase(relayURL)+path+"?"+query.Encode(), nil)
	if err != nil {
		return false
	}
	admission.SetBearer(req, a.opts.Token)
	resp, err := (&http.Client{Transport: relayhttp.Shared(), Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}

func (a *Agent) workspaceSessionActive(ctx context.Context, auth sessionauth.Open, fp string) bool {
	return a.workspaceSessionActiveAt(ctx, a.currentRelayURL(), auth, fp)
}

func (a *Agent) workspaceSessionActiveAt(ctx context.Context, relayURL string, auth sessionauth.Open, fp string) bool {
	if ctx.Err() != nil || auth.GrantID != "" || !auth.ValidFor(a.DeviceID()) || !a.known.Has(fp) {
		return false
	}
	return a.relayCheckNoContentAt(ctx, relayURL, "/agent/workspace-check", url.Values{
		"device": {a.DeviceID()}, "inst": {a.inst}, "session": {auth.Session},
	})
}

func auditSession(auth sessionauth.Open) sessionAudit {
	if auth.GrantID == "" {
		return sessionAudit{}
	}
	return sessionAudit{grantID: auth.GrantID, credentialID: auth.CredentialID, sessionID: auth.Session, execOnly: auth.ExecOnly}
}

func (a *Agent) logSessionEvent(scope sessionAudit, e eventlog.Event) {
	if a.log == nil {
		return
	}
	e.GrantID, e.CredentialID, e.SessionID = scope.grantID, scope.credentialID, scope.sessionID
	a.log.Append(e)
}

func firstAudit(scopes []sessionAudit) sessionAudit {
	if len(scopes) != 0 {
		return scopes[0]
	}
	return sessionAudit{}
}

func rejectedRequestEvent(fp, name string, m protocol.Message, reason string) eventlog.Event {
	e := eventlog.Event{Type: "request", PeerFP: fp, PeerName: name, Detail: m.Kind, Decision: "denied: " + reason}
	if spec, ok := fileOpSpecs[m.Kind]; ok {
		e.Type, e.Detail = "file", spec.verb+" "+m.Path
		return e
	}
	switch m.Kind {
	case protocol.KindDesktop:
		e.Type, e.Detail = "exec", desktop.Summary(m.Action, m.Desktop, true)
	case protocol.KindExec, protocol.KindExecAsync, protocol.KindExecPoll:
		e.Type, e.Detail, e.Cwd = "exec", m.Command, m.Cwd
	case protocol.KindLogs:
		e.Type, e.Detail = "logs", "read event log"
	}
	return e
}

// delegationActive re-verifies a delegated grant via the authenticated device channel.
func (a *Agent) delegationActive(ctx context.Context, auth sessionauth.Open, fp string) bool {
	return a.delegationActiveAt(ctx, a.currentRelayURL(), auth, fp)
}

func (a *Agent) delegationActiveAt(ctx context.Context, relayURL string, auth sessionauth.Open, fp string) bool {
	if auth.GrantID == "" {
		return true
	}
	if ctx.Err() != nil || !auth.ValidFor(a.DeviceID()) || !auth.ControllerOK(fp) {
		return false
	}
	return a.relayCheckNoContentAt(ctx, relayURL, "/agent/delegation-check", url.Values{
		"device": {a.DeviceID()}, "inst": {a.inst}, "session": {auth.Session},
		"grant": {auth.GrantID}, "controller_fp": {fp},
	}) && ctx.Err() == nil && time.Now().Before(auth.ExpiresAt)
}

func checksPass(checks []func() bool) bool {
	for _, check := range checks {
		if check != nil && !check() {
			return false
		}
	}
	return true
}
