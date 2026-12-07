package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"wanctl/internal/filecodec"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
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
	seeker, canRewind := r.(io.Seeker)
	for attempt := range 2 {
		if attempt > 0 {
			if _, err := seeker.Seek(0, io.SeekStart); err != nil {
				return err
			}
		}
		lease, err := c.acquire(ctx, target, true, attempt > 0)
		if err != nil {
			return err
		}
		resetConnTransferStats(lease.conn)
		lease.armCancel(ctx)
		start := time.Now()
		bytesWire, compressed, err := pushOver(lease.conn, remotePath, r, size, mode)
		if err == nil {
			c.recordTransferWithPath(ctx, lease.conn, lease.effectivePath(c), metrics.DirUp, size, bytesWire, compressed, time.Since(start))
			lease.release(true)
			return nil
		}
		closeErr := lease.release(false)
		if lease.reused && attempt == 0 && canRewind && ctx.Err() == nil && (isWriteUndelivered(err) || isHTTPUpRefused(closeErr)) {
			c.onStaleRetry(err, closeErr)
			continue
		}
		return err
	}
	return io.EOF
}

func pushOver(conn io.ReadWriter, remotePath string, r io.Reader, size int64, mode uint32) (bytesWire int64, compressed bool, err error) {
	if size > pipelinedPutBytes && filecodec.ShouldTryExtension(remotePath) {
		buf := make([]byte, fileChunk)
		n, rerr := io.ReadFull(r, buf)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return 0, false, rerr
		}
		firstChunk := buf[:n]
		eof := rerr == io.EOF || rerr == io.ErrUnexpectedEOF

		if filecodec.IsCompressibleSample(firstChunk) {
			if err := protocol.WriteMessage(conn, protocol.Message{
				Kind:   protocol.KindFilePut,
				Path:   remotePath,
				Size:   size,
				Mode:   mode,
				Accept: []string{filecodec.EncodingZstd},
			}); err != nil {
				return 0, false, err
			}
			reply, err := readReply(conn, protocol.KindOK, "remote refused upload")
			if err != nil {
				return 0, false, err
			}
			switch reply.Encoding {
			case filecodec.EncodingZstd:
				fw := newFrameDataWriter(conn)
				enc, err := filecodec.NewEncoder(fw)
				if err != nil {
					return 0, false, err
				}
				if len(firstChunk) > 0 {
					if _, err := enc.Write(firstChunk); err != nil {
						_ = enc.Close()
						return 0, false, err
					}
				}
				if !eof {
					for {
						nr, rerr := r.Read(buf)
						if nr > 0 {
							if _, err := enc.Write(buf[:nr]); err != nil {
								_ = enc.Close()
								return 0, false, err
							}
						}
						if rerr == io.EOF {
							break
						}
						if rerr != nil {
							_ = enc.Close()
							return 0, false, rerr
						}
					}
				}
				if err := enc.Close(); err != nil {
					return 0, false, err
				}
				if err := fw.Flush(); err != nil {
					return 0, false, err
				}
				bytesWire = fw.bytesWire
				compressed = true
			case "":
				if bytesWire, err = writeRawWithFirstChunk(conn, firstChunk, eof, r, buf); err != nil {
					return 0, false, err
				}
			default:
				return 0, false, &remoteProtocolError{msg: fmt.Sprintf("unexpected upload encoding: %s", reply.Encoding)}
			}
		} else {
			if err := protocol.WriteMessage(conn, protocol.Message{
				Kind: protocol.KindFilePut, Path: remotePath, Size: size, Mode: mode,
			}); err != nil {
				return 0, false, err
			}
			if _, err := readReply(conn, protocol.KindOK, "remote refused upload"); err != nil {
				return 0, false, err
			}
			if bytesWire, err = writeRawWithFirstChunk(conn, firstChunk, eof, r, buf); err != nil {
				return 0, false, err
			}
		}

		if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF}); err != nil {
			return 0, false, err
		}
		if err := readUploadDone(conn, size); err != nil {
			return 0, false, err
		}
		return bytesWire, compressed, nil
	}

	if err := protocol.WriteMessage(conn, protocol.Message{
		Kind: protocol.KindFilePut, Path: remotePath, Size: size, Mode: mode,
	}); err != nil {
		return 0, false, err
	}
	pipelined := size <= pipelinedPutBytes
	if !pipelined {
		if _, err := readReply(conn, protocol.KindOK, "remote refused upload"); err != nil {
			return 0, false, err
		}
	}
	buf := make([]byte, fileChunk)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if err := protocol.WriteFrame(conn, protocol.FrameData, buf[:n]); err != nil {
				return 0, false, err
			}
			bytesWire += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, false, rerr
		}
	}
	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF}); err != nil {
		return 0, false, err
	}
	if pipelined {
		if _, err := readReply(conn, protocol.KindOK, "remote refused upload"); err != nil {
			return 0, false, err
		}
	}
	if err := readUploadDone(conn, size); err != nil {
		return 0, false, err
	}
	return bytesWire, false, nil
}

func writeRawWithFirstChunk(conn io.Writer, firstChunk []byte, eof bool, r io.Reader, buf []byte) (int64, error) {
	var wire int64
	if len(firstChunk) > 0 {
		if err := protocol.WriteFrame(conn, protocol.FrameData, firstChunk); err != nil {
			return 0, err
		}
		wire += int64(len(firstChunk))
	}
	if !eof {
		for {
			nr, rerr := r.Read(buf)
			if nr > 0 {
				if err := protocol.WriteFrame(conn, protocol.FrameData, buf[:nr]); err != nil {
					return 0, err
				}
				wire += int64(nr)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return 0, rerr
			}
		}
	}
	return wire, nil
}

func readUploadDone(conn io.Reader, wantSize int64) error {
	done, err := protocol.ReadMessage(conn)
	if err != nil {
		return err
	}
	if done.Kind == protocol.KindError {
		return &remoteProtocolError{msg: fmt.Sprintf("remote write failed: %s", done.Reason)}
	}
	if done.Kind != protocol.KindOK {
		return &remoteProtocolError{msg: fmt.Sprintf("unexpected upload result: %s", done.Kind)}
	}
	if done.Size != wantSize {
		return &remoteProtocolError{msg: fmt.Sprintf("remote write size mismatch: got %d, want %d", done.Size, wantSize)}
	}
	return nil
}

type frameDataWriter struct {
	conn      io.Writer
	buf       []byte
	bytesWire int64
}

func newFrameDataWriter(conn io.Writer) *frameDataWriter {
	return &frameDataWriter{conn: conn, buf: make([]byte, 0, fileChunk)}
}

func (w *frameDataWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if len(w.buf) == 0 && len(p) >= fileChunk {
			if err := protocol.WriteFrame(w.conn, protocol.FrameData, p[:fileChunk]); err != nil {
				return total - len(p), err
			}
			w.bytesWire += fileChunk
			p = p[fileChunk:]
			continue
		}
		space := fileChunk - len(w.buf)
		take := min(space, len(p))
		w.buf = append(w.buf, p[:take]...)
		p = p[take:]
		if len(w.buf) == fileChunk {
			if err := protocol.WriteFrame(w.conn, protocol.FrameData, w.buf); err != nil {
				return total - len(p), err
			}
			w.bytesWire += fileChunk
			w.buf = w.buf[:0]
		}
	}
	return total, nil
}

func (w *frameDataWriter) Flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	err := protocol.WriteFrame(w.conn, protocol.FrameData, w.buf)
	if err == nil {
		w.bytesWire += int64(len(w.buf))
	}
	w.buf = w.buf[:0]
	return err
}

type zstdPullResult struct {
	written int64
	err     error
}

// Pull downloads remotePath from the target device into local.
func (c *Client) Pull(ctx context.Context, target, remotePath, local string) error {
	start := time.Now()
	var (
		lease *connLease
		meta  protocol.Message
	)
	for attempt := range 2 {
		var err error
		lease, err = c.acquire(ctx, target, true, attempt > 0)
		if err != nil {
			return err
		}
		resetConnTransferStats(lease.conn)
		lease.armCancel(ctx)
		if err := protocol.WriteMessage(lease.conn, protocol.Message{
			Kind:   protocol.KindFileGet,
			Path:   remotePath,
			Accept: []string{filecodec.EncodingZstd},
		}); err != nil {
			lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil && isRetryableStaleErr(err) {
				c.onStaleRetry(err)
				continue
			}
			return err
		}
		meta, err = readReply(lease.conn, protocol.KindFileMeta, "remote refused download")
		if err != nil {
			lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil && isRetryableStaleErr(err) {
				c.onStaleRetry(err)
				continue
			}
			return err
		}
		break
	}
	clean := false
	defer func() { lease.release(clean) }()

	if meta.Encoding != "" && meta.Encoding != filecodec.EncodingZstd {
		return fmt.Errorf("unsupported download encoding %q", meta.Encoding)
	}
	if meta.Encoding == filecodec.EncodingZstd && meta.Size < 0 {
		return fmt.Errorf("invalid compressed download size %d", meta.Size)
	}

	mode := os.FileMode(meta.Mode)
	if mode == 0 {
		mode = 0o644
	}
	f, err := os.CreateTemp(filepath.Dir(local), ".wanctl-pull-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	committed := false
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		return err
	}

	if meta.Encoding == filecodec.EncodingZstd {
		pr, pw := io.Pipe()
		resCh := make(chan zstdPullResult, 1)
		joined := false
		defer func() {
			if !joined {
				_ = pw.CloseWithError(io.ErrUnexpectedEOF)
				<-resCh
			}
		}()

		go func() {
			defer pr.Close()
			dec, err := filecodec.NewDecoder(pr)
			if err != nil {
				resCh <- zstdPullResult{err: err}
				return
			}
			defer dec.Close()
			n, err := io.Copy(f, io.LimitReader(dec, meta.Size+1))
			if err != nil {
				resCh <- zstdPullResult{written: n, err: err}
				return
			}
			if n > meta.Size {
				resCh <- zstdPullResult{written: n, err: fmt.Errorf("download exceeds declared size %d", meta.Size)}
				return
			}
			if n != meta.Size {
				resCh <- zstdPullResult{written: n, err: fmt.Errorf("download size mismatch: got %d, want %d", n, meta.Size)}
				return
			}
			var extra [1]byte
			extraN, eofErr := dec.Read(extra[:])
			if extraN > 0 {
				resCh <- zstdPullResult{written: n + int64(extraN), err: fmt.Errorf("download exceeds declared size %d", meta.Size)}
				return
			}
			if eofErr != io.EOF {
				if eofErr == nil {
					eofErr = fmt.Errorf("unexpected trailing data in zstd stream")
				}
				resCh <- zstdPullResult{written: n, err: eofErr}
				return
			}
			var tail [1]byte
			if tn, terr := pr.Read(tail[:]); tn > 0 || (terr != nil && terr != io.EOF) {
				if tn > 0 {
					resCh <- zstdPullResult{written: n, err: fmt.Errorf("trailing bytes after zstd stream")}
					return
				}
				resCh <- zstdPullResult{written: n, err: terr}
				return
			}
			resCh <- zstdPullResult{written: n}
		}()

		var bytesWire int64
		for {
			ft, payload, err := protocol.ReadFrame(lease.conn)
			if err != nil {
				return err
			}
			switch ft {
			case protocol.FrameData:
				bytesWire += int64(len(payload))
				if _, werr := pw.Write(payload); werr != nil {
					_ = pw.CloseWithError(werr)
					res := <-resCh
					joined = true
					if res.err != nil {
						return res.err
					}
					return werr
				}
			case protocol.FrameJSON:
				m, err := protocol.DecodeMessage(payload)
				if err != nil {
					return err
				}
				if m.Kind == protocol.KindEOF {
					_ = pw.Close()
					res := <-resCh
					joined = true
					if res.err != nil {
						return res.err
					}
					if res.written != meta.Size {
						return fmt.Errorf("download size mismatch: got %d, want %d", res.written, meta.Size)
					}
					if err := f.Close(); err != nil {
						f = nil
						return err
					}
					f = nil
					if err := os.Rename(tmpPath, local); err != nil {
						return err
					}
					committed = true
					clean = true
					c.recordTransferWithPath(ctx, lease.conn, lease.effectivePath(c), metrics.DirDown, res.written, bytesWire, true, time.Since(start))
					fmt.Fprintf(os.Stderr, "pulled %s -> %s (%d bytes)\n", remotePath, local, res.written)
					return nil
				}
				if m.Kind == protocol.KindError {
					return fmt.Errorf("remote read failed: %s", m.Reason)
				}
				return fmt.Errorf("unexpected file response: %s", m.Kind)
			default:
				return fmt.Errorf("unexpected file frame: %d", ft)
			}
		}
	}

	var got int64
	for {
		ft, payload, err := protocol.ReadFrame(lease.conn)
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
			m, err := protocol.DecodeMessage(payload)
			if err != nil {
				return err
			}
			if m.Kind == protocol.KindEOF {
				if err := f.Close(); err != nil {
					f = nil
					return err
				}
				f = nil
				if err := os.Rename(tmpPath, local); err != nil {
					return err
				}
				committed = true
				clean = true
				c.recordTransferWithPath(ctx, lease.conn, lease.effectivePath(c), metrics.DirDown, got, got, false, time.Since(start))
				fmt.Fprintf(os.Stderr, "pulled %s -> %s (%d bytes)\n", remotePath, local, got)
				return nil
			}
			if m.Kind == protocol.KindError {
				return fmt.Errorf("remote read failed: %s", m.Reason)
			}
		}
	}
}
