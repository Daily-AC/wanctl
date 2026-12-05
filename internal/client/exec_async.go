package client

import (
	"context"
	"fmt"
	"io"

	"wanctl/internal/protocol"
)

// ExecAsync starts command as a background job on target and returns the job id.
func (c *Client) ExecAsync(ctx context.Context, target, command, cwd string) (string, error) {
	msg := protocol.Message{Kind: protocol.KindExecAsync, Command: command, Cwd: cwd}
	for attempt := range 2 {
		lease, err := c.acquire(ctx, target, false, attempt > 0)
		if err != nil {
			return "", err
		}
		lease.armCancel(ctx)
		if err := protocol.WriteMessage(lease.conn, msg); err != nil {
			lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil && isWriteUndelivered(err) {
				c.onStaleRetry(err)
				continue
			}
			return "", err
		}
		reply, err := readReply(lease.conn, protocol.KindOK, "remote error")
		if err != nil {
			closeErr := lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil && (isHTTPUpRefused(err) || isHTTPUpRefused(closeErr)) {
				c.onStaleRetry(err, closeErr)
				continue
			}
			return "", err
		}
		if reply.JobID == "" {
			lease.release(false)
			return "", fmt.Errorf("device accepted job but returned no id")
		}
		lease.release(true)
		return reply.JobID, nil
	}
	return "", io.EOF
}

// ExecPollTo fetches background job output after offset and returns status.
func (c *Client) ExecPollTo(ctx context.Context, target, jobID string, offset int64, out io.Writer) (newOffset int64, running bool, code int, err error) {
	msg := protocol.Message{Kind: protocol.KindExecPoll, JobID: jobID, Offset: offset}
	for attempt := range 2 {
		lease, err := c.acquire(ctx, target, false, attempt > 0)
		if err != nil {
			return offset, false, -1, err
		}
		// Close the underlying net.Conn on cancel to avoid TLS close_notify blocking on a stalled peer.
		lease.armCancel(ctx)
		if err := protocol.WriteMessage(lease.conn, msg); err != nil {
			lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil && isRetryableStaleErr(err) {
				c.onStaleRetry(err)
				continue
			}
			return offset, false, -1, err
		}
		wrote := false
		m, err := readStdoutStream(lease.conn, trackingWriter{w: out, wrote: &wrote})
		if err != nil {
			lease.release(false)
			if lease.reused && attempt == 0 && !wrote && ctx.Err() == nil && isRetryableStaleErr(err) {
				c.onStaleRetry(err)
				continue
			}
			return offset, false, -1, err
		}
		lease.release(true)
		return m.Offset, m.Running, m.Code, nil
	}
	return offset, false, -1, io.EOF
}
