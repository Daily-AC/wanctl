package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"wanctl/internal/protocol"
)

// ReadRequest asks a device for a line range of one text file.
type ReadRequest struct {
	WorkspaceID string
	Target      string
	Path        string // absolute, or relative to WorkspaceID on the device
	Offset      int    // 1-based first line; 0 means line 1
	Limit       int    // max lines; 0 means protocol.DefaultReadLines
}

// EditRequest asks a device to replace text inside one file. It takes either a
// single Old/New pair or a batch of Edits, never both.
type EditRequest struct {
	WorkspaceID string
	Target      string
	Path        string // absolute, or relative to WorkspaceID on the device
	Old         string // non-empty, unless Edits is used instead
	New         string // may be empty, which deletes Old
	All         bool   // replace every occurrence instead of refusing on more than one
	ExpectedSHA string // optional: refuse unless the file still hashes to this
	// Edits is the batch form: several replacements, each matching the file as
	// it was before any of them ran, applied in one atomic rewrite or refused
	// together.
	Edits []protocol.FileEdit
}

// WriteRequest asks a device to create or completely replace one text file.
type WriteRequest struct {
	WorkspaceID string
	Target      string
	Path        string // absolute, or relative to WorkspaceID on the device; missing parent directories are created
	Content     string // the whole new text of the file, UTF-8
}

// WriteResult is what a device reports after a write.
type WriteResult struct {
	Created   bool // the file did not exist before
	SizeBytes int64
	SHA256    string
}

// ReadResult is what a device reports for a read.
type ReadResult struct {
	Content    string
	TotalLines int
	FirstLine  int
	LastLine   int
	SizeBytes  int64
	SHA256     string
	Truncated  bool
	// LongLine names a line too large to return whole, whose first 256 KiB came
	// back instead. Paging past it is the one continuation that cannot work.
	LongLine int
}

// EditResult is what a device reports for an applied edit.
type EditResult struct {
	Replaced  int
	SizeBytes int64
	SHA256    string
}

// UnsupportedError indicates a device agent predating the requested capability.
type UnsupportedError struct {
	Target  string
	Version string
	Kind    string
}

func (e *UnsupportedError) Error() string {
	agent := "device agent"
	if e.Version != "" {
		agent = "device agent " + e.Version
	}
	return fmt.Sprintf("%s does not support %s; run `wanctl update` on the device", agent, unsupportedWhat(e.Kind))
}

func unsupportedWhat(kind string) string {
	switch kind {
	case protocol.KindDesktop:
		return "desktop act"
	case kindOpenCU:
		return "OpenCU mode (agent v0.24.0 or later)"
	case protocol.KindWorkspace:
		return "workspaces"
	case protocol.KindFileWrite:
		return "write"
	default:
		return "read/edit"
	}
}

// ResultLostError indicates the connection ended after the request frame was sent.
type ResultLostError struct {
	Target string
	Kind   string
	Path   string
	Cause  error
}

func (e *ResultLostError) Unwrap() error { return e.Cause }

func (e *ResultLostError) Error() string {
	where := ""
	if e.Path != "" {
		where = " " + e.Path
	}
	because := ""
	if e.Cause != nil && !errors.Is(e.Cause, io.EOF) && !errors.Is(e.Cause, io.ErrUnexpectedEOF) {
		because = " (" + e.Cause.Error() + ")"
	}
	if e.Kind == protocol.KindFileRead {
		return fmt.Sprintf("result unknown: the connection dropped after the request was sent%s; nothing was changed by reading%s, so retry", because, where)
	}
	return fmt.Sprintf(
		"result unknown: the connection dropped after the request was sent%s; read the file and compare sha256 before retrying — the change to%s may or may not have been applied",
		because, where)
}

// ReadFile returns a line range of a file on the target device.
func (c *Client) ReadFile(ctx context.Context, req ReadRequest) (*ReadResult, error) {
	res, err := c.fileOp(ctx, req.Target, protocol.Message{
		WorkspaceID: req.WorkspaceID, Kind: protocol.KindFileRead,
		Path: req.Path, Offset: int64(req.Offset), Limit: req.Limit,
	})
	if err != nil {
		return nil, err
	}
	return &ReadResult{
		Content: res.Content, TotalLines: res.TotalLines, FirstLine: res.FirstLine, LastLine: res.LastLine,
		SizeBytes: res.SizeBytes, SHA256: res.SHA256, Truncated: res.Truncated, LongLine: res.LongLine,
	}, nil
}

// EditFile replaces text inside a file on the target device atomically.
func (c *Client) EditFile(ctx context.Context, req EditRequest) (*EditResult, error) {
	switch {
	case len(req.Edits) > 0 && (req.Old != "" || req.New != ""):
		return nil, errors.New("pass either 'old'/'new' or 'edits', not both")
	case len(req.Edits) == 0 && req.Old == "":
		return nil, errors.New("edit needs a non-empty 'old' string to find, or an 'edits' array")
	}
	res, err := c.fileOp(ctx, req.Target, protocol.Message{
		Kind: protocol.KindFileEdit, WorkspaceID: req.WorkspaceID, Path: req.Path,
		Old: req.Old, New: req.New, All: req.All, ExpectedSHA: req.ExpectedSHA, Edits: req.Edits,
	})
	if err != nil {
		return nil, err
	}
	return &EditResult{Replaced: res.Replaced, SizeBytes: res.SizeBytes, SHA256: res.SHA256}, nil
}

// WriteFile creates or replaces a UTF-8 text file on the target device.
func (c *Client) WriteFile(ctx context.Context, req WriteRequest) (*WriteResult, error) {
	res, err := c.fileOp(ctx, req.Target, protocol.Message{
		WorkspaceID: req.WorkspaceID, Kind: protocol.KindFileWrite, Path: req.Path, Content: req.Content,
	})
	if err != nil {
		return nil, err
	}
	return &WriteResult{Created: res.Created, SizeBytes: res.SizeBytes, SHA256: res.SHA256}, nil
}

func (c *Client) fileOp(ctx context.Context, target string, req protocol.Message) (*protocol.FileResult, error) {
	if req.WorkspaceID == "" && !strings.HasPrefix(req.Path, "/") && !hasWindowsDrive(req.Path) {
		return nil, fmt.Errorf("path %q must be absolute on the device (~ is not expanded)", req.Path)
	}
	var (
		res *protocol.FileResult
		err error
	)
	if req.WorkspaceID != "" && c.workspaceLink != nil {
		req.Kind, req.Action = protocol.KindWorkspace, req.Kind
		var reply protocol.Message
		reply, err = c.workspaceRoundTrip(ctx, WorkspaceRef{Target: target, ID: req.WorkspaceID}, req)
		if err == nil {
			res, err = fileReply(req, reply)
		} else {
			var lost *workspaceExchangeError
			if errors.As(err, &lost) {
				err = &ResultLostError{Kind: req.Action, Path: req.Path, Cause: err}
			}
		}
	} else {
		idempotent := req.Kind == protocol.KindFileRead
		if req.WorkspaceID != "" {
			req.Kind, req.Action = protocol.KindWorkspace, req.Kind
		}
		for attempt := range 2 {
			lease, e := c.acquire(ctx, target, false, attempt > 0)
			if e != nil {
				return nil, e
			}
			lease.armCancel(ctx)
			res, err = fileOpOver(lease.conn, req)
			if err == nil {
				lease.release(true)
				break
			}
			closeErr := lease.release(false)
			if lease.reused && attempt == 0 && ctx.Err() == nil {
				var lost *ResultLostError
				isLost := errors.As(err, &lost)
				if (idempotent && isRetryableStaleErr(err)) || (!isLost && isWriteUndelivered(err)) || isHTTPUpRefused(err) || isHTTPUpRefused(closeErr) {
					c.onStaleRetry(err, closeErr)
					continue
				}
			}
			break
		}
	}
	var lost *ResultLostError
	if errors.As(err, &lost) {
		lost.Target = target
	}
	var unsupported *UnsupportedError
	if errors.As(err, &unsupported) {
		unsupported.Target = target
		unsupported.Version = c.agentVersion(ctx, target)
	}
	return res, err
}

func fileOpOver(rw io.ReadWriter, req protocol.Message) (*protocol.FileResult, error) {
	if err := protocol.WriteMessage(rw, req); err != nil {
		return nil, err
	}
	reply, err := protocol.ReadMessage(rw)
	if err != nil {
		// Any failure after writing the request is an unknown outcome; only an
		// explicit "unknown request" reply proves the device did not run it.
		kind := req.Kind
		if kind == protocol.KindWorkspace {
			kind = req.Action
		}
		return nil, &ResultLostError{Kind: kind, Path: req.Path, Cause: err}
	}
	return fileReply(req, reply)
}

func fileReply(req, reply protocol.Message) (*protocol.FileResult, error) {
	switch reply.Kind {
	case protocol.KindFileResult:
		if reply.File == nil {
			return nil, errors.New("device returned an empty file result")
		}
		return reply.File, nil
	case protocol.KindReject:
		return nil, rejectError(reply)
	case protocol.KindError:
		if strings.HasPrefix(reply.Reason, "unknown request") {
			return nil, &UnsupportedError{Kind: req.Kind}
		}
		return nil, &FileOpError{Reason: reply.Reason, Result: reply.File}
	default:
		return nil, fmt.Errorf("unexpected device reply: %s", reply.Kind)
	}
}

// FileOpError is a device-side refusal of a read or edit, carrying structured metadata.
type FileOpError struct {
	Reason string
	Result *protocol.FileResult
}

func (e *FileOpError) Error() string { return e.Reason }

func (c *Client) agentVersion(ctx context.Context, target string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), versionLookupTimeout)
	defer cancel()
	st, err := c.Status(ctx, target)
	if err != nil {
		return ""
	}
	return st.Version
}

const versionLookupTimeout = 5 * time.Second

func hasWindowsDrive(p string) bool {
	if len(p) < 3 || p[1] != ':' || (p[2] != '\\' && p[2] != '/') {
		return false
	}
	c := p[0]
	return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}
