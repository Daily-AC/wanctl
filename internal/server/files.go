package server

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"wanctl/internal/apppaths"
	"wanctl/internal/filecodec"
	"wanctl/internal/protocol"
)

const fileChunk = 64 << 10

// HandleFilePut receives an uploaded file and writes it beneath policyRoot.
func HandleFilePut(conn *tls.Conn, m protocol.Message, policyRoot string) {
	handleFilePut(conn, m, policyRoot, protocol.MaxFileSize)
}

func handleFilePut(conn io.ReadWriter, m protocol.Message, policyRoot string, maxSize int64) {
	fail := func(reason string) {
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: reason})
	}
	if m.Size < 0 {
		fail("upload size must not be negative")
		return
	}
	if m.Size > maxSize {
		fail(fmt.Sprintf("upload size %d exceeds limit %d", m.Size, maxSize))
		return
	}
	upload, err := newPendingUpload(policyRoot, m.Path, os.FileMode(m.Mode).Perm())
	if err != nil {
		fail(err.Error())
		return
	}
	defer upload.abort()
	if m.Size > 0 && slices.Contains(m.Accept, filecodec.EncodingZstd) {
		handleFilePutZstd(conn, m, upload, fail)
		return
	}
	if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK}); err != nil {
		return
	}
	var written int64
	for {
		t, payload, err := protocol.ReadFrame(conn)
		if err != nil {
			return
		}
		switch t {
		case protocol.FrameData:
			if int64(len(payload)) > m.Size-written || int64(len(payload)) > maxSize-written {
				fail("upload exceeds declared size or server limit")
				return
			}
			n, werr := upload.file.Write(payload)
			if werr != nil {
				fail(werr.Error())
				return
			}
			if n != len(payload) {
				fail(io.ErrShortWrite.Error())
				return
			}
			written += int64(len(payload))
		case protocol.FrameJSON:
			control, err := protocol.DecodeMessage(payload)
			if err != nil || control.Kind != protocol.KindEOF {
				fail("expected upload EOF control frame")
				return
			}
			if written != m.Size {
				fail(fmt.Sprintf("upload size mismatch: got %d, want %d", written, m.Size))
				return
			}
			if err := upload.commit(); err != nil {
				fail(err.Error())
				return
			}
			protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK, Size: written})
			return
		default:
			fail("unexpected frame during upload")
			return
		}
	}
}

type zstdPutResult struct {
	written int64
	err     error
}

func handleFilePutZstd(conn io.ReadWriter, m protocol.Message, upload *pendingUpload, fail func(string)) {
	if err := protocol.WriteMessage(conn, protocol.Message{
		Kind:     protocol.KindOK,
		Encoding: filecodec.EncodingZstd,
	}); err != nil {
		return
	}
	pr, pw := io.Pipe()
	resCh := make(chan zstdPutResult, 1)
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
			resCh <- zstdPutResult{err: err}
			return
		}
		defer dec.Close()
		n, err := io.Copy(upload.file, io.LimitReader(dec, m.Size+1))
		if err != nil {
			resCh <- zstdPutResult{written: n, err: err}
			return
		}
		if n > m.Size {
			resCh <- zstdPutResult{written: n, err: errors.New("upload exceeds declared size or server limit")}
			return
		}
		if n != m.Size {
			resCh <- zstdPutResult{written: n, err: fmt.Errorf("upload size mismatch: got %d, want %d", n, m.Size)}
			return
		}
		var extra [1]byte
		extraN, eofErr := dec.Read(extra[:])
		if extraN > 0 {
			resCh <- zstdPutResult{written: n + int64(extraN), err: errors.New("upload exceeds declared size or server limit")}
			return
		}
		if eofErr != io.EOF {
			if eofErr == nil {
				eofErr = errors.New("unexpected trailing data in zstd stream")
			}
			resCh <- zstdPutResult{written: n, err: eofErr}
			return
		}
		var tail [1]byte
		if tn, terr := pr.Read(tail[:]); tn > 0 || (terr != nil && terr != io.EOF) {
			if tn > 0 {
				resCh <- zstdPutResult{written: n, err: errors.New("trailing bytes after zstd stream")}
				return
			}
			resCh <- zstdPutResult{written: n, err: terr}
			return
		}
		resCh <- zstdPutResult{written: n}
	}()

	for {
		t, payload, err := protocol.ReadFrame(conn)
		if err != nil {
			return
		}
		switch t {
		case protocol.FrameData:
			if _, werr := pw.Write(payload); werr != nil {
				_ = pw.CloseWithError(werr)
				res := <-resCh
				joined = true
				if res.err != nil {
					fail(res.err.Error())
				} else {
					fail(werr.Error())
				}
				return
			}
		case protocol.FrameJSON:
			control, err := protocol.DecodeMessage(payload)
			if err != nil || control.Kind != protocol.KindEOF {
				_ = pw.CloseWithError(errors.New("expected upload EOF control frame"))
				<-resCh
				joined = true
				fail("expected upload EOF control frame")
				return
			}
			_ = pw.Close()
			res := <-resCh
			joined = true
			if res.err != nil {
				fail(res.err.Error())
				return
			}
			if res.written != m.Size {
				fail(fmt.Sprintf("upload size mismatch: got %d, want %d", res.written, m.Size))
				return
			}
			if err := upload.commit(); err != nil {
				fail(err.Error())
				return
			}
			protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK, Size: res.written})
			return
		default:
			_ = pw.CloseWithError(errors.New("unexpected frame during upload"))
			<-resCh
			joined = true
			fail("unexpected frame during upload")
			return
		}
	}
}

type pendingUpload struct {
	dir        *os.Root
	file       *os.File
	tempName   string
	targetName string
}

func openRootedParent(guard protected, policyRoot, path string, mkdirParents bool) (*os.Root, string, error) {
	rootPath, name, err := guard.rootedName(policyRoot, path)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	if mkdirParents {
		if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return nil, "", err
		}
	}
	parent, err := root.OpenRoot(filepath.Dir(name))
	if err != nil {
		return nil, "", err
	}
	return parent, filepath.Base(name), nil
}

func checkRegularInfo(info os.FileInfo, path string) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symbolic link %q", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing non-regular file %q", path)
	}
	return nil
}

func newPendingUpload(policyRoot, path string, perm os.FileMode) (*pendingUpload, error) {
	return newPendingUploadIn(policyRoot, path, perm, false)
}

func newPendingUploadIn(policyRoot, path string, perm os.FileMode, mkdirParents bool) (*pendingUpload, error) {
	guard := loadProtected()
	parent, targetName, err := openRootedParent(guard, policyRoot, path, mkdirParents)
	if err != nil {
		return nil, err
	}
	existing, err := parent.Lstat(targetName)
	if err == nil {
		if err := checkRegularInfo(existing, path); err != nil {
			parent.Close()
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		parent.Close()
		return nil, err
	} else {
		existing = nil
	}
	if err := guard.checkOpened(parent, existing, path); err != nil {
		parent.Close()
		return nil, err
	}
	if perm == 0 {
		perm = 0o644
	}
	for range 100 {
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			parent.Close()
			return nil, err
		}
		tempName := ".wanctl-upload-" + hex.EncodeToString(random[:])
		f, err := parent.OpenFile(tempName, secureOpenFlags|os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			parent.Close()
			return nil, err
		}
		if err := f.Chmod(perm); err != nil {
			f.Close()
			parent.Remove(tempName)
			parent.Close()
			return nil, err
		}
		return &pendingUpload{dir: parent, file: f, tempName: tempName, targetName: targetName}, nil
	}
	parent.Close()
	return nil, fmt.Errorf("could not allocate upload temporary file")
}

func (u *pendingUpload) commit() error {
	if err := u.file.Sync(); err != nil {
		return err
	}
	if err := u.file.Close(); err != nil {
		return err
	}
	u.file = nil
	if err := u.dir.Rename(u.tempName, u.targetName); err != nil {
		return err
	}
	u.tempName = ""
	return nil
}

func (u *pendingUpload) abort() {
	if u.file != nil {
		u.file.Close()
		u.file = nil
	}
	if u.tempName != "" {
		u.dir.Remove(u.tempName)
		u.tempName = ""
	}
	if u.dir != nil {
		u.dir.Close()
		u.dir = nil
	}
}

// HandleFileGet streams a regular file beneath policyRoot to the controller.
func HandleFileGet(conn *tls.Conn, m protocol.Message, policyRoot string) {
	handleFileGet(conn, m, policyRoot)
}

func handleFileGet(conn io.ReadWriter, m protocol.Message, policyRoot string) {
	f, err := openPolicyFile(policyRoot, m.Path)
	if err != nil {
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: err.Error()})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: err.Error()})
		return
	}
	size := info.Size()
	mode := uint32(info.Mode().Perm())
	buf := make([]byte, fileChunk)

	if slices.Contains(m.Accept, filecodec.EncodingZstd) && size >= filecodec.MinProbeBytes && filecodec.ShouldTryExtension(m.Path) {
		n, rerr := io.ReadFull(f, buf)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: rerr.Error()})
			return
		}
		firstChunk := buf[:n]
		eof := rerr == io.EOF || rerr == io.ErrUnexpectedEOF
		if filecodec.IsCompressibleSample(firstChunk) {
			if err := protocol.WriteMessage(conn, protocol.Message{
				Kind: protocol.KindFileMeta, Size: size, Mode: mode, Encoding: filecodec.EncodingZstd,
			}); err != nil {
				return
			}
			fw := newFrameDataWriter(conn)
			enc, err := filecodec.NewEncoder(fw)
			if err != nil {
				return
			}
			if len(firstChunk) > 0 {
				if _, err := enc.Write(firstChunk); err != nil {
					_ = enc.Close()
					return
				}
			}
			if !eof {
				for {
					nr, rerr := f.Read(buf)
					if nr > 0 {
						if _, err := enc.Write(buf[:nr]); err != nil {
							_ = enc.Close()
							return
						}
					}
					if rerr == io.EOF {
						break
					}
					if rerr != nil {
						_ = enc.Close()
						protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindError, Reason: rerr.Error()})
						return
					}
				}
			}
			if err := enc.Close(); err != nil {
				return
			}
			if err := fw.Flush(); err != nil {
				return
			}
			protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF})
			return
		}
		if err := protocol.WriteMessage(conn, protocol.Message{
			Kind: protocol.KindFileMeta, Size: size, Mode: mode,
		}); err != nil {
			return
		}
		if len(firstChunk) > 0 {
			if err := protocol.WriteFrame(conn, protocol.FrameData, firstChunk); err != nil {
				return
			}
		}
		if !eof {
			for {
				nr, rerr := f.Read(buf)
				if nr > 0 {
					if err := protocol.WriteFrame(conn, protocol.FrameData, buf[:nr]); err != nil {
						return
					}
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					return
				}
			}
		}
		protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF})
		return
	}

	if err := protocol.WriteMessage(conn, protocol.Message{
		Kind: protocol.KindFileMeta, Size: size, Mode: mode,
	}); err != nil {
		return
	}
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			if err := protocol.WriteFrame(conn, protocol.FrameData, buf[:n]); err != nil {
				return
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return
		}
	}
	protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindEOF})
}

type frameDataWriter struct {
	conn io.Writer
	buf  []byte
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
	w.buf = w.buf[:0]
	return err
}

// openPolicyFile binds the policy decision to an os.Root-confined open so a
// concurrent symlink swap cannot escape policyRoot.
func openPolicyFile(policyRoot, path string) (*os.File, error) {
	guard := loadProtected()
	parent, base, err := openRootedParent(guard, policyRoot, path, false)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	info, err := parent.Lstat(base)
	if err != nil {
		return nil, err
	}
	if err := checkRegularInfo(info, path); err != nil {
		return nil, err
	}
	f, err := parent.OpenFile(base, secureOpenFlags|os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("refusing non-regular file %q", path)
	}
	if err := guard.checkOpened(parent, info, path); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

const (
	reasonConfigDir = "wanctl's own config dir (identity, trust, policy)"
	reasonBinary    = "the running wanctl binary"
)

// protected identifies wanctl's config tree and running binary by os.SameFile
// (with case-folded path fallback) so alternate path spellings cannot bypass it (SEC-D1-01).
type protected struct {
	configDir  os.FileInfo
	configPath string
	configSub  []os.FileInfo
	configFile []os.FileInfo
	binary     os.FileInfo
	binaryPath string
}

func loadProtected() protected {
	var p protected
	if dir, err := apppaths.ConfigDir(); err == nil && dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			p.configDir, p.configPath = info, longestRealPrefix(dir)
			_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || path == dir {
					return nil
				}
				info, err := os.Stat(path)
				if err != nil {
					return nil
				}
				if d.IsDir() {
					p.configSub = append(p.configSub, info)
				} else if !info.IsDir() {
					p.configFile = append(p.configFile, info)
				}
				return nil
			})
		}
	}
	if self, err := os.Executable(); err == nil {
		if info, err := os.Stat(self); err == nil {
			p.binary, p.binaryPath = info, longestRealPrefix(self)
		}
	}
	return p
}

func protectedTarget(target string) string { return loadProtected().target(target) }

func (p protected) target(target string) string {
	resolved := longestRealPrefix(target)
	for dir := resolved; ; {
		if info, err := os.Stat(dir); err == nil {
			if p.inConfig(info) {
				return reasonConfigDir
			}
			if dir == resolved && p.binary != nil && os.SameFile(info, p.binary) {
				return reasonBinary
			}
		}
		up := filepath.Dir(dir)
		if up == dir {
			break
		}
		dir = up
	}
	if p.configPath != "" && pathWithinOn(runtime.GOOS, resolved, p.configPath) {
		return reasonConfigDir
	}
	if p.binaryPath != "" && foldPath(runtime.GOOS, resolved) == foldPath(runtime.GOOS, p.binaryPath) {
		return reasonBinary
	}
	return ""
}

// checkOpened re-verifies the opened directory handle and file against both the
// pre-open snapshot and a fresh loadProtected() to close TOCTOU gaps.
func (p protected) checkOpened(dir *os.Root, file os.FileInfo, path string) error {
	now := loadProtected()
	var opened os.FileInfo
	if p.configDir != nil || now.configDir != nil {
		info, err := dir.Stat(".")
		if err != nil {
			return err
		}
		opened = info
	}
	for _, q := range []protected{p, now} {
		if reason := q.refuses(opened, file); reason != "" {
			return fmt.Errorf("refusing %s: %q", reason, path)
		}
	}
	return nil
}

func (p protected) refuses(dir, file os.FileInfo) string {
	if dir != nil && p.inConfig(dir) {
		return reasonConfigDir
	}
	if file == nil {
		return ""
	}
	if p.binary != nil && os.SameFile(file, p.binary) {
		return reasonBinary
	}
	for _, f := range p.configFile {
		if os.SameFile(file, f) {
			return reasonConfigDir
		}
	}
	return ""
}

func (p protected) inConfig(info os.FileInfo) bool {
	if p.configDir == nil {
		return false
	}
	if os.SameFile(info, p.configDir) {
		return true
	}
	for _, sub := range p.configSub {
		if os.SameFile(info, sub) {
			return true
		}
	}
	return false
}

func pathWithin(target, dir string) bool { return pathWithinOn(runtime.GOOS, target, dir) }

func pathWithinOn(goos, target, dir string) bool {
	sep := "/"
	if goos == "windows" {
		sep = `\`
	}
	target, dir = foldPath(goos, target), foldPath(goos, dir)
	return target == dir || strings.HasPrefix(target, strings.TrimSuffix(dir, sep)+sep)
}

func foldPath(goos, p string) string {
	if goos == "windows" || goos == "darwin" || goos == "ios" {
		return strings.ToLower(p)
	}
	return p
}

func longestRealPrefix(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir := filepath.Dir(p)
	if dir == p {
		return p
	}
	return filepath.Join(longestRealPrefix(dir), filepath.Base(p))
}

func rootedName(policyRoot, path string) (string, string, error) {
	return loadProtected().rootedName(policyRoot, path)
}

func (p protected) rootedName(policyRoot, path string) (string, string, error) {
	target, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	// Refuse wanctl's config dir and running binary even under bypass/global policy (SEC-D1-01).
	if reason := p.target(target); reason != "" {
		return "", "", fmt.Errorf("refusing %s: %q", reason, path)
	}
	rootPath := policyRoot
	if rootPath == "" {
		rootPath = unconstrainedRoot(target)
	} else if rootPath, err = filepath.Abs(rootPath); err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(rootPath, target)
	if err != nil {
		return "", "", err
	}
	if rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q is outside policy root %q", path, policyRoot)
	}
	return rootPath, rel, nil
}

// unconstrainedRoot binds an unconstrained open to the volume root, except on
// Android where traverse-only ancestors (/data, /data/local) forbid openat from "/".
func unconstrainedRoot(target string) string { return unconstrainedRootFor(runtime.GOOS, target) }

func unconstrainedRootFor(goos, target string) string {
	if goos == "android" {
		return filepath.Dir(target)
	}
	return filepath.VolumeName(target) + string(filepath.Separator)
}
