package server

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// SpillWriter streams output through to w and, past threshold, saves up to
// MaxSpillBytes into a temporary file on the device (abandoned on first write error).
type SpillWriter struct {
	w         io.Writer
	threshold int64
	total     int64
	kept      int64
	held      []byte
	file      *os.File
	path      string
	failed    bool
	full      bool
}

const (
	spillPrefix    = "wanctl-exec-"
	SpillRetention = time.Hour
	MaxSpillBytes  = 8 << 20
	MaxSpillFiles  = 32
)

// NewSpill wraps w; threshold <= 0 disables spilling.
func NewSpill(w io.Writer, threshold int64) *SpillWriter {
	return &SpillWriter{w: w, threshold: threshold}
}

func (s *SpillWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if s.threshold <= 0 {
		return n, err
	}
	s.total += int64(len(p))
	switch {
	case s.failed || s.full:
	case s.file != nil:
		s.append(p)
	case s.total > s.threshold:
		s.open()
		if s.file != nil {
			s.append(s.held)
			s.append(p)
		}
		s.held = nil
	default:
		s.held = append(s.held, p...)
	}
	return n, err
}

func (s *SpillWriter) append(p []byte) {
	if room := int64(MaxSpillBytes) - s.kept; int64(len(p)) > room {
		p = p[:max(room, 0)]
		s.full = true
	}
	if len(p) == 0 {
		return
	}
	n, err := s.file.Write(p)
	s.kept += int64(n)
	if err != nil {
		s.abandon()
	}
}

func (s *SpillWriter) abandon() {
	s.failed = true
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	if s.path != "" {
		os.Remove(s.path)
		s.path = ""
	}
	s.held, s.kept = nil, 0
}

func (s *SpillWriter) open() {
	SweepSpills()
	var random [6]byte
	if _, err := rand.Read(random[:]); err != nil {
		s.failed = true
		return
	}
	path := filepath.Join(os.TempDir(), spillPrefix+hex.EncodeToString(random[:])+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		s.failed = true
		return
	}
	s.file, s.path = f, path
}

// Close closes any spill file and reports path ("" on failure/no spill), total bytes, and kept bytes.
func (s *SpillWriter) Close() (path string, total, kept int64) {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	s.held = nil
	if s.failed {
		return "", s.total, 0
	}
	return s.path, s.total, s.kept
}

// SweepSpills evicts expired or surplus spill files (oldest first).
func SweepSpills() { sweepSpills(os.TempDir(), time.Now()) }

func sweepSpills(dir string, now time.Time) {
	matches, err := filepath.Glob(filepath.Join(dir, spillPrefix+"*.log"))
	if err != nil {
		return
	}
	type spillFile struct {
		path string
		mod  time.Time
	}
	var live []spillFile
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > SpillRetention {
			os.Remove(m)
			continue
		}
		live = append(live, spillFile{path: m, mod: info.ModTime()})
	}
	if len(live) < MaxSpillFiles {
		return
	}
	// One is about to be created, so make room for it as well as trimming to
	// the cap: the count after this call is what the cap is about.
	sort.Slice(live, func(i, j int) bool { return live[i].mod.Before(live[j].mod) })
	for i := 0; i <= len(live)-MaxSpillFiles; i++ {
		os.Remove(live[i].path)
	}
}
