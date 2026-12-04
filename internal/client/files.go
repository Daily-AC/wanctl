package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"

	"wanctl/internal/protocol"
	"wanctl/internal/wsconn"
)

const (
	fileChunk         = 64 << 10
	pipelinedPutBytes = fileChunk // uploads up to one chunk pipeline behind the put header
)

// Push uploads a local file to remotePath on the target device.
func (c *Client) Push(ctx context.Context, target, local, remotePath string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := c.pushReader(ctx, target, remotePath, f, info.Size(), uint32(info.Mode().Perm())); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "pushed %s -> %s (%d bytes)\n", local, remotePath, info.Size())
	return nil
}

// PushBytes uploads in-memory bytes to remotePath on target (mode 0 defaults to 0644).
func (c *Client) PushBytes(ctx context.Context, target, remotePath string, data []byte, mode uint32) error {
	if mode == 0 {
		mode = 0o644
	}
	return c.pushReader(ctx, target, remotePath, bytes.NewReader(data), int64(len(data)), mode)
}

func (c *Client) pushReader(ctx context.Context, target, remotePath string, r io.Reader, size int64, mode uint32) error {
	if size < 0 || size > protocol.MaxFileSize {
		return fmt.Errorf("upload size %d outside supported range 0..%d", size, protocol.MaxFileSize)
	}
	conn, err := c.connectPipelined(ctx, target)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer wsconn.CloseOnCancel(ctx, conn)()

	if err := protocol.WriteMessage(conn, protocol.Message{
		Kind: protocol.KindFilePut, Path: remotePath, Size: size, Mode: mode,
	}); err != nil {
		return err
	}
	pipelined := size <= pipelinedPutBytes
	if !pipelined {
		if _, err := readReply(conn, protocol.KindOK, "remote refused upload"); err != nil {
			return err
		}
	}
	buf := make([]byte, fileChunk)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := protocol.WriteFrame(conn, protocol.FrameData, buf[:n]); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF}); err != nil {
		return err
	}
	if pipelined {
		if _, err := readReply(conn, protocol.KindOK, "remote refused upload"); err != nil {
			return err
		}
	}
	done, err := protocol.ReadMessage(conn)
	if err != nil {
		return err
	}
	if done.Kind == protocol.KindError {
		return fmt.Errorf("remote write failed: %s", done.Reason)
	}
	if done.Kind != protocol.KindOK {
		return fmt.Errorf("unexpected upload result: %s", done.Kind)
	}
	if done.Size != size {
		return fmt.Errorf("remote write size mismatch: got %d, want %d", done.Size, size)
	}
	return nil
}

// Pull downloads remotePath from the target device into local.
func (c *Client) Pull(ctx context.Context, target, remotePath, local string) error {
	conn, err := c.connectPipelined(ctx, target)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindFileGet, Path: remotePath}); err != nil {
		return err
	}
	meta, err := readReply(conn, protocol.KindFileMeta, "remote refused download")
	if err != nil {
		return err
	}
	mode := os.FileMode(meta.Mode)
	if mode == 0 {
		mode = 0o644
	}
	f, err := os.OpenFile(local, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer f.Close()

	var got int64
	for {
		ft, payload, err := protocol.ReadFrame(conn)
		if err != nil {
			return err
		}
		switch ft {
		case protocol.FrameData:
			if _, werr := f.Write(payload); werr != nil {
				return werr
			}
			got += int64(len(payload))
		case protocol.FrameJSON:
			m, _ := protocol.DecodeMessage(payload)
			if m.Kind == protocol.KindEOF {
				fmt.Fprintf(os.Stderr, "pulled %s -> %s (%d bytes)\n", remotePath, local, got)
				return nil
			}
			if m.Kind == protocol.KindError {
				return fmt.Errorf("remote read failed: %s", m.Reason)
			}
		}
	}
}
