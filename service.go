package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf16"

	"wanctl/internal/apppaths"
	"wanctl/internal/config"
)

// cmdService installs, removes, or inspects the OS-native autostart unit for `wanctl agent`.
func cmdService(ctx context.Context, args []string) error {
	action := "status"
	if len(args) > 0 {
		action = args[0]
	}
	self, err := resolvedSelfPath()
	if err != nil {
		return fmt.Errorf("locate wanctl binary: %w", err)
	}

	switch action {
	case "install":
		if config.EnvOr("WANCTL_TOKEN", config.StoredToken()) == "" {
			return fmt.Errorf("not logged in yet — run `wanctl start` (device) or `wanctl login` first so the service has a token")
		}
		fs := contFlagSet("service install")
		name := fs.String("name", "", "device name to bake into the unit (default: hostname, resolved at every start)")
		portalFPs := fs.String("portal-fps", "", "comma-separated portal admin fingerprints the agent must trust")
		mode := fs.String("mode", "", "policy mode to bake in; omit so the persisted mode (and portal switches) win")
		relay := fs.String("relay", "", "relay URL to bake into the unit (default: the currently configured relay)")
		tr := fs.String("transport", "", "transport to bake into the unit: ws or http (default: the currently configured transport)")
		proxy := fs.String("proxy", "", "outbound proxy URL to bake into the unit (http://, https://, socks5://, socks5h://, or none)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		relayURL := *relay
		if relayURL == "" {
			if relayURL, err = config.Relay(); err != nil {
				return fmt.Errorf("the unit needs a relay URL baked in (service managers don't read your shell profile): %w", err)
			}
		}
		proxyVal := *proxy
		if proxyVal == "" {
			proxyVal = os.Getenv("WANCTL_PROXY")
		}
		if proxyVal != "" {
			if err := config.ValidateProxy(proxyVal); err != nil {
				return err
			}
		}
		prof, _, err := apppaths.ActiveProfile()
		if err != nil {
			return err
		}
		extra, err := serviceAgentArgs(*name, *portalFPs, *mode, relayURL, orDefault(*tr, config.Transport()))
		if err != nil {
			return err
		}
		if err := serviceInstallWithOptions(self, extra, proxyVal, prof); err != nil {
			return err
		}
		warnMissingPortalTrust(*portalFPs)
		return nil
	case "uninstall", "remove":
		return serviceUninstall()
	case "status":
		return serviceStatus()
	default:
		return fmt.Errorf("usage: wanctl service install|uninstall|status")
	}
}

// serviceAgentArgs validates and formats `wanctl agent` flags baked into the OS
// unit (omitting --mode by default so persisted/portal mode switches survive restarts).
func serviceAgentArgs(name, portalFPs, mode, relay, transport string) ([]string, error) {
	if relay == "" {
		return nil, fmt.Errorf("--relay: the unit needs a relay URL baked in")
	}
	if hasControlChar(relay) {
		return nil, fmt.Errorf("--relay: must not contain control characters")
	}
	var extra []string
	if name != "" {
		if hasControlChar(name) {
			return nil, fmt.Errorf("--name: must not contain control characters")
		}
		extra = append(extra, "--name", name)
	}
	if portalFPs != "" {
		if _, err := config.ParsePortalFingerprints(portalFPs); err != nil {
			return nil, fmt.Errorf("--portal-fps: %w", err)
		}
		extra = append(extra, "--portal-fps", portalFPs)
	}
	if mode != "" {
		if mode != "normal" && mode != "bypass" {
			return nil, fmt.Errorf("--mode: want normal or bypass, got %q", mode)
		}
		extra = append(extra, "--mode", mode)
	}
	extra = append(extra, "--relay", relay)
	if transport != "" {
		if transport != "ws" && transport != "http" {
			return nil, fmt.Errorf("--transport: want ws or http, got %q", transport)
		}
		extra = append(extra, "--transport", transport)
	}
	return extra, nil
}

// serviceAgentArgsWithProxy builds agent args with an optional --proxy flag
// without altering the 5-argument serviceAgentArgs signature.
func serviceAgentArgsWithProxy(name, portalFPs, mode, relay, transport, proxy string) ([]string, error) {
	extra, err := serviceAgentArgs(name, portalFPs, mode, relay, transport)
	if err != nil {
		return nil, err
	}
	if proxy != "" {
		if hasControlChar(proxy) {
			return nil, fmt.Errorf("--proxy: must not contain control characters")
		}
		if err := config.ValidateProxy(proxy); err != nil {
			return nil, err
		}
		extra = append(extra, "--proxy", proxy)
	}
	return extra, nil
}

// serviceAgentArgsWithProfile appends --profile <profile> to agent args when
// profile is non-empty without altering the 5-argument serviceAgentArgs signature.
func serviceAgentArgsWithProfile(extra []string, profile string) ([]string, error) {
	out := append([]string(nil), extra...)
	if profile == "" {
		return out, nil
	}
	if hasControlChar(profile) {
		return nil, fmt.Errorf("--profile: must not contain control characters")
	}
	if err := apppaths.ValidateProfileName(profile); err != nil {
		return nil, err
	}
	for _, a := range out {
		if a == "--profile" || a == "-profile" || strings.HasPrefix(a, "--profile=") || strings.HasPrefix(a, "-profile=") {
			return out, nil
		}
	}
	return append(out, "--profile", profile), nil
}

func hasControlChar(s string) bool { return strings.IndexFunc(s, unicode.IsControl) >= 0 }

func warnMissingPortalTrust(portalFPs string) {
	if portalFPs != "" {
		return
	}
	admins, err := config.OpenPortalAdmins()
	if err != nil || len(admins.List()) > 0 {
		return
	}
	fmt.Fprintln(os.Stderr, "wanctl: warning — no portal admin fingerprint is configured on this device.")
	fmt.Fprintln(os.Stderr, "  The portal cannot open a console session here, so approving this device's")
	fmt.Fprintln(os.Stderr, "  pairings or requests from the web UI will fail with a 502.")
	fmt.Fprintln(os.Stderr, "  Fix: wanctl service install --portal-fps SHA256:...")
	fmt.Fprintln(os.Stderr, "  The fingerprint is the portal's `identity:` line, also present in")
	fmt.Fprintln(os.Stderr, "  portal_admins.json on any already-working device.")
}

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

var launchctlRun = func(args ...string) (string, error) { return run("launchctl", args...) }

// --- Linux: systemd user unit ---

func linuxUnitPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "systemd", "user", "wanctl.service"), nil
}

// systemdArgs renders arguments for an ExecStart line. systemd expands %
// specifiers and splits on whitespace unless an argument is quoted, and raw
// line breaks would terminate the directive and allow unit-line injection.
func systemdArgs(extra []string) string {
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", `\r`, "\n", `\n`)
	var b strings.Builder
	for _, a := range extra {
		b.WriteByte(' ')
		a = strings.ReplaceAll(a, "%", "%%")
		if a == "" || strings.ContainsAny(a, " \t\r\n\"'\\") {
			b.WriteByte('"')
			b.WriteString(esc.Replace(a))
			b.WriteByte('"')
			continue
		}
		b.WriteString(a)
	}
	return b.String()
}

func systemdEnvLine(key, val string) (string, error) {
	if hasControlChar(key) || hasControlChar(val) || strings.ContainsAny(key+val, "\r\n") {
		return "", fmt.Errorf("systemd environment %s must not contain control or newline characters", key)
	}
	esc := strings.NewReplacer("%", "%%", `\`, `\\`, `"`, `\"`)
	return fmt.Sprintf("Environment=\"%s=%s\"\n", key, esc.Replace(val)), nil
}

func systemdUnitBody(self string, extra []string, proxyVal string) (string, error) {
	return systemdUnitBodyWithProfile(self, extra, proxyVal, "")
}

func systemdUnitBodyWithProfile(self string, extra []string, proxyVal, profile string) (string, error) {
	if hasControlChar(self) {
		return "", fmt.Errorf("executable path must not contain control characters")
	}
	args, err := serviceAgentArgsWithProfile(extra, profile)
	if err != nil {
		return "", err
	}
	var envLines strings.Builder
	if proxyVal != "" {
		if err := config.ValidateProxy(proxyVal); err != nil {
			return "", err
		}
		line, err := systemdEnvLine("WANCTL_PROXY", proxyVal)
		if err != nil {
			return "", err
		}
		envLines.WriteString(line)
	}
	if profile != "" {
		line, err := systemdEnvLine(apppaths.EnvProfile, profile)
		if err != nil {
			return "", err
		}
		envLines.WriteString(line)
	}
	return fmt.Sprintf(`[Unit]
Description=wanctl agent (remote device control)
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=%s agent --managed%s
%sRestart=always
RestartSec=3

[Install]
WantedBy=default.target
`, self, systemdArgs(args), envLines.String()), nil
}

func linuxInstall(self string, extra []string) error {
	return linuxInstallWithOptions(self, extra, "", "")
}

func linuxInstallWithProxy(self string, extra []string, proxyVal string) error {
	return linuxInstallWithOptions(self, extra, proxyVal, "")
}

func linuxInstallWithOptions(self string, extra []string, proxyVal, profile string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("systemctl not found; this auto-installer needs systemd. Run `%s agent` from your own init/supervisor instead", self)
	}
	unit, err := linuxUnitPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		return err
	}
	body, err := systemdUnitBodyWithProfile(self, extra, proxyVal, profile)
	if err != nil {
		return err
	}
	if err := os.WriteFile(unit, []byte(body), 0o644); err != nil {
		return err
	}
	if _, err := run("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}
	if out, err := run("systemctl", "--user", "enable", "--now", "wanctl.service"); err != nil {
		return fmt.Errorf("enable wanctl.service: %v\n%s", err, out)
	}
	if u, e := user.Current(); e == nil {
		if _, err := run("loginctl", "enable-linger", u.Username); err != nil {
			fmt.Fprintf(os.Stderr, "note: `loginctl enable-linger %s` failed (%v); the service still runs while you're logged in. Run it as root for boot-without-login: sudo loginctl enable-linger %s\n", u.Username, err, u.Username)
		}
	}
	fmt.Printf("✓ installed systemd user service → %s\n  status: systemctl --user status wanctl\n  logs:   journalctl --user -u wanctl -f\n", unit)
	return nil
}

func linuxUninstall() error {
	run("systemctl", "--user", "disable", "--now", "wanctl.service")
	if unit, err := linuxUnitPath(); err == nil {
		os.Remove(unit)
		run("systemctl", "--user", "daemon-reload")
	}
	fmt.Println("✓ removed systemd user service")
	return nil
}

func linuxStatus() error {
	out, _ := run("systemctl", "--user", "is-active", "wanctl.service")
	unit, _ := linuxUnitPath()
	installed := "no"
	if _, err := os.Stat(unit); err == nil {
		installed = unit
	}
	fmt.Printf("service (systemd --user): installed=%s active=%s\n", installed, out)
	return nil
}

// --- macOS: launchd LaunchAgent ---

const macLabel = "com.wanctl.agent"

func macPlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", macLabel+".plist"), nil
}

func macPlistBody(self string, extra []string, logPath, proxyVal string) (string, error) {
	return macPlistBodyWithProfile(self, extra, logPath, proxyVal, "")
}

func macPlistBodyWithProfile(self string, extra []string, logPath, proxyVal, profile string) (string, error) {
	if hasControlChar(self) || hasControlChar(logPath) {
		return "", fmt.Errorf("plist paths must not contain control characters")
	}
	args, err := serviceAgentArgsWithProfile(extra, profile)
	if err != nil {
		return "", err
	}
	var extraXML strings.Builder
	for _, a := range args {
		extraXML.WriteString("\n    <string>" + xmlEscape(a) + "</string>")
	}
	var envEntries strings.Builder
	if proxyVal != "" {
		if hasControlChar(proxyVal) {
			return "", fmt.Errorf("--proxy: must not contain control characters")
		}
		if err := config.ValidateProxy(proxyVal); err != nil {
			return "", err
		}
		fmt.Fprintf(&envEntries, "    <key>WANCTL_PROXY</key>\n    <string>%s</string>\n", xmlEscape(proxyVal))
	}
	if profile != "" {
		fmt.Fprintf(&envEntries, "    <key>%s</key>\n    <string>%s</string>\n", xmlEscape(apppaths.EnvProfile), xmlEscape(profile))
	}
	var envXML string
	if envEntries.Len() > 0 {
		envXML = fmt.Sprintf("  <key>EnvironmentVariables</key>\n  <dict>\n%s  </dict>\n", envEntries.String())
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>agent</string>
    <string>--managed</string>%s
  </array>
%s  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, macLabel, xmlEscape(self), extraXML.String(), envXML, xmlEscape(logPath), xmlEscape(logPath)), nil
}

func macInstall(self string, extra []string) error {
	return macInstallWithOptions(self, extra, "", "")
}

func macInstallWithProxy(self string, extra []string, proxyVal string) error {
	return macInstallWithOptions(self, extra, proxyVal, "")
}

func macInstallWithOptions(self string, extra []string, proxyVal, profile string) error {
	plist, err := macPlistPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		return err
	}
	logPath, _ := config.LogPath()
	body, err := macPlistBodyWithProfile(self, extra, logPath, proxyVal, profile)
	if err != nil {
		return err
	}
	if err := os.WriteFile(plist, []byte(body), 0o644); err != nil {
		return err
	}
	launchctlRun("unload", plist)
	if out, err := launchctlRun("load", "-w", plist); err != nil {
		return fmt.Errorf("launchctl load: %v\n%s", err, out)
	}
	fmt.Printf("✓ installed launchd agent → %s\n  status: launchctl list | grep %s\n  logs:   tail -f %s\n", plist, macLabel, logPath)
	return nil
}

func macUninstall() error {
	if plist, err := macPlistPath(); err == nil {
		launchctlRun("unload", "-w", plist)
		os.Remove(plist)
	}
	fmt.Println("✓ removed launchd agent")
	return nil
}

func macStatus() error {
	plist, _ := macPlistPath()
	installed := "no"
	if _, err := os.Stat(plist); err == nil {
		installed = plist
	}
	out, _ := launchctlRun("list")
	active := "no"
	if strings.Contains(out, macLabel) {
		active = "yes"
	}
	fmt.Printf("service (launchd): installed=%s loaded=%s\n", installed, active)
	return nil
}

// --- Windows: scheduled task ---

const winTaskName = "WanctlAgent"

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// winTaskXML renders an unelevated per-user logon task using conhost --headless
// (keeps desktop session without a visible console window), no battery/time caps,
// and __supervise for restart-on-exit.
func winTaskXML(user, conhost, self string, extra []string) string {
	args := fmt.Sprintf(`--headless "%s" __supervise`, self)
	for _, a := range extra {
		args += ` "` + strings.ReplaceAll(a, `"`, `\"`) + `"`
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>wanctl agent (remote device control)</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>%[1]s</UserId>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>%[1]s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%[2]s</Command>
      <Arguments>%[3]s</Arguments>
    </Exec>
  </Actions>
</Task>
`, xmlEscape(user), xmlEscape(conhost), xmlEscape(args))
}

// utf16File encodes s as UTF-16LE with BOM for schtasks /xml.
func utf16File(s string) []byte {
	units := utf16.Encode([]rune(s))
	b := make([]byte, 2, 2+2*len(units))
	b[0], b[1] = 0xFF, 0xFE
	for _, u := range units {
		b = append(b, byte(u), byte(u>>8))
	}
	return b
}

func winInstall(self string, extra []string) error {
	return winInstallWithOptions(self, extra, "", "")
}

func winInstallWithProxy(self string, extra []string, proxyVal string) error {
	return winInstallWithOptions(self, extra, proxyVal, "")
}

func winTaskXMLWithProfile(user, conhost, self string, extra []string, profile string) (string, error) {
	args, err := serviceAgentArgsWithProfile(extra, profile)
	if err != nil {
		return "", err
	}
	return winTaskXML(user, conhost, self, args), nil
}

func winInstallWithOptions(self string, extra []string, proxyVal, profile string) error {
	args, err := serviceAgentArgsWithProfile(extra, profile)
	if err != nil {
		return err
	}
	if proxyVal != "" {
		if hasControlChar(proxyVal) {
			return fmt.Errorf("--proxy: must not contain control characters")
		}
		if err := config.ValidateProxy(proxyVal); err != nil {
			return err
		}
		args = append(args, "--proxy", proxyVal)
	}
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("current user: %w", err)
	}
	conhost := filepath.Join(orDefault(os.Getenv("SystemRoot"), `C:\Windows`), "System32", "conhost.exe")
	f, err := os.CreateTemp("", "wanctl-task-*.xml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(utf16File(winTaskXML(u.Username, conhost, self, args)))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write task definition: %w", err)
	}
	if out, err := run("schtasks", "/create", "/tn", winTaskName, "/xml", f.Name(), "/f"); err != nil {
		return fmt.Errorf("schtasks create: %v\n%s\n(if an existing %s task was installed from an elevated prompt, run this from one too)", err, out, winTaskName)
	}
	run("schtasks", "/run", "/tn", winTaskName)
	fmt.Printf("✓ installed scheduled task %q (runs at logon + started now)\n  status: schtasks /query /tn %s\n", winTaskName, winTaskName)
	return nil
}

func winUninstall() error {
	run("schtasks", "/end", "/tn", winTaskName)
	if out, err := run("schtasks", "/delete", "/tn", winTaskName, "/f"); err != nil {
		return fmt.Errorf("schtasks delete: %v\n%s", err, out)
	}
	fmt.Println("✓ removed scheduled task")
	return nil
}

func winStatus() error {
	out, err := run("schtasks", "/query", "/tn", winTaskName)
	if err != nil {
		fmt.Println("service (scheduled task): installed=no")
		return nil
	}
	fmt.Printf("service (scheduled task %q):\n%s\n", winTaskName, out)
	return nil
}

// --- dispatch by OS ---

func serviceInstall(self string, extra []string) error {
	return serviceInstallWithOptions(self, extra, "", "")
}

func serviceInstallWithProxy(self string, extra []string, proxyVal string) error {
	return serviceInstallWithOptions(self, extra, proxyVal, "")
}

func serviceInstallWithOptions(self string, extra []string, proxyVal, profile string) error {
	switch runtime.GOOS {
	case "linux":
		return linuxInstallWithOptions(self, extra, proxyVal, profile)
	case "darwin":
		return macInstallWithOptions(self, extra, proxyVal, profile)
	case "windows":
		return winInstallWithOptions(self, extra, proxyVal, profile)
	case "android":
		return androidServiceUnsupported(self)
	}
	return fmt.Errorf("`wanctl service` is not supported on %s; run `%s agent` from your own supervisor", runtime.GOOS, self)
}

func serviceUninstall() error {
	switch runtime.GOOS {
	case "linux":
		return linuxUninstall()
	case "darwin":
		return macUninstall()
	case "windows":
		return winUninstall()
	case "android":
		return fmt.Errorf("nothing to uninstall: Android never had a wanctl service (see `wanctl service install`)")
	}
	return fmt.Errorf("not supported on %s", runtime.GOOS)
}

func serviceStatus() error {
	switch runtime.GOOS {
	case "linux":
		return linuxStatus()
	case "darwin":
		return macStatus()
	case "windows":
		return winStatus()
	case "android":
		fmt.Println("service: not applicable on Android (no user-installable service manager)")
		fmt.Println("  use `wanctl status` for the detached agent started by `wanctl start`")
		return nil
	}
	return fmt.Errorf("not supported on %s", runtime.GOOS)
}
