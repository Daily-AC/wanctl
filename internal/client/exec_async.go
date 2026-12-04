package client

import (
	"context"
	"fmt"
	"io"

	"wanctl/internal/protocol"
	"wanctl/internal/wsconn"
)

// ExecAsync starts command as a background job on target and returns the job id.
func (c *Client) ExecAsync(ctx context.Context, target, command, cwd string) (string, error) {
	conn, err := c.connect(ctx, target)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExecAsync, Command: command, Cwd: cwd}); err != nil {
		return "", err
	}
	reply, err := readReply(conn, protocol.KindOK, "remote error")
	if err != nil {
		return "", err
	}
	if reply.JobID == "" {
		return "", fmt.Errorf("device accepted job but returned no id")
	}
	return reply.JobID, nil
}

// ExecPollTo fetches background job output after offset and returns status.
func (c *Client) ExecPollTo(ctx context.Context, target, jobID string, offset int64, out io.Writer) (newOffset int64, running bool, code int, err error) {
	conn, err := c.connect(ctx, target)
	if err != nil {
		return offset, false, -1, err
	}
	defer conn.Close()
	// Close the underlying net.Conn to avoid TLS close_notify blocking on a stalled peer.
	defer wsconn.CloseOnCancel(ctx, conn.NetConn())()
	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExecPoll, JobID: jobID, Offset: offset}); err != nil {
		return offset, false, -1, err
	}
	m, err := readStdoutStream(conn, out)
	if err != nil {
		return offset, false, -1, err
	}
	return m.Offset, m.Running, m.Code, nil
}
