package elevate

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Fixed search paths avoid PATH hijacking and unexecutable app-private binaries (ADR 0003).
var suSearchPath = []string{
	"/system/bin/su",
	"/system/xbin/su",
	"/sbin/su",
	"/su/bin/su",
	"/debug_ramdisk/su", // Magisk on Android 12+
	"/magisk/.core/bin/su",
}

const SuProbeTimeout = 20 * time.Second

// Su runs commands as root via a su binary.
type Su struct {
	searchPath []string
	stat       func(string) (os.FileInfo, error)
	shell      string
	path       string

	mu   sync.Mutex
	form suForm // learned by Probe, reused by Run
}

type suForm int

const (
	suFormUnknown suForm = iota
	suFormDashC          // su -c CMD          (Magisk, KernelSU, APatch)
	suFormUserSh         // su root sh -c CMD  (AOSP)
)

func NewSu() *Su {
	return &Su{searchPath: suSearchPath, stat: os.Stat, shell: "/system/bin/sh"}
}

func (s *Su) Kind() Kind { return KindSu }

func (s *Su) find() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" {
		return s.path
	}
	stat := s.stat
	if stat == nil {
		stat = os.Stat
	}
	search := s.searchPath
	if search == nil {
		search = suSearchPath
	}
	for _, p := range search {
		if fi, err := stat(p); err == nil && !fi.IsDir() {
			s.path = p
			return p
		}
	}
	return ""
}

func (s *Su) Probe(ctx context.Context) Status {
	path := s.find()
	if path == "" {
		return Status{Available: false, Reason: "no su binary found; the device does not appear to be rooted"}
	}
	ctx, cancel := context.WithTimeout(ctx, SuProbeTimeout)
	defer cancel()

	var last string
	for _, form := range []suForm{suFormDashC, suFormUserSh} {
		var buf bytes.Buffer
		code, err := s.runForm(ctx, form, "id", "", &buf)
		out := firstLine(strings.TrimSpace(buf.String()))
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			return Status{Available: false, Reason: fmt.Sprintf(
				"su did not answer within %s; the root manager is probably waiting for "+
					"someone to grant wanctl access on the device", SuProbeTimeout)}
		case err != nil:
			last = fmt.Sprintf("%s failed: %v", path, err)
			continue
		case code != 0:
			if out == "" {
				out = fmt.Sprintf("exit %d", code)
			}
			last = "su refused: " + out
			continue
		case !strings.Contains(out, "uid=0"):
			last = "su succeeded but did not yield root: " + out
			continue
		}
		s.mu.Lock()
		s.form = form
		s.mu.Unlock()
		return Status{Available: true, Detail: out}
	}
	if last == "" {
		last = "su did not yield root in any known invocation form"
	}
	return Status{Available: false, Reason: last}
}

func (s *Su) currentForm() suForm {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.form
}

func (s *Su) buildCmd(ctx context.Context, form suForm, shellUser bool, command, cwd string) (*exec.Cmd, error) {
	path := s.find()
	if path == "" {
		return nil, fmt.Errorf("no su binary found")
	}
	shell := s.shell
	if shell == "" {
		shell = "/system/bin/sh"
	}
	user := "root"
	if shellUser {
		user = "shell"
	}
	var argv []string
	switch {
	case form == suFormUserSh:
		argv = []string{user, shell, "-c", command}
	case shellUser:
		argv = []string{user, "-c", command}
	default:
		argv = []string{"-c", command}
	}
	cmd := exec.CommandContext(ctx, path, argv...)
	cmd.Dir = cwd
	return cmd, nil
}

func (s *Su) Run(ctx context.Context, command, cwd string, out io.Writer) (int, error) {
	form := s.currentForm()
	if form == suFormUnknown {
		form = suFormDashC
	}
	return s.runForm(ctx, form, command, cwd, out)
}

func (s *Su) runForm(ctx context.Context, form suForm, command, cwd string, out io.Writer) (int, error) {
	cmd, err := s.buildCmd(ctx, form, false, command, cwd)
	if err != nil {
		return -1, err
	}
	cmd.Stdout = out
	cmd.Stderr = out
	err = cmd.Run()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return -1, ctxErr
	}
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return -1, err
}

func (s *Su) Close() error { return nil }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}
