package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"wanctl/internal/client"
	"wanctl/internal/protocol"

	mcpapi "github.com/mark3labs/mcp-go/mcp"
)

// workspaceRoute validates explicit target/workspace routing (no account-wide default).
func workspaceRoute(req mcpapi.CallToolRequest) (string, string, *mcpapi.CallToolResult) {
	target, raw := reqStr(req, "target", ""), reqStr(req, "workspace", "")
	if raw == "" {
		if target == "" {
			return "", "", mcpapi.NewToolResultError("pass target or workspace; there is no account-wide default workspace")
		}
		return target, "", nil
	}
	if target != "" {
		return "", "", mcpapi.NewToolResultError("pass workspace OR target, not both")
	}
	ref, err := client.ParseWorkspace(raw)
	if err != nil {
		return "", "", mcpapi.NewToolResultError(err.Error())
	}
	return ref.Target, ref.ID, nil
}

func workspaceResult(ref client.WorkspaceRef, r *protocol.WorkspaceResult) *mcpapi.CallToolResult {
	return workspaceResultForCommand(ref, r, "")
}

func workspaceResultForCommand(ref client.WorkspaceRef, r *protocol.WorkspaceResult, command string) *mcpapi.CallToolResult {
	result := mcpapi.NewToolResultText(workspaceTextForCommand(ref, r, command))
	if r.Done && (r.Error != "" || r.Code != 0) {
		result.IsError = true
	}
	return result
}

func workspaceText(ref client.WorkspaceRef, r *protocol.WorkspaceResult) string {
	return workspaceTextForCommand(ref, r, "")
}

func workspaceTextForCommand(ref client.WorkspaceRef, r *protocol.WorkspaceResult, command string) string {
	var b strings.Builder
	if r.RequestID == "" {
		fmt.Fprintf(&b, "workspace: %q\nroot: %q\nstate: %q\n", ref.String(), r.Root, r.State)
		if r.ActiveRequestID != "" {
			fmt.Fprintf(&b, "active request: %q\n", r.ActiveRequestID)
		}
		return b.String()
	}
	switch {
	case r.Done:
		fmt.Fprintf(&b, "request %q: done, exit %d\n", r.RequestID, r.Code)
	case r.RequestState == "approving":
		fmt.Fprintf(&b, "request %q: waiting for the device owner's approval\n", r.RequestID)
	default:
		fmt.Fprintf(&b, "request %q: running\n", r.RequestID)
	}
	if r.Error != "" {
		fmt.Fprintf(&b, "error: %q\n", r.Error)
	}
	if r.State != "open" {
		fmt.Fprintf(&b, "workspace state: %q\n", r.State)
	}
	if r.ActiveRequestID != "" && r.ActiveRequestID != r.RequestID {
		fmt.Fprintf(&b, "active request: %q\n", r.ActiveRequestID)
	}
	if r.Done && r.Cwd != "" {
		fmt.Fprintf(&b, "cwd: %q\n", r.Cwd)
	}
	if !r.Done || r.NextOffset < r.RetainedBytes {
		fmt.Fprintf(&b, "next_offset: %d\n", r.NextOffset)
	}
	if r.Truncated {
		fmt.Fprintf(&b, "the device kept only the first %d of %d output bytes\n", r.RetainedBytes, r.OutputBytes)
	}
	exit := 0
	if r.Done {
		exit = r.Code
	}
	output := leanOutput(r.Output, exit, command)
	if output == "" {
		if r.Done && r.OutputBytes == 0 {
			b.WriteString("(no output)\n")
		}
		return b.String()
	}
	b.WriteString("\n")
	b.WriteString(lineEnded(output))
	return b.String()
}

type workspaceOutcome struct{ ref, state string }
type workspaceOutcomeKey struct{}

func reportWorkspaceOutcome(ctx context.Context, ref client.WorkspaceRef, r *protocol.WorkspaceResult) {
	if sink, ok := ctx.Value(workspaceOutcomeKey{}).(*workspaceOutcome); ok {
		sink.ref, sink.state = ref.String(), r.State
	}
}

var execWait = 20 * time.Second

func pollPause(i int) time.Duration {
	switch i {
	case 0:
		return 250 * time.Millisecond
	case 1:
		return 500 * time.Millisecond
	case 2:
		return time.Second
	}
	return 2 * time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func waitWorkspace(ctx context.Context, c *client.Client, ref client.WorkspaceRef, offset int64, r *protocol.WorkspaceResult) *protocol.WorkspaceResult {
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-min(clampReserve, execWait/10)))
		defer cancel()
	}
	for i := 0; !r.Done; i++ {
		if !sleepCtx(ctx, pollPause(i)) {
			break
		}
		next, err := c.Workspace(ctx, ref, "poll", protocol.Message{RequestID: r.RequestID, Offset: offset})
		if err != nil {
			break
		}
		r = next
	}
	return r
}

const clampReserve = 2 * time.Second

func settleWorkspace(ctx context.Context, c *client.Client, ref client.WorkspaceRef, offset int64, r *protocol.WorkspaceResult) *protocol.WorkspaceResult {
	ctx, cancel := context.WithTimeout(ctx, execWait)
	defer cancel()
	return clampWorkspace(ctx, c, ref, offset, waitWorkspace(ctx, c, ref, offset, r))
}

// clampWorkspace bounds returned output to maxExecStream (head + tail around a
// skipped gap), falling back to the device's forward page if non-UTF-8 byte
// replacement invalidates byte-offset arithmetic.
func clampWorkspace(ctx context.Context, c *client.Client, ref client.WorkspaceRef, offset int64, r *protocol.WorkspaceResult) *protocol.WorkspaceResult {
	if r.RequestID == "" || r.RetainedBytes-offset <= maxExecStream || int64(len(r.Output)) != r.NextOffset-offset {
		return r
	}
	tailN := int64(maxExecStream - clampHead)
	tailStart := r.RetainedBytes - tailN
	t, err := c.Workspace(ctx, ref, "poll", protocol.Message{RequestID: r.RequestID, Offset: tailStart})
	if err != nil {
		return r
	}
	// Each trailing byte of a rune split at tailStart becomes a 3-byte U+FFFD
	// (+2 bytes vs raw). Strip leading split bytes only when they explain all excess.
	tail := t.Output
	if excess := int64(len(tail)) - (t.NextOffset - tailStart); excess != 0 {
		k := int(excess / 2)
		split := strings.Repeat("\uFFFD", k)
		if excess%2 != 0 || k >= utf8.UTFMax || !strings.HasPrefix(tail, split) || strings.ContainsRune(tail[len(split):], utf8.RuneError) {
			return r
		}
		tail, tailStart = tail[len(split):], tailStart+int64(k)
	}
	if int64(len(tail)) > tailN {
		trimmed := trimRuneBoundary(tail, int(tailN))
		t.NextOffset -= int64(len(tail) - len(trimmed))
		tail = trimmed
	}
	head := trimRuneBoundary(r.Output, clampHead)
	gap := offset + int64(len(head))
	out := *t
	out.Output = head + fmt.Sprintf("\n[... %d bytes skipped; poll with offset=%d to read from there ...]\n", tailStart-gap, gap) + tail
	return &out
}

func mcpWorkspace(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	return withClient(ctx, true, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		action, raw := reqStr(req, "action", "status"), reqStr(req, "workspace", "")
		var (
			ref client.WorkspaceRef
			err error
		)
		if action == "enter" && raw == "" {
			if reqStr(req, "root", "") == "" {
				return mcpapi.NewToolResultError("root is required when entering a workspace")
			}
			ref, err = c.PrepareWorkspace(ctx, reqStr(req, "target", ""))
		} else {
			if reqStr(req, "target", "") != "" {
				return mcpapi.NewToolResultError("pass workspace OR target, not both")
			}
			ref, err = client.ParseWorkspace(raw)
		}
		if err != nil {
			return dialErrorResult(sess, err)
		}
		switch action {
		case "enter":
			action = "open"
		case "exit":
			action = "close"
		case "attach":
			action = "status"
		case "status", "cancel":
		default:
			return mcpapi.NewToolResultError("action must be enter, attach, status, cancel, or exit")
		}
		r, err := c.Workspace(ctx, ref, action, protocol.Message{Path: reqStr(req, "root", ""), RequestID: reqStr(req, "request_id", "")})
		if err != nil {
			return appendError(dialErrorResult(sess, err), fmt.Sprintf("workspace=%q", ref.String()))
		}
		reportWorkspaceOutcome(ctx, ref, r)
		return workspaceResult(ref, r)
	})
}

func mcpWorkspaceExec(ctx context.Context, req mcpapi.CallToolRequest, immediate bool) (*mcpapi.CallToolResult, error) {
	target, id, hint := workspaceRoute(req)
	if hint != nil {
		return hint, nil
	}
	command, hint := execSource(req)
	if hint != nil {
		return hint, nil
	}
	return withClient(ctx, true, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		ref := client.WorkspaceRef{Target: target, ID: id}
		rid := reqStr(req, "request_id", "")
		if rid == "" {
			rid = client.NewRequestID()
		}
		action, source, interp := "exec", reqStr(req, "script", ""), reqStr(req, "interp", "")
		if source != "" {
			action = "exec_script"
		} else {
			interp = ""
		}
		wait := 1000
		if immediate {
			wait = 0
		}
		r, err := c.Workspace(ctx, ref, action, protocol.Message{
			Command: command, RequestID: rid, Cwd: reqStr(req, "cwd", ""),
			Script: source, Interp: interp, WaitMillis: wait,
			OneShot: reqBool(req, "oneshot"), Elevate: reqBool(req, "elevate"), Via: reqStr(req, "via", ""),
		})
		if err != nil {
			return appendError(dialErrorResult(sess, err), fmt.Sprintf("workspace=%q request_id=%q", ref.String(), rid))
		}
		if !immediate {
			r = settleWorkspace(ctx, c, ref, 0, r)
		}
		return workspaceResultForCommand(ref, r, command)
	})
}

func mcpWorkspacePoll(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
	target, id, hint := workspaceRoute(req)
	if hint != nil {
		return hint, nil
	}
	rid := reqStr(req, "job_id", "")
	if rid == "" {
		return mcpapi.NewToolResultError("job_id is the request_id returned by workspace exec"), nil
	}
	return withClient(ctx, true, func(sess sessionAPI, c *client.Client) *mcpapi.CallToolResult {
		ref := client.WorkspaceRef{Target: target, ID: id}
		offset := int64(reqInt(req, "offset"))
		r, err := c.Workspace(ctx, ref, "poll", protocol.Message{RequestID: rid, Offset: offset})
		if err != nil {
			return dialErrorResult(sess, err)
		}
		return workspaceResult(ref, settleWorkspace(ctx, c, ref, offset, r))
	})
}
