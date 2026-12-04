package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/ergochat/readline"
	"github.com/google/uuid"

	"wanctl/internal/client"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
)

// shellRoots are tried in order when opening a workspace (Windows rejects "/").
var shellRoots = []string{"/", `C:\`}

// Per-workspace limits (internal/agent/workspace.go); replace shell before hitting them.
const (
	shellMaxCommands = 128
	shellMaxInput    = 1 << 20
	shellMaxOutput   = 8 << 20
)

// cmdShell opens an interactive line-mode prompt backed by a dedicated workspace.
func cmdShell(ctx context.Context, args []string) error {
	fs := exitFlagSet("shell")
	target := fs.String("target", "", "device ID or unique name (NS/DEV or DEV)")
	rest := parseAroundPositionals(fs, args)
	if *target == "" && len(rest) == 1 {
		*target, rest = rest[0], nil
	}
	if *target == "" || len(rest) != 0 {
		return fmt.Errorf("usage: wanctl shell <device>")
	}
	if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return fmt.Errorf("wanctl shell needs a terminal; to run commands from a script, use wanctl exec")
	}
	return withClient(func(c *client.Client) error {
		link := client.NewWorkspaceLink()
		c.UseWorkspaceLink(link)
		// Run status check and workspace link warm-up concurrently (warm sends only hello).
		var (
			st          client.AgentStatus
			stErr, rErr error
			ref         client.WorkspaceRef
			wg          sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			st, stErr = c.Status(ctx, *target)
		}()
		go func() {
			defer wg.Done()
			if ref, rErr = c.PrepareWorkspace(ctx, *target); rErr == nil {
				link.Warm(ctx, c, ref)
			}
		}()
		wg.Wait()
		if stErr != nil {
			link.Close()
			return fmt.Errorf("remote device %q: %w", *target, stErr)
		}
		if err := shellNeedsBypass(*target, st, settingValue("portal")); err != nil {
			link.Close()
			return err
		}
		if rErr != nil {
			return rErr
		}
		s := &remoteShell{c: c, target: *target, name: shellName(*target, st.Name), color: shellColor()}
		if err := s.start(ctx, ref, ""); err != nil {
			return err
		}
		return s.loop(ctx)
	})
}

func shellColor() bool {
	return os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

func shellName(target, deviceName string) string {
	short := target[strings.LastIndex(target, "/")+1:]
	if _, err := uuid.Parse(short); err == nil && deviceName != "" {
		return deviceName
	}
	return short
}

func shellNeedsBypass(target string, st client.AgentStatus, portal string) error {
	if !st.Detailed {
		return fmt.Errorf("%s runs an agent too old to report its policy mode; update it, then retry", target)
	}
	if st.Mode == policy.ModeBypass {
		return nil
	}
	where := "on its page in the portal"
	if portal != "" {
		where = "on its page in the portal (" + portal + ")"
	}
	return fmt.Errorf("%s is in %s mode, and wanctl shell only works on a device in bypass mode,\n"+
		"where commands run without waiting for the owner's approval.\n"+
		"Switch the device to bypass %s and run wanctl shell again,\n"+
		"or keep it in %s mode and use wanctl exec", target, st.Mode, where, st.Mode)
}

type remoteShell struct {
	c      *client.Client
	target string
	name   string
	ref    client.WorkspaceRef
	cwd    string
	home   string
	stale  bool
	color  bool

	commands int
	input    int
	output   int64

	mu        sync.Mutex
	interrupt context.CancelFunc
}

func (s *remoteShell) start(ctx context.Context, ref client.WorkspaceRef, dir string) error {
	roots := shellRoots
	if dir != "" {
		roots = append([]string{dir}, shellRoots...)
	}
	var errs []error
	for _, root := range roots {
		if _, err := s.c.Workspace(ctx, ref, "open", protocol.Message{Path: root}); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", root, err))
			continue
		}
		s.ref, s.stale = ref, false
		s.commands, s.input, s.output = 0, 0, 0
		if root == dir {
			return nil
		}
		return s.goHome(ctx)
	}
	return fmt.Errorf("could not open a shell on %s: %w", s.target, errors.Join(errs...))
}

func (s *remoteShell) goHome(ctx context.Context) error {
	res, err := s.exec(ctx, client.NewRequestID(), "cd ~", io.Discard)
	if err != nil {
		return err
	}
	if s.home == "" && res.Code == 0 && res.Error == "" {
		s.home = res.Cwd
	}
	return nil
}

func (s *remoteShell) exec(ctx context.Context, rid, line string, out io.Writer) (*protocol.WorkspaceResult, error) {
	s.commands++
	s.input += len(line)
	res, err := s.c.Workspace(ctx, s.ref, "exec", protocol.Message{Command: line, RequestID: rid, WaitMillis: 250})
	if err == nil {
		res, err = awaitWorkspace(ctx, s.c, s.ref, rid, res, out)
	}
	if err != nil {
		return nil, err
	}
	s.output += res.RetainedBytes
	if res.Cwd != "" {
		s.cwd = res.Cwd
	}
	return res, nil
}

func (s *remoteShell) loop(ctx context.Context) error {
	line, err := readline.NewFromConfig(&readline.Config{Prompt: s.prompt(), EOFPrompt: "\n"})
	if err != nil {
		return err
	}
	defer line.Close()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	go func() {
		for sig := range sigs {
			if sig == os.Interrupt {
				s.interruptLine()
				continue
			}
			line.Close()
			s.close()
			code := 1
			if n, ok := sig.(syscall.Signal); ok {
				code = 128 + int(n)
			}
			os.Exit(code)
		}
	}()
	for {
		line.SetPrompt(s.prompt())
		text, err := line.ReadLine()
		switch {
		case errors.Is(err, readline.ErrInterrupt):
			continue
		case errors.Is(err, io.EOF):
			s.close()
			return nil
		case err != nil:
			s.close()
			return err
		}
		cmd := strings.TrimSpace(text)
		if cmd == "" {
			continue
		}
		if isShellExit(cmd) {
			s.close()
			return nil
		}
		if err := s.run(ctx, cmd); err != nil {
			fmt.Fprintln(os.Stderr, "wanctl: "+errorText(err))
		}
	}
}

func (s *remoteShell) run(ctx context.Context, line string) error {
	if why := s.replaceReason(line); why != "" {
		if err := s.restart(ctx, why); err != nil {
			return err
		}
	}
	lineCtx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.interrupt = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.interrupt = nil
		s.mu.Unlock()
		cancel()
	}()

	term, flush := deviceOutput(os.Stdout)
	out := &shellOutput{w: term}
	rid := client.NewRequestID()
	res, err := s.exec(lineCtx, rid, line, out)
	out.end()
	flush()
	if err != nil && lineCtx.Err() != nil && ctx.Err() == nil {
		return s.cancelLine(ctx, rid)
	}
	if err != nil {
		return s.checkAlive(ctx, err)
	}
	if res.Truncated {
		fmt.Fprintln(os.Stderr, "wanctl: output truncated; the device keeps at most 8 MiB of output per shell")
	}
	if res.Error != "" {
		return s.checkAlive(ctx, errors.New(res.Error))
	}
	return nil
}

func (s *remoteShell) replaceReason(line string) string {
	switch {
	case s.stale:
		return "the previous shell on the device is gone"
	case s.commands >= shellMaxCommands,
		s.input+len(line) > shellMaxInput,
		s.output >= shellMaxOutput/2:
		return "this shell reached the device's limit of 128 commands or 8 MiB of output"
	}
	return ""
}

func (s *remoteShell) interruptLine() {
	s.mu.Lock()
	cancel := s.interrupt
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *remoteShell) cancelLine(ctx context.Context, requestID string) error {
	if runtime.GOOS == "windows" {
		fmt.Fprint(os.Stderr, "^C")
	}
	fmt.Fprintln(os.Stderr)
	if _, err := s.c.Workspace(ctx, s.ref, "cancel", protocol.Message{RequestID: requestID}); err != nil {
		if st, serr := s.c.Workspace(ctx, s.ref, "status", protocol.Message{}); serr == nil && st.State == "open" {
			return nil
		}
	}
	return s.restart(ctx, "stopping a command ends the device's shell")
}

func (s *remoteShell) checkAlive(ctx context.Context, lineErr error) error {
	if st, err := s.c.Workspace(ctx, s.ref, "status", protocol.Message{}); err == nil && st.State != "open" {
		s.stale = true
	}
	return lineErr
}

func (s *remoteShell) restart(ctx context.Context, why string) error {
	s.closeWorkspace(ctx)
	ref, err := s.c.PrepareWorkspace(ctx, s.target)
	if err == nil {
		err = s.start(ctx, ref, s.cwd)
	}
	if err != nil {
		s.stale = true
		return err
	}
	where := orDefault(promptSafe(s.displayDir()), "the home directory")
	fmt.Fprintf(os.Stderr, "wanctl: %s; opened a new one in %s (variables and functions set before are gone)\n", why, where)
	return nil
}

func (s *remoteShell) closeWorkspace(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s.c.Workspace(ctx, s.ref, "close", protocol.Message{})
}

func (s *remoteShell) close() { s.closeWorkspace(context.Background()) }

func (s *remoteShell) prompt() string {
	name, dir := promptSafe(s.name), promptSafe(s.displayDir())
	if s.color {
		name = "\x1b[01;32m" + name + "\x1b[00m"
		if dir != "" {
			dir = "\x1b[01;34m" + dir + "\x1b[00m"
		}
	}
	if dir != "" {
		name += ":" + dir
	}
	return name + "$ "
}

func (s *remoteShell) displayDir() string {
	dir, home := s.cwd, s.home
	if len(strings.Trim(home, `/\:`)) <= 1 {
		return dir
	}
	if dir == home {
		return "~"
	}
	if strings.HasPrefix(dir, home) && strings.ContainsRune(`/\`, rune(dir[len(home)])) {
		return "~" + dir[len(home):]
	}
	return dir
}

// promptSafe strips Unicode control characters so remote device names/paths cannot inject terminal escapes.
func promptSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.C, r) {
			return '?'
		}
		return r
	}, s)
}

// isShellExit reports whether line is a bare exit/logout (safe on empty/whitespace input).
func isShellExit(line string) bool {
	f := strings.Fields(line)
	return len(f) >= 1 && len(f) <= 2 && (f[0] == "exit" || f[0] == "logout")
}

// shellOutput strips the single trailing '\n' emitted before the POSIX command
// sentinel (leaving PowerShell '\r\n' lines intact).
type shellOutput struct {
	w    io.Writer
	held bool
	last byte
}

func (o *shellOutput) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if o.held {
		if _, err := o.w.Write([]byte{'\n'}); err != nil {
			return 0, err
		}
		o.held, o.last = false, '\n'
	}
	body := p
	if p[len(p)-1] == '\n' {
		prev := o.last
		if len(p) > 1 {
			prev = p[len(p)-2]
		}
		if prev != '\r' {
			body, o.held = p[:len(p)-1], true
		}
	}
	if len(body) > 0 {
		if _, err := o.w.Write(body); err != nil {
			return 0, err
		}
		o.last = body[len(body)-1]
	}
	return len(p), nil
}

func (o *shellOutput) end() {
	if o.last != 0 && o.last != '\n' {
		o.w.Write([]byte{'\n'})
	}
}
