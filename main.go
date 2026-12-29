// Command wanctl is a cross-internet remote-control CLI that runs as the relay
// (`wanctl relay`), controlled device (`wanctl agent`), or controller
// (`wanctl exec/push/pull`) over end-to-end mutual TLS through the relay broker.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"wanctl/internal/agent"
	// Initializes the Go DNS resolver on Android where /etc/resolv.conf is absent.
	_ "wanctl/internal/androiddns"
	"wanctl/internal/apppaths"
	"wanctl/internal/catalog"
	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/desktop"
	"wanctl/internal/eventlog"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
	"wanctl/internal/script"
	"wanctl/internal/serverlog"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"
)

// Deployment defaults live in internal/config (injectable via -ldflags; env overrides at runtime).
// usage holds the static default index for tests; runtime CLI help uses currentUsage()
// after --profile / WANCTL_PROFILE resolution.
var usage = catalog.Index(config.DefaultRelay, config.DefaultPortal)

func currentUsage() string {
	return catalog.Index(settingValue("relay"), settingValue("portal"))
}

// cmdHelp renders the index, a single command/MCP-tool entry, or the full catalog.
func cmdHelp(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "--markdown", "-markdown":
			fmt.Print(catalog.Markdown())
			return nil
		case "--instructions", "-instructions":
			fmt.Print(catalog.Instructions())
			return nil
		}
	}
	u := currentUsage()
	if len(args) == 0 {
		fmt.Print(u)
		return nil
	}
	name := strings.Join(args, " ")
	c, ok := catalog.Lookup(name)
	if !ok {
		fmt.Fprintf(os.Stderr, "wanctl: no such command %q\n\n%s", name, u)
		os.Exit(2)
	}
	fmt.Print(catalog.Entry(c))
	return nil
}

func initProxyRouting() {
	fn := config.ProxyFunc()
	relayhttp.SetDefaultProxyFunc(fn)
	wsconn.SetDefaultProxyFunc(fn)
}

func extractProfileFlag(args []string) (profile string, explicit bool, rest []string, err error) {
	rest = make([]string, 0, len(args))
	var cmd string
	inExecPrefix := false

	parseProfileToken := func(i int) (consumed int, val string, ok bool, err error) {
		arg := args[i]
		switch {
		case arg == "--profile" || arg == "-profile":
			if i+1 >= len(args) || args[i+1] == "--" {
				return 0, "", false, fmt.Errorf("missing value for %s", arg)
			}
			return 2, args[i+1], true, nil
		case strings.HasPrefix(arg, "--profile="):
			v := strings.TrimPrefix(arg, "--profile=")
			if v == "" {
				return 0, "", false, fmt.Errorf("missing value for --profile")
			}
			return 1, v, true, nil
		case strings.HasPrefix(arg, "-profile="):
			v := strings.TrimPrefix(arg, "-profile=")
			if v == "" {
				return 0, "", false, fmt.Errorf("missing value for -profile")
			}
			return 1, v, true, nil
		default:
			return 0, "", false, nil
		}
	}

	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		consumed, val, ok, perr := parseProfileToken(i)
		if perr != nil {
			return "", false, nil, perr
		}
		if ok {
			profile = val
			explicit = true
			i += consumed
			continue
		}
		if cmd == "" {
			if !strings.HasPrefix(arg, "-") || arg == "-" {
				cmd = arg
				inExecPrefix = cmd == "exec"
			}
			rest = append(rest, arg)
			i++
			continue
		}
		if inExecPrefix {
			if !strings.HasPrefix(arg, "-") || arg == "-" {
				rest = append(rest, args[i:]...)
				break
			}
			if isExecBoolFlag(arg) || strings.Contains(arg, "=") {
				rest = append(rest, arg)
				i++
				continue
			}
			if isExecValueFlag(arg) {
				rest = append(rest, arg)
				i++
				if i < len(args) {
					rest = append(rest, args[i])
					i++
				}
				continue
			}
			rest = append(rest, args[i:]...)
			break
		}
		rest = append(rest, arg)
		i++
	}
	if explicit {
		if err := apppaths.ValidateProfileName(profile); err != nil {
			return "", false, nil, err
		}
	}
	return profile, explicit, rest, nil
}

func isExecBoolFlag(arg string) bool {
	name := strings.TrimPrefix(strings.TrimPrefix(arg, "--"), "-")
	switch name {
	case "async", "oneshot", "elevate", "h", "help":
		return true
	default:
		return false
	}
}

func isExecValueFlag(arg string) bool {
	name := strings.TrimPrefix(strings.TrimPrefix(arg, "--"), "-")
	switch name {
	case "target", "workspace", "request-id", "cwd", "script", "interp", "via":
		return true
	default:
		return false
	}
}

func hasAllProfilesFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--all-profiles" || a == "-all-profiles" {
			return true
		}
	}
	return false
}

func main() {
	client.SetDefaultVersion(buildVersion)
	prof, explicitProf, args, err := extractProfileFlag(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "wanctl: "+err.Error())
		os.Exit(2)
	}
	if explicitProf {
		if err := apppaths.SetActiveProfile(prof); err != nil {
			fmt.Fprintln(os.Stderr, "wanctl: "+err.Error())
			os.Exit(2)
		}
	}
	if len(args) == 2 && args[0] == "__desktop-pipe" {
		os.Exit(desktop.PipeHelperMain(args[1]))
	}
	if len(args) == 1 && args[0] == "__desktop" {
		os.Exit(desktop.HelperMain(os.Stdin, os.Stdout))
	}
	initProxyRouting()
	if len(args) == 0 {
		// Bare `wanctl` prints help and local status without enrolling or starting an agent.
		fmt.Print(currentUsage())
		fmt.Println(localStatusLine())
		return
	}
	ctx := context.Background()
	cmd, rest := args[0], args[1:]
	// Answer `<cmd> -h` before the first-run relay gate so unconfigured binaries can explain themselves.
	if len(rest) == 1 && isHelpFlag(rest[0]) {
		if _, ok := catalog.Lookup(cmd); ok {
			if err := cmdHelp(args[:1]); err != nil {
				fmt.Fprintln(os.Stderr, "wanctl: "+err.Error())
				os.Exit(1)
			}
			return
		}
	}
	if relayCommands[cmd] && !(cmd == "peers" && hasAllProfilesFlag(rest)) {
		if gateErr := ensureRelayConfigured(""); gateErr != nil {
			fmt.Fprintln(os.Stderr, "wanctl: "+gateErr.Error())
			os.Exit(1)
		}
	}
	if fn, ok := map[string]func() error{
		"relay":             func() error { return cmdRelay(rest) },
		"portal":            func() error { return cmdPortal(rest) },
		"agent":             func() error { return cmdAgent(ctx, rest) },
		"clientd":           func() error { return cmdClientd(ctx, rest) },
		"exec":              func() error { return cmdExec(ctx, rest) },
		"tunnel":            func() error { return cmdTunnel(ctx, rest) },
		"workspace":         func() error { return cmdWorkspace(ctx, rest) },
		"shell":             func() error { return cmdShell(ctx, rest) },
		"screenshot":        func() error { return cmdScreenshot(ctx, rest) },
		"act":               func() error { return cmdAct(ctx, rest) },
		"push":              func() error { return cmdPush(ctx, rest) },
		"pull":              func() error { return cmdPull(ctx, rest) },
		"read":              func() error { return cmdRead(ctx, rest) },
		"edit":              func() error { return cmdEdit(ctx, rest) },
		"write":             func() error { return cmdWrite(ctx, rest) },
		"peers":             func() error { return cmdPeers(ctx, rest) },
		"id":                cmdID,
		"pair":              func() error { return cmdPair(ctx, rest) },
		"trust":             func() error { return cmdTrust(rest) },
		"portal-admins":     func() error { return cmdPortalAdmins(rest) },
		"rules":             func() error { return cmdRules(rest) },
		"logs":              func() error { return cmdLogs(ctx, rest) },
		"label":             func() error { return cmdLabel(rest) },
		"login":             func() error { return cmdLogin(ctx, rest) },
		"config":            func() error { return cmdConfig(rest) },
		"profile":           func() error { return cmdProfile(rest) },
		"doctor":            func() error { return cmdDoctor(ctx, rest) },
		"stats":             func() error { return cmdStats(rest) },
		"docs":              func() error { return cmdDocs(ctx, rest) },
		"friends":           func() error { return cmdFriends(ctx, rest) },
		"share":             func() error { return cmdShare(ctx, rest) },
		"scoped-token":      func() error { return cmdScopedToken(ctx, rest) },
		"start":             func() error { return cmdStart(ctx) },
		"stop":              cmdStop,
		"status":            func() error { return cmdStatus(ctx, rest) },
		"logout":            cmdLogout,
		"update":            func() error { return cmdUpdate(ctx, rest) },
		"__restart-managed": func() error { return cmdRestartManaged(rest) },
		"__supervise":       func() error { return cmdSupervise(ctx, rest) },
		"version":           func() error { fmt.Println(buildVersion); return nil },
		"admin":             func() error { return cmdAdmin(rest) },
		"service":           func() error { return cmdService(ctx, rest) },
		"mcp":               func() error { return cmdMCP(ctx, rest) },
		"-h":                func() error { return cmdHelp(rest) },
		"--help":            func() error { return cmdHelp(rest) },
		"help":              func() error { return cmdHelp(rest) },
	}[cmd]; ok {
		err = fn()
	} else {
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, currentUsage())
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wanctl: "+errorText(err))
		os.Exit(1)
	}
}

// relayCommands require a relay and take no --relay flag of their own, so the
// first-run gate runs before dispatch. (`agent` checks after parsing --relay;
// `update`, `logs`, `service`, `status`, `relay`, `portal` work without one.)
var relayCommands = map[string]bool{
	"start": true, "login": true,
	"exec": true, "screenshot": true, "act": true, "push": true, "pull": true,
	"read": true, "edit": true, "write": true, "workspace": true, "shell": true,
	"peers": true, "pair": true, "friends": true, "share": true, "scoped-token": true,
	"docs": true, "admin": true, "tunnel": true,
}

func validateAdminSecret(secret string) error {
	if secret != "" && len(secret) < 32 {
		return fmt.Errorf("WANCTL_ADMIN_SECRET must be at least 32 bytes when set (have %d)", len(secret))
	}
	return nil
}

func cmdAgent(ctx context.Context, args []string) error {
	fs := exitFlagSet("agent")
	name := fs.String("name", "", "display name (default hostname; does not change device ID)")
	relayURL := fs.String("relay", settingValue("relay"), "relay ws(s) URL")
	token := fs.String("token", config.EnvOr("WANCTL_TOKEN", config.StoredToken()), "access/registration token")
	shell := fs.String("shell", "", "shell (default powershell on Windows, /bin/sh elsewhere)")
	yes := fs.Bool("yes", false, "auto-trust new controllers (unattended)")
	tr := fs.String("transport", config.Transport(), "transport: ws or http (http is proxy-agnostic)")
	proxyURL := fs.String("proxy", "", "outbound proxy URL (http://, https://, socks5://, socks5h://, or none)")
	mode := fs.String("mode", "", "policy mode: normal (prompt on miss) or bypass (auto-allow, DANGEROUS). Empty = keep the last persisted mode (default normal).")
	managed := fs.Bool("managed", false, "agent is owned by an external supervisor")
	portalFPS := fs.String("portal-fps", config.PortalFingerprintsEnv(), "comma-separated portal admin fingerprints to seed locally")
	portalPK := fs.String("portal-pk", "", "deprecated alias for one --portal-fps entry")
	approvalsStdio := fs.Bool("approvals-stdio", false, "for the wanctl Android app, which runs the agent as its child: stdout carries approval cards (wanctl-approval lines) and stdin carries the owner's decisions")
	fs.Parse(args)
	if *proxyURL != "" {
		if err := config.ValidateProxy(*proxyURL); err != nil {
			return err
		}
		if err := os.Setenv("WANCTL_PROXY", *proxyURL); err != nil {
			return err
		}
	}
	initProxyRouting()
	portalRaw := *portalFPS
	if *portalPK != "" {
		if portalRaw != "" {
			portalRaw += ","
		}
		portalRaw += *portalPK
	}
	parsedPortalFPs, err := config.ParsePortalFingerprints(portalRaw)
	if err != nil {
		return fmt.Errorf("portal fingerprints: %w", err)
	}
	if *token == "" {
		return fmt.Errorf("provide --token (or WANCTL_TOKEN)")
	}
	if err := ensureRelayConfigured(*relayURL); err != nil {
		return err
	}
	if *relayURL == "" {
		if *relayURL, err = config.Relay(); err != nil {
			return err
		}
	}
	ag, err := agent.New(agent.Options{
		RelayURL: *relayURL, Token: *token, Name: *name, Shell: *shell, AutoYes: *yes,
		Transport: *tr, Mode: policy.Mode(*mode), PortalFPs: parsedPortalFPs,
		Version: buildVersion, ApprovalsStdio: *approvalsStdio,
	})
	if err != nil {
		return err
	}
	if ag.Mode() == policy.ModeBypass {
		fmt.Fprintln(os.Stderr, "wanctl: BYPASS mode — every command and file op is auto-allowed. Use only on trusted, isolated devices.")
	}
	lock, err := awaitAgentLock(config.AcquireAgentLock, agentLockAttempts, agentLockPoll, time.Sleep)
	if err != nil {
		if config.IsAgentLockHeld(err) {
			fmt.Fprintln(os.Stderr, "wanctl: "+lockHeldMessage(config.ReadPID(), os.Getpid()))
			return nil
		}
		return err
	}
	defer lock.Close()
	pid := os.Getpid()
	_ = config.WritePID(pid)
	if *managed {
		_ = config.WriteManagedPID(pid)
	} else {
		_ = config.RemoveManagedPID(config.ManagedPID())
	}
	// Preserve PID files when an auto-update successor already owns them.
	handedOver := false
	defer func() {
		if handedOver {
			return
		}
		_ = config.RemoveManagedPID(pid)
		_ = config.RemovePID()
	}()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("wanctl agent %s 已启动\n", buildVersion)

	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	webUpdater := configurePortalUpdate(ag, buildVersion, stopRun)
	updater := startAutoUpdate(runCtx, buildVersion, ag.Busy, stopRun, ag.InstallAutoUpdate)
	runErr := ag.Run(runCtx)
	ag.CloseDesktop() // Close persistent peers before shutdown or self-update re-exec.
	if webUpdater.updated.Load() || (updater != nil && updater.updated()) {
		path := webUpdater.self
		if updater != nil && updater.updated() {
			path = updater.binaryPath()
		}
		over, err := restartAgentForUpdate(path, os.Args, lock)
		ag.RecordUpdate(buildVersion, ag.InstalledVersion(), err == nil)
		if err != nil {
			return err
		}
		handedOver = over
		return nil
	}
	return runErr
}

// Wait up to 5s for a predecessor agent shutting down after start/update restart to release the lock.
const (
	agentLockAttempts = 50
	agentLockPoll     = 100 * time.Millisecond
)

func awaitAgentLock(acquire func() (*config.AgentLock, error), attempts int, poll time.Duration, sleep func(time.Duration)) (*config.AgentLock, error) {
	lock, err := acquire()
	for attempt := 0; attempt < attempts && err != nil && config.IsAgentLockHeld(err); attempt++ {
		sleep(poll)
		lock, err = acquire()
	}
	return lock, err
}

// lockHeldMessage avoids reporting this process's own pid when `wanctl start`
// recorded it before the child could acquire the config-dir lock.
func lockHeldMessage(recordedPID, self int) string {
	if recordedPID == self || recordedPID <= 0 {
		return "the previous agent has not released this config dir yet; exiting. Run `wanctl start` once it has stopped"
	}
	return fmt.Sprintf("another agent is already running for this config dir (pid %d); exiting", recordedPID)
}

func cmdExec(ctx context.Context, args []string) error {
	// SIGINT/SIGTERM cancel legacy exec on the device or stop waiting on workspace exec (exit 130).
	ctx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	fs := exitFlagSet("exec")
	target, workspace := bindTargetWorkspace(fs)
	requestID := fs.String("request-id", "", "workspace command ID; reuse unchanged after an uncertain result")
	async := fs.Bool("async", false, "workspace only: return JSON immediately; collect with workspace poll")
	oneShot := fs.Bool("oneshot", false, "fresh shell, no session state")
	cwd := fs.String("cwd", "", "working directory on the device (also the policy scope)")
	scriptPath := fs.String("script", "", "run a local script file on the device instead of a command string;\n"+
		"\tno shell quoting or encoding hazards — the file is sent base64-encoded.\n"+
		"\tInterpreter comes from the extension (.ps1 -> PowerShell, .sh/none -> sh)")
	interp := fs.String("interp", "", "override the -script interpreter: powershell | sh")
	elevateFlag := fs.Bool("elevate", false, "run with elevated privilege on the device (Android: root or the\n"+
		"\tdevice's own adbd — whichever is available). Its own policy class:\n"+
		"\tneeds an approval or an exec-elevated rule, unless the device is in\n"+
		"\tbypass mode AND has its elevation channel switched on.")
	via := fs.String("via", "", "pin the elevation channel: su | adb.\n"+
		"\tFails if that channel is unavailable rather than falling back.")
	fs.Parse(args)
	if *via != "" {
		*elevateFlag = true
	}
	commandArgs := fs.Args()
	ref, routeErr := workspaceRoute(*target, *workspace)
	if routeErr != nil {
		return routeErr
	}
	if ref.ID == "" && (*requestID != "" || *async) {
		return fmt.Errorf("--request-id and --async require a workspace")
	}

	var c *client.Client
	var err error
	if ref.ID == "" && *target == "" && len(commandArgs) > 0 {
		if c, err = client.New(); err != nil {
			return err
		}
		aliases, err := c.PeerAliases(ctx)
		if err != nil {
			return err
		}
		*target, commandArgs = inferExecTarget(*target, commandArgs, aliases)
	}
	command := strings.TrimSpace(strings.Join(commandArgs, " "))

	if *scriptPath != "" {
		if command != "" {
			return fmt.Errorf("give either -script or a command, not both")
		}
		if ref.ID == "" {
			if command, err = buildScriptCommand(*scriptPath, *interp); err != nil {
				return err
			}
		}
	}
	if command == "" && *scriptPath == "" {
		return fmt.Errorf("no command given (pass a command string, or -script <file>)")
	}
	if *scriptPath == "" && script.NestedPowerShellExpansion(command) {
		fmt.Fprintln(os.Stderr, "wanctl: warning: this command nests `powershell -Command \"...\"` with a $ inside the double quotes.")
		fmt.Fprintln(os.Stderr, "        The device's shell expands those variables before the inner PowerShell sees them.")
		fmt.Fprintln(os.Stderr, "        Use single quotes for the inner script, or `wanctl exec -script <file.ps1>`.")
	}
	warnPOSIXShellQuoteLoss(os.Stderr, *scriptPath, commandArgs)

	if c == nil {
		if c, err = client.New(); err != nil {
			return err
		}
	}
	stdout, flushOut := deviceOutput(os.Stdout)
	stderr, flushErr := deviceOutput(os.Stderr)
	if ref.ID != "" {
		code, err := execWorkspace(ctx, c, ref, protocol.Message{
			Command: command, RequestID: *requestID, Cwd: *cwd,
			OneShot: *oneShot, Elevate: *elevateFlag, Via: *via,
		}, *scriptPath, *interp, *async, stdout, stderr)
		flushOut()
		flushErr()
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "wanctl: stopped waiting; the remote command may still be running. Use workspace poll with the request_id above, or workspace cancel to stop it")
			os.Exit(130)
		}
		if err != nil {
			return err
		}
		os.Exit(code)
	}
	code, err := controllerExec(ctx, c, client.ExecRequest{
		Target: *target, Command: command, OneShot: *oneShot, Cwd: *cwd,
		Elevate: *elevateFlag, Via: *via,
	}, stdout, stderr)
	flushOut()
	flushErr()
	if err != nil {
		// A legacy agent can report a real nonzero exit without honoring
		// elevation. Preserve it. A zero exit still fails closed for elevation.
		if _, ok := err.(*client.UnelevatedExitError); ok && code > 0 {
			fmt.Fprintln(os.Stderr, "wanctl: "+errorText(err))
			os.Exit(code)
		}
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "wanctl: interrupted — sent a cancel to the device")
			os.Exit(130)
		}
		return err
	}
	os.Exit(code)
	return nil
}

func warnPOSIXShellQuoteLoss(w io.Writer, scriptPath string, args []string) {
	if scriptPath != "" || !script.POSIXShellQuoteLoss(args) {
		return
	}
	fmt.Fprintln(w, "wanctl: warning: this looks like `sh -c '<script>'`, but your local shell already removed the quotes,")
	fmt.Fprintln(w, "        so the device receives separate words and may run only the first one.")
	fmt.Fprintln(w, "        Use `wanctl exec -script <file.sh>`; it is sent base64-encoded and cannot be re-split.")
}

// inferExecTarget supports `exec DEVICE COMMAND`; an explicit -target disables inference.
func inferExecTarget(target string, args, peerAliases []string) (string, []string) {
	if target != "" || len(args) == 0 {
		return target, args
	}
	for _, alias := range peerAliases {
		if args[0] == alias {
			return alias, args[1:]
		}
	}
	return target, args
}

func buildScriptCommand(path, interpFlag string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("-script expects a local file path; cannot read %q: %w", path, err)
	}
	cmd, _, err := encodeScript(path, interpFlag, data)
	return cmd, err
}

func parseTransferArgs(name, usageStr string, args []string) (target, src, dst string, err error) {
	fs := exitFlagSet(name)
	t := fs.String("target", "", "device")
	fs.Parse(args)
	if fs.NArg() != 2 {
		return "", "", "", fmt.Errorf("usage: %s", usageStr)
	}
	return *t, fs.Arg(0), fs.Arg(1), nil
}

func cmdPush(ctx context.Context, args []string) error {
	target, localPath, remotePath, err := parseTransferArgs("push", "wanctl push <local> <remote>", args)
	if err != nil {
		return err
	}
	return withClient(func(c *client.Client) error {
		// Push is byte-exact, so warn rather than rewrite BOM-less UTF-8 .ps1 files (PowerShell 5.1 reads them as ANSI).
		if data, err := os.ReadFile(localPath); err == nil && script.BomlessNonASCIIPowerShell(remotePath, data) {
			fmt.Fprintln(os.Stderr, "wanctl: warning: "+localPath+" is a .ps1 with non-ASCII text and no UTF-8 BOM.")
			fmt.Fprintln(os.Stderr, "        Windows PowerShell 5.1 will read it as the ANSI code page and mangle that text.")
			fmt.Fprintln(os.Stderr, "        Add a BOM before pushing, or run it with `wanctl exec -script` instead.")
		}
		return c.Push(ctx, target, localPath, remotePath)
	})
}

func cmdPull(ctx context.Context, args []string) error {
	target, remotePath, localPath, err := parseTransferArgs("pull", "wanctl pull <remote> <local>", args)
	if err != nil {
		return err
	}
	return withClient(func(c *client.Client) error {
		return c.Pull(ctx, target, remotePath, localPath)
	})
}

// cmdRead writes remote file lines to stdout and metadata (range, sha256, truncation) to stderr.
func cmdRead(ctx context.Context, args []string) error {
	fs := exitFlagSet("read")
	target, workspace := bindTargetWorkspace(fs)
	offset := fs.Int("offset", 0, "1-based line number to start at (default 1)")
	limit := fs.Int("limit", 0, "maximum number of lines to return (default 2000)")
	rest := parseAroundPositionals(fs, args)
	if len(rest) != 1 {
		return fmt.Errorf("usage: wanctl read [--target NS/DEV] <path> [--offset N] [--limit N]")
	}
	c, ref, err := resolveWorkspaceClient(*target, *workspace)
	if err != nil {
		return err
	}
	res, err := c.ReadFile(ctx, client.ReadRequest{
		Target: ref.Target, WorkspaceID: ref.ID, Path: rest[0], Offset: *offset, Limit: *limit,
	})
	if err != nil {
		return err
	}
	if err := withDeviceOut(os.Stdout, func(out io.Writer) error {
		_, err := io.WriteString(out, res.Content)
		return err
	}); err != nil {
		return err
	}
	truncated := "no"
	if res.Truncated {
		truncated = "yes"
	}
	return withDeviceOut(os.Stderr, func(stderr io.Writer) error {
		fmt.Fprintf(stderr, "lines %d-%d of %d, sha256 %s, truncated=%s\n",
			res.FirstLine, res.LastLine, res.TotalLines, res.SHA256, truncated)
		switch {
		case res.LongLine != 0:
			fmt.Fprintf(os.Stderr, "line %d is larger than %d KiB; only its first part is shown — use exec with sed/cut to inspect it\n",
				res.LongLine, protocol.MaxReadBytes>>10)
		case res.Truncated:
			fmt.Fprintf(os.Stderr, "continue with --offset %d\n", res.LastLine+1)
		}
		return nil
	})
}

func cmdEdit(ctx context.Context, args []string) error {
	fs := exitFlagSet("edit")
	target, workspace := bindTargetWorkspace(fs)
	old := fs.String("old", "", "the exact text to find; must match once unless -all")
	oldFile := fs.String("old-file", "", "read the text to find from this local file instead of -old")
	newText := fs.String("new", "", "the text to put in its place (empty deletes)")
	newFile := fs.String("new-file", "", "read the replacement from this local file instead of -new")
	all := fs.Bool("all", false, "replace every occurrence instead of refusing when there is more than one")
	sha := fs.String("sha", "", "refuse the edit unless the file still has this sha256 (from wanctl read)")
	rest := parseAroundPositionals(fs, args)
	if len(rest) != 1 {
		return fmt.Errorf("usage: wanctl edit [--target NS/DEV] <path> (--old STR | --old-file F) (--new STR | --new-file F) [--all] [--sha SHA256]")
	}
	oldText, err := editText("old", *old, *oldFile)
	if err != nil {
		return err
	}
	replacement, err := editText("new", *newText, *newFile)
	if err != nil {
		return err
	}
	c, ref, err := resolveWorkspaceClient(*target, *workspace)
	if err != nil {
		return err
	}
	res, err := c.EditFile(ctx, client.EditRequest{
		Target: ref.Target, WorkspaceID: ref.ID, Path: rest[0],
		Old: oldText, New: replacement, All: *all, ExpectedSHA: *sha,
	})
	if err != nil {
		return err
	}
	return withDeviceOut(os.Stdout, func(out io.Writer) error {
		fmt.Fprintf(out, "replaced %d occurrence(s), sha256 %s\n", res.Replaced, res.SHA256)
		return nil
	})
}

func cmdWrite(ctx context.Context, args []string) error {
	fs := exitFlagSet("write")
	target, workspace := bindTargetWorkspace(fs)
	content := fs.String("content", "", "the whole new text of the file")
	contentFile := fs.String("content-file", "", "read the content from this local file instead of -content")
	rest := parseAroundPositionals(fs, args)
	if len(rest) != 1 {
		return fmt.Errorf("usage: wanctl write [--target NS/DEV] <path> (--content STR | --content-file F)")
	}
	text, err := editText("content", *content, *contentFile)
	if err != nil {
		return err
	}
	c, ref, err := resolveWorkspaceClient(*target, *workspace)
	if err != nil {
		return err
	}
	res, err := c.WriteFile(ctx, client.WriteRequest{Target: ref.Target, WorkspaceID: ref.ID, Path: rest[0], Content: text})
	if err != nil {
		return err
	}
	verb := "overwrote"
	if res.Created {
		verb = "created"
	}
	return withDeviceOut(os.Stdout, func(out io.Writer) error {
		fmt.Fprintf(out, "%s %s (%d bytes, sha256 %s)\n", verb, rest[0], res.SizeBytes, res.SHA256)
		return nil
	})
}

func editText(name, inline, path string) (string, error) {
	if inline != "" && path != "" {
		return "", fmt.Errorf("give either -%s or -%s-file, not both", name, name)
	}
	if path == "" {
		return inline, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func cmdPair(ctx context.Context, args []string) error {
	fs := exitFlagSet("pair")
	target := fs.String("target", "", "device ID or unique name (NS/DEV or DEV); positional <device> also accepted")
	fs.Parse(args)
	if *target == "" && fs.NArg() > 0 {
		*target = fs.Arg(0)
	}
	if *target == "" {
		return fmt.Errorf("usage: wanctl pair <device>")
	}
	return withClient(func(c *client.Client) error {
		trusted, pairingURL, err := c.Pair(ctx, *target)
		if err != nil {
			return err
		}
		if trusted {
			fmt.Printf("✓ %s 已经信任本机, 无需操作. 直接 `wanctl exec --target %s ...` 即可.\n", *target, *target)
			return nil
		}
		return withDeviceOut(os.Stdout, func(out io.Writer) error {
			fmt.Fprintf(out, "待审批 — 把下面这条链接交给 %s 的所有者, 他在浏览器打开并点「信任并继续」即可:\n\n  %s\n\n之后再跑 `wanctl exec/push/pull` 就能通了 (链接 5 分钟内有效).\n", *target, pairingURL)
			return nil
		})
	})
}

func cmdPeers(ctx context.Context, args []string) error {
	fs := contFlagSet("peers")
	allProfiles := fs.Bool("all-profiles", false, "query reachable devices across all configured profiles")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: wanctl peers [--all-profiles]")
	}
	if *allProfiles {
		if apppaths.ActiveProfileOverride() != "" {
			return fmt.Errorf("--all-profiles cannot be combined with --profile")
		}
		return cmdPeersAllProfiles(ctx)
	}
	return withClient(func(c *client.Client) error {
		view, err := c.PeersAndShared(ctx)
		if err != nil {
			return err
		}
		devs, aliases, shared := view.Devices, view.Aliases, view.Shared
		return withDeviceOut(os.Stdout, func(out io.Writer) error {
			if len(devs) == 0 && len(shared) == 0 {
				fmt.Fprintln(out, "no devices online for this token")
				return nil
			}
			if len(devs) == 0 {
				fmt.Fprintln(out, "no devices of your own are online")
			}
			for _, d := range devs {
				if alias := aliases[d]; alias != "" {
					fmt.Fprintf(out, "%s  (%s)\n", d, alias)
				} else {
					fmt.Fprintln(out, d)
				}
			}
			fmt.Fprint(out, sharedPeerLines(shared))
			return nil
		})
	})
}

// sharedPeerLines formats shared devices as owner/device targets accepted by --target.
func sharedPeerLines(shared []client.SharedDevice) string {
	if len(shared) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nshared with you (pass the whole owner/device to --target):\n")
	for _, s := range shared {
		b.WriteString(s.Target)
		if s.Label != "" && s.Label != s.Device {
			b.WriteString("  (" + s.Label + ")")
		}
		if !s.Online {
			b.WriteString("  [offline]")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func cmdLabel(args []string) error {
	if len(args) == 0 {
		label := config.EnvOr("WANCTL_LABEL", config.StoredLabel())
		if label == "" {
			fmt.Println("控制端标签: (未设置)")
			fmt.Println("设备在配对时会拒绝没有标签的控制端。设置方法：")
			fmt.Println(`  wanctl label "张三的 MacBook / Claude Code"`)
			return nil
		}
		fmt.Printf("控制端标签: %s\n", label)
		if os.Getenv("WANCTL_LABEL") != "" {
			fmt.Println("(来自 WANCTL_LABEL 环境变量，覆盖已保存的值)")
		}
		return nil
	}
	label := strings.TrimSpace(strings.Join(args, " "))
	if err := config.SaveLabel(label); err != nil {
		return err
	}
	if label == "" {
		fmt.Println("✓ 已清除控制端标签")
		return nil
	}
	fmt.Printf("✓ 控制端标签: %s\n", label)
	return nil
}

func cmdID() error {
	id, err := transport.LoadOrCreateIdentity()
	if err != nil {
		return err
	}
	dir, _ := transport.ConfigDir()
	deviceID, err := transport.LoadOrCreateDeviceID()
	if err != nil {
		return err
	}
	fmt.Printf("device ID:  %s\nfingerprint: %s\nconfig dir:  %s\n", deviceID, id.Fingerprint, dir)
	return nil
}

func cmdLogs(ctx context.Context, args []string) error {
	fs := exitFlagSet("logs")
	target := fs.String("target", "", "pull from this device over the relay (omit to read local device log)")
	logType := fs.String("type", "", "filter: connect | exec | file")
	grep := fs.String("grep", "", "filter: substring of the detail field")
	since := fs.String("since", "", "filter: RFC3339 timestamp lower bound")
	limit := fs.Int("limit", 0, "keep only the last N matching events")
	service := fs.String("service", "", "server service: portal or relay (omit for device logs)")
	follow := fs.Bool("follow", false, "follow server logs (not yet supported)")
	fs.Parse(args)
	if *service != "" {
		if *service != "portal" && *service != "relay" {
			return fmt.Errorf("service must be portal or relay")
		}
		if *target != "" || *logType != "" || fs.NArg() != 0 {
			return fmt.Errorf("--service cannot be combined with --target, --type, or positional arguments")
		}
		if *follow {
			return fmt.Errorf("--follow is not yet supported for server logs")
		}
		duration := serverlog.DefaultSince
		if *since != "" {
			var err error
			duration, err = time.ParseDuration(*since)
			if err != nil || duration < 0 {
				return fmt.Errorf("--since must be a non-negative duration for server logs")
			}
		}
		n := *limit
		if n == 0 {
			n = serverlog.DefaultLimit
		}
		if n < 0 {
			return fmt.Errorf("--limit must be positive")
		}
		q := serverlog.Query{Service: *service, Since: duration, Limit: min(n, serverlog.MaxLimit), Grep: *grep}
		portalURL, err := config.Portal()
		if err != nil {
			return err
		}
		return fetchServerLogs(ctx, &http.Client{Transport: relayhttp.Shared(), Timeout: 30 * time.Second}, portalURL, os.Getenv("WANCTL_ADMIN_SECRET"), q, os.Stdout)
	}
	if *follow {
		return fmt.Errorf("--follow requires --service and is not yet supported")
	}

	return withDeviceOut(os.Stdout, func(out io.Writer) error {
		if *target != "" {
			return withClient(func(c *client.Client) error {
				return c.LogsTo(ctx, *target, *logType, *grep, *since, *limit, out)
			})
		}
		lg, err := eventlog.Open("events.jsonl")
		if err != nil {
			return err
		}
		f := eventlog.Filter{Type: *logType, Grep: *grep, Limit: *limit}
		if *since != "" {
			if ts, perr := time.Parse(time.RFC3339, *since); perr == nil {
				f.Since = ts
			}
		}
		events, err := lg.Read(f)
		if err != nil {
			return err
		}
		for _, e := range events {
			b, _ := json.Marshal(e)
			fmt.Fprintln(out, string(b))
		}
		return nil
	})
}

func fetchServerLogs(ctx context.Context, hc *http.Client, adminURL, secret string, q serverlog.Query, out io.Writer) error {
	resp, err := serverlog.Fetch(ctx, hc, adminURL, secret, q)
	if err != nil {
		return err
	}
	return serverlog.Format(out, resp)
}

func cmdRules(args []string) error {
	eng, err := policy.Open("rules.json", "")
	if err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list":
		rules := eng.List()
		fmt.Printf("policy rules: %d\n", len(rules))
		for i, r := range rules {
			scope := string(r.Scope)
			if r.Scope == policy.ScopeDir {
				scope = "dir:" + r.Dir
				if r.Kind != policy.KindExec && r.Kind != policy.KindExecElevated {
					scope = "dir:" + r.Pattern
				}
			}
			fmt.Printf("  [%d] %-5s %-30q %s\n", i, r.Kind, r.Pattern, scope)
		}
		return nil
	case "add":
		fs := exitFlagSet("rules add")
		kind := fs.String("kind", "exec", "exec | exec-elevated | read | write | logs | network.connect")
		pattern := fs.String("pattern", "", "exec: command prefix; file: directory; network.connect: exact host:port")
		dir := fs.String("dir", "", "for exec dir-scope: the working directory")
		fs.Parse(args)
		r := policy.Rule{Kind: policy.Kind(*kind), Pattern: *pattern, Scope: policy.ScopeGlobal}
		switch policy.Kind(*kind) {
		case policy.KindExec, policy.KindExecElevated:
			if *pattern == "" {
				return fmt.Errorf("%s rules require --pattern", *kind)
			}
			if *dir != "" {
				r.Scope = policy.ScopeDir
				r.Dir = *dir
			}
		case policy.KindRead, policy.KindWrite:
			if *pattern == "" {
				return fmt.Errorf("%s rules require --pattern", *kind)
			}
			r.Scope = policy.ScopeDir
		case policy.KindLogs:
			if *pattern != "" || *dir != "" {
				return fmt.Errorf("logs rules do not take --pattern or --dir")
			}
			r.Pattern = "*"
		case policy.KindNetworkConnect:
			if *dir != "" || fs.NArg() != 0 {
				return fmt.Errorf("network.connect requires only --pattern host:port")
			}
		default:
			return fmt.Errorf("invalid --kind %q (want exec|exec-elevated|read|write|logs|network.connect)", *kind)
		}
		if err := eng.Add(r); err != nil {
			return err
		}
		fmt.Println("rule added")
		return nil
	case "rm":
		if len(args) != 1 {
			return fmt.Errorf("usage: wanctl rules rm <index>")
		}
		var i int
		if _, err := fmt.Sscanf(args[0], "%d", &i); err != nil {
			return fmt.Errorf("invalid index %q", args[0])
		}
		if err := eng.Remove(i); err != nil {
			return fmt.Errorf("remove rule %d: %w", i, err)
		}
		fmt.Println("rule removed")
		return nil
	default:
		return fmt.Errorf("usage: wanctl rules [list|add|rm]")
	}
}

func cmdTrust(args []string) error {
	if len(args) > 0 && args[0] == "server" {
		fs := contFlagSet("trust server")
		target := fs.String("target", "", "canonical owner/device target")
		fingerprint := fs.String("fingerprint", "", "verified SHA256 device fingerprint")
		replace := fs.Bool("replace", false, "replace an existing pin after independent verification")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *target == "" || *fingerprint == "" {
			return fmt.Errorf("usage: wanctl trust server --target NS/DEV --fingerprint SHA256:... [--replace]")
		}
		return withClient(func(c *client.Client) error {
			canonical, err := c.PinServer(context.Background(), *target, *fingerprint, *replace)
			if err != nil {
				return err
			}
			invalidateClientd()
			fmt.Printf("pinned device %q identity %s\n", canonical, *fingerprint)
			return nil
		})
	}
	which := "clients"
	if len(args) > 0 {
		which = args[0]
	}
	file, label := "known_clients.json", "trusted controllers"
	if which == "servers" {
		file, label = "known_servers.json", "pinned devices"
	}
	store, err := transport.OpenStore(file)
	if err != nil {
		return err
	}
	peers := store.List()
	return withDeviceOut(os.Stdout, func(out io.Writer) error {
		fmt.Fprintf(out, "%s: %d\n", label, len(peers))
		for _, p := range peers {
			fmt.Fprintf(out, "  %-20s %s  (added %s)\n", p.Name, transport.ShortFingerprint(p.Fingerprint), p.Added.Format("2006-01-02"))
		}
		return nil
	})
}

func cmdPortalAdmins(args []string) error {
	admins, err := config.OpenPortalAdmins()
	if err != nil {
		return err
	}
	known, err := transport.OpenStore("known_clients.json")
	if err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "list":
		fingerprints := admins.List()
		fmt.Printf("portal admins: %d\n", len(fingerprints))
		for _, fp := range fingerprints {
			fmt.Println("  " + fp)
		}
		return nil
	case "add", "seed":
		fs := contFlagSet("portal-admins " + sub)
		raw := fs.String("fingerprints", "", "comma-separated SHA256 fingerprints")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *raw == "" && fs.NArg() > 0 {
			*raw = strings.Join(fs.Args(), ",")
		}
		fingerprints, err := config.ParsePortalFingerprints(*raw)
		if err != nil {
			return err
		}
		if len(fingerprints) == 0 {
			return fmt.Errorf("at least one fingerprint is required")
		}
		if err := admins.Add(fingerprints...); err != nil {
			return err
		}
		for _, fp := range fingerprints {
			if err := known.Add(fp, "portal"); err != nil {
				return err
			}
		}
		fmt.Printf("portal admins seeded: %d\n", len(fingerprints))
		return nil
	case "remove", "rm":
		if len(args) != 1 {
			return fmt.Errorf("usage: wanctl portal-admins remove <SHA256:fingerprint>")
		}
		if err := admins.Remove(args[0]); err != nil {
			return err
		}
		if err := known.Remove(args[0]); err != nil {
			_ = admins.Add(args[0])
			return err
		}
		fmt.Println("portal admin removed")
		return nil
	default:
		return fmt.Errorf("usage: wanctl portal-admins [list|add|remove]")
	}
}
