// Package server holds the device-side request handlers forked from lanctl: a
// persistent shell session (working dir + env survive across commands), one-shot
// command execution, and file upload/download. The wanctl agent drives these;
// the lanctl TLS-listener/mDNS lifecycle is replaced by the agent control loop.
package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"wanctl/internal/protocol"
)

// DefaultShell returns the interpreter used for a session on this OS.
func DefaultShell() string {
	switch runtime.GOOS {
	case "windows":
		return "powershell"
	case "android":
		return androidShell(func(path string) bool {
			_, err := os.Stat(path)
			return err == nil
		})
	}
	return "/bin/sh"
}

// androidShell always prefers /system/bin/sh; Android SELinux forbids
// untrusted_app from exec'ing Termux's private $PREFIX/bin/sh without LD_PRELOAD.
func androidShell(exists func(string) bool) string {
	for _, c := range []string{"/system/bin/sh", "/bin/sh"} {
		if exists(c) {
			return c
		}
	}
	return "/system/bin/sh"
}

// Forces UTF-8 I/O in PowerShell and wsl.exe (prevents UTF-16LE spacing artifacts).
const winUTF8Prologue = `try{$e=New-Object System.Text.UTF8Encoding $false;[Console]::OutputEncoding=$e;$OutputEncoding=$e}catch{};$env:WSL_UTF8='1';`

// Propagates native $LASTEXITCODE from one-shot PowerShell commands.
const winExitEpilogue = "\nexit $(if($null -ne $LASTEXITCODE){$LASTEXITCODE}else{[int](-not $?)})"

// ShellSession is a persistent shell process whose cwd and env survive across commands.
type ShellSession struct {
	shell         string
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	reader        *io.PipeReader // closed directly on cancel to cut escaped descendants holding stdout
	out           *bufio.Reader
	token         string
	mu            sync.Mutex
	closed        atomic.Bool // lock-free for Agent.Busy/session lookup
	inUse         atomic.Int32
	container     *sessionContainer
	containerOff  sync.Once
	killContainer func() error
	gate          *cancelGate
}

func (s *ShellSession) endOutput(cause error) {
	if s.reader != nil {
		s.reader.CloseWithError(cause)
	}
}

func (s *ShellSession) cancelNow() error {
	s.closed.Store(true)
	err := s.killContainer()
	s.stdin.Close()
	s.endOutput(ErrSessionCancelled)
	return err
}

func (s *ShellSession) releaseContainer() {
	s.containerOff.Do(func() {
		if s.container == nil {
			return
		}
		s.container.Kill()
		s.container.Close()
	})
}

// NewShellSession starts a persistent shell process.
func NewShellSession(shell string) (*ShellSession, error) {
	return NewShellSessionInDir(shell, "")
}

// NewShellSessionInDir starts in a directory without submitting shell source.
func NewShellSessionInDir(shell, cwd string) (*ShellSession, error) {
	if shell == "" {
		shell = DefaultShell()
	}
	tok := make([]byte, 8)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	s := &ShellSession{shell: shell, token: hex.EncodeToString(tok)}

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command(shell, "-NoProfile", "-NoLogo", "-NonInteractive", "-Command", "-")
	} else {
		cmd = exec.Command(shell, "-s")
	}
	hideConsole(cmd)
	cmd.Dir = cwd
	prepareSessionContainer(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.WaitDelay = sessionWaitDelay
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	abandon := func(cause error) (*ShellSession, error) {
		cmd.Process.Kill()
		stdin.Close()
		pw.Close()
		pr.Close()
		cmd.Wait()
		return nil, cause
	}
	container, err := captureSession(cmd)
	if err != nil {
		return abandon(err)
	}
	go func() {
		// Wait for shell alone first so container.Kill() fires immediately while
		// the PGID is still valid, before cmd.Wait waits up to WaitDelay on pipes.
		cmd.Process.Wait()
		container.Kill()
		cmd.Wait()
		pw.Close()
	}()

	s.container, s.cmd, s.stdin, s.reader = container, cmd, stdin, pr
	s.out = bufio.NewReader(pr)
	s.killContainer = container.Kill
	s.gate = newCancelGate(s.cancelNow)
	if runtime.GOOS == "windows" {
		if _, err := io.WriteString(s.stdin, winUTF8Prologue+"\n"); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

var captureSession = captureSessionContainer

const sessionWaitDelay = 2 * time.Second

func (s *ShellSession) markerPrefix() string { return "<<<WANCTL_END:" }

func (s *ShellSession) writeCommand(command string) error {
	var b strings.Builder
	if runtime.GOOS == "windows" {
		b.WriteString(winSessionCommand(command))
		b.WriteString("\n")
		b.WriteString(fmt.Sprintf(
			"\"%s$(if($null -ne $LASTEXITCODE){$LASTEXITCODE}else{[int](-not $wanctlOk)}):%s>>>\"\n",
			s.markerPrefix(), s.token))
	} else {
		b.WriteString(command)
		b.WriteString("\n")
		b.WriteString(fmt.Sprintf("printf '\\n%s%%s:%s>>>\\n' \"$?\"\n", s.markerPrefix(), s.token))
	}
	_, err := io.WriteString(s.stdin, b.String())
	return err
}

// winSessionCommand encodes command as printable ASCII so PowerShell's OEM
// stdin code page cannot mangle non-ASCII characters (works in ConstrainedLanguage).
func winSessionCommand(command string) string {
	return "$wanctlOk=$false\nInvoke-Expression (" + powerShellASCIIString(command+"\n$wanctlOk=$?") + ")"
}

// Exec runs command in the session's current directory and returns the exit code.
func (s *ShellSession) Exec(command string, out io.Writer) (int, error) {
	s.inUse.Add(1)
	defer s.inUse.Add(-1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execLocked(command, out)
}

// ExecInDir runs command after changing the persistent session to cwd via data file.
func (s *ShellSession) ExecInDir(command, cwd string, out io.Writer) (int, error) {
	return s.ExecInDirContext(context.Background(), command, cwd, out)
}

// ExecInDirContext runs command with cancellation; cancellation destroys the
// process container and closes the session (ADR 0011).
func (s *ShellSession) ExecInDirContext(ctx context.Context, command, cwd string, out io.Writer) (int, error) {
	s.inUse.Add(1)
	defer s.inUse.Add(-1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	if s.closed.Load() {
		return -1, ErrSessionUnusable
	}
	disarm := s.gate.arm(ctx)
	code, err := s.runLocked(command, cwd, out)
	if fired, killErr := disarm(); fired {
		s.closed.Store(true)
		if killErr != nil {
			return -1, fmt.Errorf("%w, but the device could not stop it: %v", ErrSessionCancelled, killErr)
		}
		return -1, ErrSessionCancelled
	}
	return code, err
}

func (s *ShellSession) runLocked(command, cwd string, out io.Writer) (int, error) {
	if cwd != "" {
		code, err := s.changeDirLocked(cwd, out)
		if err != nil || code != 0 {
			return code, err
		}
	}
	return s.execLocked(command, out)
}

func (s *ShellSession) execLocked(command string, out io.Writer) (int, error) {
	if s.closed.Load() {
		return -1, fmt.Errorf("session closed")
	}
	if err := s.writeCommand(command); err != nil {
		return -1, err
	}
	suffix := ":" + s.token + ">>>"
	for {
		line, err := s.out.ReadString('\n')
		if line != "" {
			if i := strings.Index(line, s.markerPrefix()); i >= 0 && strings.Contains(line[i:], suffix) {
				if i > 0 {
					out.Write([]byte(line[:i]))
				}
				rest := line[i+len(s.markerPrefix()):]
				code := rest[:strings.Index(rest, ":")]
				n, _ := strconv.Atoi(strings.TrimSpace(code))
				return n, nil
			}
			out.Write([]byte(line))
		}
		if err != nil {
			s.closed.Store(true)
			return -1, fmt.Errorf("shell stream ended: %w", err)
		}
	}
}

func (s *ShellSession) changeDirLocked(cwd string, out io.Writer) (int, error) {
	f, err := os.CreateTemp("", "wanctl-cwd-"+s.token+"-*")
	if err != nil {
		return -1, err
	}
	path := f.Name()
	defer os.Remove(path)
	if _, err := io.WriteString(f, cwd); err != nil {
		f.Close()
		return -1, err
	}
	if err := f.Close(); err != nil {
		return -1, err
	}
	return s.execLocked(changeDirCommand(runtime.GOOS, path), out)
}

// CurrentDir queries the shell's current working directory via a temp data file
// so background stdout noise cannot corrupt the answer.
func (s *ShellSession) CurrentDir(ctx context.Context) (string, error) {
	f, err := os.CreateTemp("", "wanctl-pwd-"+s.token+"-*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)
	code, err := s.ExecInDirContext(ctx, currentDirCommand(runtime.GOOS, path), "", io.Discard)
	if err != nil {
		return "", err
	}
	// PowerShell's $LASTEXITCODE retains prior native exits; empty file signals failure there.
	if code != 0 && runtime.GOOS != "windows" {
		return "", fmt.Errorf("session shell could not name its directory (exit %d)", code)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	dir := string(b)
	if runtime.GOOS != "windows" {
		dir = strings.TrimSuffix(dir, "\n")
	}
	if dir == "" {
		return "", fmt.Errorf("session shell could not name its directory")
	}
	return dir, nil
}

func currentDirCommand(goos, dataPath string) string {
	if goos == "windows" {
		return "$wanctlLoc=$ExecutionContext.SessionState.Path.CurrentLocation; if($wanctlLoc.Provider.Name -eq 'FileSystem'){[IO.File]::WriteAllText(" + quotePowerShellLiteral(dataPath) + ",$wanctlLoc.ProviderPath)}"
	}
	return "command pwd >| " + quotePOSIXLiteral(dataPath)
}

// Closed reports whether the session has been torn down (lock-free).
func (s *ShellSession) Closed() bool { return s.closed.Load() }

// Running reports whether a command is running or queued on this session (lock-free).
func (s *ShellSession) Running() bool { return s.inUse.Load() > 0 }

// Close tears down the shell and everything in its OS process container.
func (s *ShellSession) Close() {
	// Mark, kill, and cut output before taking s.mu so an in-flight read unblocks.
	first := !s.closed.Swap(true)
	s.releaseContainer()
	if s.container == nil && s.cmd != nil && s.cmd.Process != nil {
		s.cmd.Process.Kill()
	}
	s.endOutput(fmt.Errorf("session closed"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if first && s.stdin != nil {
		s.stdin.Close()
	}
}

// RunOneShot executes a command in a fresh shell whose process working
// directory is cwd, streaming merged output to out. Passing cwd through
// exec.Cmd.Dir keeps it entirely outside the shell source.
func RunOneShot(shell, command, cwd string, out io.Writer) (int, error) {
	return RunOneShotContext(context.Background(), shell, command, cwd, out)
}

// RunOneShotContext executes a command in a fresh shell and terminates it when
// ctx is cancelled or reaches its deadline. cwd is passed through exec.Cmd.Dir.
func RunOneShotContext(ctx context.Context, shell, command, cwd string, out io.Writer) (int, error) {
	if shell == "" {
		shell = DefaultShell()
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, shell, "-NoProfile", "-NoLogo", "-NonInteractive", "-Command", winUTF8Prologue+command+winExitEpilogue)
	} else {
		cmd = exec.CommandContext(ctx, shell, "-c", command)
	}
	configureCommandCancellation(cmd)
	hideConsole(cmd)
	cmd.Dir = cwd
	cmd.Stdout = out
	cmd.Stderr = out
	err := cmd.Run()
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

// changeDirCommand is fixed protocol source for consuming a cwd data file. The
// file path is generated locally; the remote cwd value is only ever file data.
func changeDirCommand(goos, dataPath string) string {
	if goos == "windows" {
		return "$wanctlCwd=[IO.File]::ReadAllText(" + quotePowerShellLiteral(dataPath) + ",[Text.Encoding]::UTF8); Set-Location -LiteralPath $wanctlCwd"
	}
	return "{ IFS= read -r WANCTL_CWD < " + quotePOSIXLiteral(dataPath) + " || [ -n \"$WANCTL_CWD\" ]; } && cd -- \"$WANCTL_CWD\""
}

func quotePOSIXLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func quotePowerShellLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// powerShellASCIIString renders s as a PowerShell expression that evaluates to
// s and contains only printable ASCII: runs of it as single-quoted literals,
// every other UTF-16 code unit as [char]N. The list starts with an empty
// literal so that -join has a string to return even when s is empty.
func powerShellASCIIString(s string) string {
	var b strings.Builder
	b.WriteString("-join (''")
	literal := false
	for _, u := range utf16.Encode([]rune(s)) {
		if u >= 0x20 && u < 0x7f {
			if !literal {
				b.WriteString(",'")
				literal = true
			}
			if u == '\'' {
				b.WriteByte('\'')
			}
			b.WriteByte(byte(u))
			continue
		}
		if literal {
			b.WriteByte('\'')
			literal = false
		}
		b.WriteString(",[char]")
		b.WriteString(strconv.Itoa(int(u)))
	}
	if literal {
		b.WriteByte('\'')
	}
	b.WriteByte(')')
	return b.String()
}

// FrameWriter adapts a writer into framed output of a fixed type, so command
// output can be streamed to the controller as protocol frames.
func FrameWriter(w io.Writer, t protocol.FrameType) io.Writer {
	return frameWriter{w: w, t: t}
}

type frameWriter struct {
	w io.Writer
	t protocol.FrameType
}

func (f frameWriter) Write(p []byte) (int, error) {
	if err := protocol.WriteFrame(f.w, f.t, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
