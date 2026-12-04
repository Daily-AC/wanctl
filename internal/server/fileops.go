package server

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"wanctl/internal/protocol"
)

// File read, edit, and write handlers execute natively in Go without a shell,
// sharing os.Root-confined helpers with file_get/file_put.

const (
	sniffLen     = 8 << 10
	maxReadLines = 1 << 20 // prevents last-line overflow near MaxInt
)

var errNotText = errors.New("not a UTF-8 text file")

// HandleFileRead returns a line range of a regular file beneath policyRoot.
func HandleFileRead(conn *tls.Conn, m protocol.Message, policyRoot string) {
	handleFileRead(conn, m, policyRoot)
}

func notTextReason(path, instead string) string {
	return fmt.Sprintf("%q is not a UTF-8 text file; %s", path, instead)
}

func handleFileRead(conn io.ReadWriter, m protocol.Message, policyRoot string) {
	f, err := openPolicyFile(policyRoot, m.Path)
	if err != nil {
		writeFileError(conn, err.Error(), nil)
		return
	}
	defer f.Close()

	res, err := readLineRange(f, int(m.Offset), m.Limit)
	if errors.Is(err, errNotText) {
		writeFileError(conn, notTextReason(m.Path, "download it with pull, or process it on the device with exec"), nil)
		return
	}
	if err != nil {
		writeFileError(conn, err.Error(), nil)
		return
	}
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindFileResult, Path: m.Path, File: res})
}

// readLineRange streams r once, hashing and counting lines while collecting [offset, offset+limit-1].
func readLineRange(r io.Reader, offset, limit int) (*protocol.FileResult, error) {
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 {
		limit = protocol.DefaultReadLines
	}
	if limit > maxReadLines {
		limit = maxReadLines
	}
	to := offset + limit - 1
	if to < offset {
		to = math.MaxInt
	}
	c := &lineCollector{from: offset, to: to, line: 1}

	sum := sha256.New()
	var (
		size     int64
		sniff    []byte
		lastByte byte
	)
	buf := make([]byte, fileChunk)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			sum.Write(chunk)
			size += int64(n)
			if len(sniff) < sniffLen {
				sniff = append(sniff, chunk[:min(n, sniffLen-len(sniff))]...)
			}
			lastByte = chunk[n-1]
			c.feed(chunk)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	c.finish()
	if !isText(sniff, size) {
		return nil, errNotText
	}
	content := c.out.String()
	if !utf8.ValidString(content) {
		return nil, errNotText
	}
	total := c.line - 1
	if size > 0 && lastByte != '\n' {
		total++
	}
	return &protocol.FileResult{
		Content: content, TotalLines: total, FirstLine: c.first, LastLine: c.last,
		Truncated: c.truncated, LongLine: c.longLine, SizeBytes: size, SHA256: hex.EncodeToString(sum.Sum(nil)),
	}, nil
}

// lineCollector buffers whole lines within protocol.MaxReadBytes (or a rune-safe
// prefix if a single line alone exceeds the cap, recording it in longLine).
type lineCollector struct {
	from, to    int
	line        int
	first, last int
	truncated   bool
	done        bool
	longLine    int
	out         strings.Builder
	pending     []byte
	pendingLen  int
}

func (c *lineCollector) feed(chunk []byte) {
	for len(chunk) > 0 {
		piece := chunk
		nl := bytes.IndexByte(chunk, '\n')
		if nl >= 0 {
			piece = chunk[:nl+1]
		}
		if !c.done && c.line >= c.from && c.line <= c.to {
			c.buffer(piece)
			if nl >= 0 {
				c.commitLine()
			}
		}
		if nl < 0 {
			return
		}
		chunk = chunk[nl+1:]
		c.line++
	}
}

func (c *lineCollector) buffer(piece []byte) {
	if room := protocol.MaxReadBytes - len(c.pending); room > 0 {
		c.pending = append(c.pending, piece[:min(len(piece), room)]...)
	}
	c.pendingLen += len(piece)
}

func (c *lineCollector) finish() {
	if !c.done && c.pendingLen > 0 {
		c.commitLine()
	}
}

func (c *lineCollector) commitLine() {
	switch room := protocol.MaxReadBytes - c.out.Len(); {
	case c.pendingLen <= room:
		c.out.Write(c.pending)
		if c.first == 0 {
			c.first = c.line
		}
		c.last = c.line
	case c.out.Len() == 0:
		c.out.Write(trimCutRune(c.pending))
		c.first, c.last, c.longLine = c.line, c.line, c.line
		c.truncated, c.done = true, true
	default:
		c.truncated, c.done = true, true
	}
	c.pending, c.pendingLen = c.pending[:0], 0
}

// trimCutRune drops up to 3 trailing bytes split from a multi-byte UTF-8 rune.
func trimCutRune(b []byte) []byte {
	for range 3 {
		if len(b) == 0 || utf8.Valid(b) {
			break
		}
		b = b[:len(b)-1]
	}
	return b
}

func isText(sniff []byte, size int64) bool {
	if bytes.IndexByte(sniff, 0) >= 0 {
		return false
	}
	if int64(len(sniff)) < size {
		sniff = trimCutRune(sniff)
	}
	return utf8.Valid(sniff)
}

// HandleFileEdit replaces text in a regular file beneath policyRoot atomically.
func HandleFileEdit(conn *tls.Conn, m protocol.Message, policyRoot string) {
	handleFileEdit(conn, m, policyRoot, protocol.MaxEditBytes)
}

func handleFileEdit(conn io.ReadWriter, m protocol.Message, policyRoot string, maxSize int64) {
	switch {
	case len(m.Edits) > 0 && (m.Old != "" || m.New != ""):
		writeFileError(conn, "pass either 'old'/'new' or 'edits', not both; nothing was written", nil)
		return
	case len(m.Edits) > protocol.MaxBatchEdits:
		writeFileError(conn, fmt.Sprintf(
			"'edits' has %d entries, over the %d-entry limit; nothing was written. Send them in smaller batches",
			len(m.Edits), protocol.MaxBatchEdits), nil)
		return
	case len(m.Edits) > 0 && m.All:
		writeFileError(conn, "'all' applies only to the single 'old'/'new' form; every entry of 'edits' must match exactly once. Nothing was written", nil)
		return
	case len(m.Edits) == 0 && m.Old == "":
		writeFileError(conn, "edit needs a non-empty 'old' string to find, or an 'edits' array", nil)
		return
	}
	f, err := openPolicyFile(policyRoot, m.Path)
	if err != nil {
		writeFileError(conn, err.Error(), nil)
		return
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		writeFileError(conn, err.Error(), nil)
		return
	}
	original, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	f.Close()
	if err != nil {
		writeFileError(conn, err.Error(), nil)
		return
	}
	if int64(len(original)) > maxSize {
		writeFileError(conn, fmt.Sprintf(
			"%q is over the %d-byte edit limit; patch it with exec on the device, or replace the whole file with push",
			m.Path, maxSize), nil)
		return
	}
	if !isText(original[:min(len(original), sniffLen)], int64(len(original))) {
		writeFileError(conn, notTextReason(m.Path, "patch it with exec on the device, or replace the whole file with push"), nil)
		return
	}

	current := sha256Hex(original)
	curRes := &protocol.FileResult{SHA256: current, SizeBytes: int64(len(original))}
	if m.ExpectedSHA != "" && !strings.EqualFold(m.ExpectedSHA, current) {
		writeFileError(conn, fmt.Sprintf(
			"%q changed since it was read: expected sha256 %s, found %s. Nothing was written; read the file again and redo the edit against its current text",
			m.Path, m.ExpectedSHA, current), curRes)
		return
	}

	text := string(original)
	if len(m.Edits) > 0 {
		updated, err := applyEdits(text, m.Path, m.Edits, maxSize)
		if err != nil {
			writeFileError(conn, err.Error(), curRes)
			return
		}
		commitEdit(conn, m.Path, policyRoot, info.Mode().Perm(), updated, len(m.Edits), len(m.Edits))
		return
	}
	count := strings.Count(text, m.Old)
	switch {
	case count == 0:
		writeFileError(conn, fmt.Sprintf("old string not found in %q; nothing was written", m.Path), curRes)
		return
	case count > 1 && !m.All:
		curRes.Occurrences = count
		writeFileError(conn, fmt.Sprintf(
			"old string occurs %d times in %q; nothing was written. Include enough surrounding text to match exactly once, or pass all=true to replace every occurrence",
			count, m.Path), curRes)
		return
	}

	replaced := 1
	if m.All {
		replaced = count
	}
	// Check projected size before allocating the replacement output.
	projected := int64(len(text)) + int64(replaced)*(int64(len(m.New))-int64(len(m.Old)))
	if projected > maxSize {
		curRes.Occurrences = count
		writeFileError(conn, fmt.Sprintf(
			"that edit would grow %q to %d bytes, over the %d-byte edit limit; nothing was written",
			m.Path, projected, maxSize), curRes)
		return
	}
	commitEdit(conn, m.Path, policyRoot, info.Mode().Perm(), strings.Replace(text, m.Old, m.New, replaced), replaced, count)
}

func commitEdit(conn io.ReadWriter, path, policyRoot string, perm os.FileMode, updated string, replaced, occurrences int) {
	commitFile(conn, policyRoot, path, perm, false, updated, protocol.FileResult{
		Replaced: replaced, Occurrences: occurrences,
	})
}

func commitFile(conn io.ReadWriter, policyRoot, path string, perm os.FileMode, mkdirParents bool, content string, res protocol.FileResult) {
	upload, err := newPendingUploadIn(policyRoot, path, perm, mkdirParents)
	if err != nil {
		writeFileError(conn, err.Error(), nil)
		return
	}
	defer upload.abort()
	raw := []byte(content)
	if _, err := upload.file.Write(raw); err != nil {
		writeFileError(conn, err.Error(), nil)
		return
	}
	if err := upload.commit(); err != nil {
		writeFileError(conn, err.Error(), nil)
		return
	}
	res.SizeBytes, res.SHA256 = int64(len(raw)), sha256Hex(raw)
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindFileResult, Path: path, File: &res})
}

func writeFileError(conn io.ReadWriter, reason string, res *protocol.FileResult) {
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: reason, File: res})
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// HandleFileWrite creates or replaces a UTF-8 text file beneath policyRoot, creating missing parents.
func HandleFileWrite(conn *tls.Conn, m protocol.Message, policyRoot string) {
	handleFileWrite(conn, m, policyRoot, protocol.MaxEditBytes)
}

func handleFileWrite(conn io.ReadWriter, m protocol.Message, policyRoot string, maxSize int64) {
	if int64(len(m.Content)) > maxSize {
		writeFileError(conn, fmt.Sprintf(
			"content is %d bytes, over the %d-byte write limit; nothing was written. Upload a file that size with push, or split it",
			len(m.Content), maxSize), nil)
		return
	}
	if !utf8.ValidString(m.Content) || strings.IndexByte(m.Content, 0) >= 0 {
		writeFileError(conn, notTextReason(m.Path,
			"write takes UTF-8 text only; move bytes with push_blob (MCP) or push (CLI)"), nil)
		return
	}
	// Preserve existing file mode (e.g. 0755 scripts); new files default to 0644.
	perm := os.FileMode(0o644)
	created := true
	if f, err := openPolicyFile(policyRoot, m.Path); err == nil {
		if info, serr := f.Stat(); serr == nil {
			perm, created = info.Mode().Perm(), false
		}
		f.Close()
	} else if !errors.Is(err, fs.ErrNotExist) {
		writeFileError(conn, err.Error(), nil)
		return
	}
	commitFile(conn, policyRoot, m.Path, perm, true, m.Content, protocol.FileResult{Created: created})
}

type span struct {
	index    int
	from, to int
	replace  string
}

// applyEdits validates all edits against the original text and applies them atomically.
func applyEdits(text, path string, edits []protocol.FileEdit, maxSize int64) (string, error) {
	spans := make([]span, 0, len(edits))
	for i, e := range edits {
		if e.Old == "" {
			return "", fmt.Errorf("edits[%d]: 'old' must not be empty; nothing was written", i)
		}
		count := strings.Count(text, e.Old)
		switch count {
		case 0:
			return "", fmt.Errorf("edits[%d]: old string not found in %q; nothing was written", i, path)
		case 1:
		default:
			return "", fmt.Errorf(
				"edits[%d]: old string occurs %d times in %q; nothing was written. Include enough surrounding text to match exactly once — every entry of 'edits' must match once, and 'all' applies only to the single old/new form",
				i, count, path)
		}
		at := strings.Index(text, e.Old)
		spans = append(spans, span{index: i, from: at, to: at + len(e.Old), replace: e.New})
	}

	ordered := append([]span(nil), spans...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].from < ordered[j].from })
	for i := 1; i < len(ordered); i++ {
		if ordered[i].from < ordered[i-1].to {
			a, b := ordered[i-1].index, ordered[i].index
			if a > b {
				a, b = b, a
			}
			return "", fmt.Errorf("edits[%d] overlaps edits[%d] in %q; nothing was written. Merge them into one entry",
				b, a, path)
		}
	}

	projected := int64(len(text))
	for _, s := range spans {
		projected += int64(len(s.replace)) - int64(s.to-s.from)
	}
	if projected > maxSize {
		return "", fmt.Errorf(
			"those edits would grow %q to %d bytes, over the %d-byte edit limit; nothing was written",
			path, projected, maxSize)
	}

	var sb strings.Builder
	sb.Grow(int(projected))
	at := 0
	for _, s := range ordered {
		sb.WriteString(text[at:s.from])
		sb.WriteString(s.replace)
		at = s.to
	}
	sb.WriteString(text[at:])
	return sb.String(), nil
}
