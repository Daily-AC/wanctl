package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"wanctl/internal/protocol"
)

// WorkspaceRef locates a workspace; it never grants access by itself.
type WorkspaceRef struct{ Target, ID string }

func (r WorkspaceRef) String() string { return r.Target + "#" + r.ID }

func ParseWorkspace(ref string) (WorkspaceRef, error) {
	target, id, ok := strings.Cut(ref, "#")
	if !ok || len(strings.Split(target, "/")) != 2 || len(id) != 34 || !strings.HasPrefix(id, "w-") {
		return WorkspaceRef{}, fmt.Errorf("invalid workspace reference; use the exact workspace returned by wanctl_workspace")
	}
	if _, err := hex.DecodeString(id[2:]); err != nil {
		return WorkspaceRef{}, fmt.Errorf("invalid workspace ID")
	}
	if _, _, ok := splitOwnerDevice(target); !ok {
		return WorkspaceRef{}, fmt.Errorf("invalid workspace target")
	}
	return WorkspaceRef{target, id}, nil
}

func NewRequestID() string { return "r-" + rand.Text() }

// Resolve aliases once and choose an ID before opening, so a lost response
// can be recovered without creating a second workspace.
func (c *Client) PrepareWorkspace(ctx context.Context, target string) (WorkspaceRef, error) {
	canonical, err := c.resolve(ctx, target)
	if err != nil {
		return WorkspaceRef{}, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return WorkspaceRef{}, err
	}
	return WorkspaceRef{canonical, "w-" + hex.EncodeToString(id[:])}, nil
}

func (c *Client) Workspace(ctx context.Context, ref WorkspaceRef, action string, req protocol.Message) (*protocol.WorkspaceResult, error) {
	req.Kind, req.Action, req.WorkspaceID = protocol.KindWorkspace, action, ref.ID
	res, err := c.workspaceRoundTrip(ctx, ref, req)
	if err != nil {
		var lost *workspaceExchangeError
		if errors.As(err, &lost) {
			return nil, fmt.Errorf("workspace result unknown: %w; workspace=%s request_id=%s; query this reference before resubmitting", err, ref.String(), req.RequestID)
		}
		return nil, err
	}
	if res.Kind == protocol.KindError && strings.Contains(res.Reason, "unknown request") {
		return nil, &UnsupportedError{Target: ref.Target, Kind: protocol.KindWorkspace}
	}
	if res.Kind == protocol.KindError && action == "exec_script" && strings.Contains(res.Reason, "unknown workspace action") {
		return nil, fmt.Errorf("device agent does not support persistent workspace scripts; update the device agent")
	}
	if res.Kind == protocol.KindReject {
		return nil, rejectError(res)
	}
	if res.Kind == protocol.KindError {
		return nil, fmt.Errorf("%s", res.Reason)
	}
	if res.Kind != protocol.KindWorkspace || res.Workspace == nil || res.Workspace.ID != ref.ID {
		return nil, fmt.Errorf("invalid workspace response; nothing may fall back to legacy exec")
	}
	if action == "close" && c.workspaceLink != nil {
		c.workspaceLink.Drop()
	}
	return res.Workspace, nil
}

func (c *Client) workspaceRoundTrip(ctx context.Context, ref WorkspaceRef, req protocol.Message) (protocol.Message, error) {
	// Cancellation and exit must get through even if the shared connection is
	// waiting on a human approval. They use an independently authenticated leg.
	independent := req.Action == "cancel" || req.Action == "close"
	if c.workspaceLink != nil && !independent {
		return c.workspaceLink.exchange(ctx, c, ref, req)
	}
	idempotent := req.Action == "status" || req.Action == "poll" || req.Action == protocol.KindFileRead
	for attempt := range 2 {
		lease, err := c.acquire(ctx, ref.Target, false, attempt > 0 || independent)
		if err != nil {
			return protocol.Message{}, err
		}
		// The transport, not the TLS conn: see ExecPollTo.
		lease.armCancel(ctx)
		if err := protocol.WriteMessage(lease.conn, req); err != nil {
			lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil && (idempotent || isWriteUndelivered(err)) {
				c.onStaleRetry(err)
				continue
			}
			return protocol.Message{}, &workspaceExchangeError{err}
		}
		res, err := protocol.ReadMessage(lease.conn)
		if err != nil {
			closeErr := lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil && (idempotent || isHTTPUpRefused(err) || isHTTPUpRefused(closeErr)) {
				c.onStaleRetry(err, closeErr)
				continue
			}
			return protocol.Message{}, &workspaceExchangeError{err}
		}
		clean := !independent && (res.Kind == protocol.KindWorkspace || res.Kind == protocol.KindFileResult)
		lease.release(clean)
		return res, nil
	}
	return protocol.Message{}, &workspaceExchangeError{io.EOF}
}
