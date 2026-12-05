package client

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"wanctl/internal/protocol"
)

// PullBytes reads a bounded remote file without opening any local server file.
// It uses the same device-side file-get policy as Pull.
func (c *Client) PullBytes(ctx context.Context, target, path string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 || maxBytes > protocol.MaxFileSize {
		return nil, fmt.Errorf("invalid read limit")
	}
	for attempt := range 2 {
		lease, err := c.acquire(ctx, target, false, attempt > 0)
		if err != nil {
			return nil, err
		}
		lease.armCancel(ctx)
		data, err := pullBytesOver(lease.conn, path, maxBytes)
		if err == nil {
			lease.release(true)
			return data, nil
		}
		lease.release(false)
		if lease.reused && attempt == 0 && ctx.Err() == nil && isRetryableStaleErr(err) {
			c.onStaleRetry(err)
			continue
		}
		return nil, err
	}
	return nil, io.EOF
}

func pullBytesOver(conn io.ReadWriter, path string, maxBytes int64) ([]byte, error) {
	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindFileGet, Path: path}); err != nil {
		return nil, err
	}
	meta, err := readReply(conn, protocol.KindFileMeta, "remote refused download")
	if err != nil {
		return nil, err
	}
	if meta.Size < 0 || meta.Size > maxBytes {
		return nil, &remoteProtocolError{msg: "remote file exceeds read limit or returned invalid metadata"}
	}
	var out bytes.Buffer
	for {
		kind, payload, err := protocol.ReadFrame(conn)
		if err != nil {
			return nil, err
		}
		switch kind {
		case protocol.FrameData:
			if int64(out.Len())+int64(len(payload)) > maxBytes || int64(out.Len())+int64(len(payload)) > meta.Size {
				return nil, &remoteProtocolError{msg: "remote file exceeds announced size or read limit"}
			}
			out.Write(payload)
		case protocol.FrameJSON:
			message, err := protocol.DecodeMessage(payload)
			if err != nil {
				return nil, err
			}
			if message.Kind == protocol.KindEOF {
				if int64(out.Len()) != meta.Size {
					return nil, &remoteProtocolError{msg: "remote file size mismatch"}
				}
				return out.Bytes(), nil
			}
			if message.Kind == protocol.KindError {
				return nil, &remoteProtocolError{msg: fmt.Sprintf("remote read failed: %s", message.Reason)}
			}
			return nil, &remoteProtocolError{msg: "unexpected file response"}
		default:
			return nil, &remoteProtocolError{msg: "unexpected file frame"}
		}
	}
}
