package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"wanctl/internal/apppaths"
	"wanctl/internal/config"
	"wanctl/internal/relayhttp"
	wanrelease "wanctl/internal/release"
)

// buildVersion is injected at release link time via -ldflags -X main.buildVersion.
var buildVersion = "dev"

// cmdUpdate replaces the running binary with a signed release, stopping and
// restarting a running agent (or delegating root-owned directory swaps to sudo).
func cmdUpdate(ctx context.Context, args []string) error {
	fs := exitFlagSet("update")
	noRestart := fs.Bool("no-restart", false, "internal: skip daemon stop/start (used by the sudo-elevated phase)")
	fetchAPK := fs.String("fetch-apk", "", "download and verify the Android APK into this directory, print its path, and exit;\n"+
		"\tused by the Android app, which installs it through the system package installer")
	fs.Parse(args)
	if fs.NArg() > 1 {
		return fmt.Errorf("用法: wanctl update [选项] [version]")
	}
	requested := fs.Arg(0)
	if fs.NArg() == 1 {
		if err := wanrelease.ValidateVersion(requested); err != nil {
			return err
		}
		if *fetchAPK != "" {
			return fmt.Errorf("--fetch-apk 不支持指定版本")
		}
		if requested == buildVersion {
			fmt.Printf("已在运行 wanctl %s，无需安装。\n", requested)
			return nil
		}
	}
	if *fetchAPK != "" {
		return fetchAndroidAPK(ctx, *fetchAPK)
	}

	self, err := resolvedSelfPath()
	if err != nil {
		return fmt.Errorf("locate self: %w", err)
	}
	dir := filepath.Dir(self)

	// Check APK layout before writability so Android doesn't fall into splitUpdateViaSudo.
	if runningFromAPK(self) {
		return errAPKSelfUpdate
	}
	if !canWriteDir(dir) {
		return splitUpdateViaSudo(ctx, self, requested)
	}

	bases, err := updateSourcesForVersion(requested)
	if err != nil {
		if requested != "" {
			return fmt.Errorf("无法安装指定版本 %s；没有可尝试的发布来源: %w", requested, err)
		}
		return err
	}
	got, err := fetchUpdateVersion(ctx, bases, dir, runtime.GOOS, runtime.GOARCH, buildVersion, requested)
	if err != nil {
		return err
	}
	if requested != "" {
		if cmp, err := wanrelease.CompareVersions(requested, buildVersion); err == nil && cmp < 0 {
			fmt.Printf("警告：这是降级（%s 到 %s）。若 auto_update=on 且此版本不是最新稳定版，下次自动检查会重新安装最新稳定版。\n", buildVersion, requested)
		}
	}
	tmp, version := got.path, got.version
	defer os.Remove(tmp)

	if err := os.Chmod(tmp, 0o755); err != nil {
		return fmt.Errorf("chmod new binary: %w", err)
	}

	// Capture agent liveness before the swap so controller-only hosts never start an agent.
	plan := planUpdateRestart(*noRestart)
	if err := applyUpdateStop(plan); err != nil {
		return err
	}
	if err := replaceBinary(tmp, self); err != nil {
		return fmt.Errorf("replace binary at %s: %w", self, err)
	}
	tmp = ""

	fmt.Printf("✓ 已安装 wanctl %s: %s\n", version, self)
	reportPATHShadow(self)
	return applyUpdateRestart(ctx, self, plan, version)
}

var errAPKSelfUpdate = fmt.Errorf(
	"这个 wanctl 由安卓 APK 分发，无法自我升级：APK 里的 lib 目录是系统只读的，" +
		"而 app 能写的目录 Android 一律禁止 exec。请在 wanctl 应用里点「检查更新」，" +
		"或从门户「下载安装」页下载新 APK 安装。")

func updateSources() ([]string, error) { return updateSourcesForVersion("") }

// updateSourcesForVersion returns signed release base URLs in priority order
// (release base, relay /dl mirror, and exact GitHub tag when requested).
func updateSourcesForVersion(requested string) ([]string, error) {
	var bases []string
	if requested != "" {
		if err := wanrelease.ValidateVersion(requested); err != nil {
			return nil, err
		}
		if strings.Contains(requested, "-beta.") {
			bases = append(bases, "https://github.com/Daily-AC/wanctl/releases/download/"+requested)
		}
	}
	if base := config.ReleaseBase(); base != "" {
		base = strings.TrimRight(base, "/")
		if requested != "" && strings.HasSuffix(base, "/releases/latest/download") {
			base = strings.TrimSuffix(base, "/latest/download") + "/download/" + requested
		}
		if len(bases) == 0 || bases[0] != base {
			bases = append(bases, base)
		}
	}
	relay, relayErr := config.Relay()
	if relayErr == nil {
		mirror := strings.TrimRight(relay, "/") + "/dl"
		if !slices.Contains(bases, mirror) {
			bases = append(bases, mirror)
		}
	}
	if requested != "" {
		official := "https://github.com/Daily-AC/wanctl/releases/download/" + requested
		if !slices.Contains(bases, official) {
			bases = append(bases, official)
		}
	}
	if len(bases) == 0 {
		return nil, fmt.Errorf("no release source: set WANCTL_RELEASE_BASE, or configure a relay whose /dl mirror serves releases (%w)", relayErr)
	}
	return bases, nil
}

type updateFetch struct {
	path    string
	version string
}

// overSources tries each base until one succeeds or returns ErrUpToDate.
func overSources(bases []string, attempt func(base string) (updateFetch, error)) (updateFetch, error) {
	var last error
	for _, base := range bases {
		got, err := attempt(base)
		if err == nil || errors.Is(err, wanrelease.ErrUpToDate) {
			return got, err
		}
		last = err
	}
	if last == nil {
		last = fmt.Errorf("no release source configured")
	}
	return updateFetch{}, last
}

func fetchUpdateVersion(ctx context.Context, bases []string, dir, goos, goarch, current, requested string) (updateFetch, error) {
	var failures []error
	got, err := overSources(bases, func(base string) (updateFetch, error) {
		fmt.Printf("正在验证 %s 的签名发布清单 …\n", base)
		path, version, err := downloadSignedVersion(ctx, base, dir, goos, goarch, current, requested)
		if err != nil && requested != "" {
			failures = append(failures, fmt.Errorf("%s: %w", base, err))
		}
		return updateFetch{path: path, version: version}, err
	})
	if err != nil && requested != "" {
		return updateFetch{}, fmt.Errorf("无法安装指定版本 %s，没有来源提供它:\n%w", requested, errors.Join(failures...))
	}
	return got, err
}

func runningFromAPK(self string) bool { return runtime.GOOS == "android" && isAPKPath(self) }

// isAPKPath matches Android's read-only /data/app/.../lib/<abi>/lib*.so layout.
func isAPKPath(self string) bool {
	if !strings.HasPrefix(self, "/data/app/") {
		return false
	}
	return filepath.Base(filepath.Dir(filepath.Dir(self))) == "lib"
}

// fetchAndroidAPK downloads and verifies the matching ABI APK, printing only
// its path to stdout (or nothing when already up to date).
func fetchAndroidAPK(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare %s: %w", dir, err)
	}
	bases, err := updateSources()
	if err != nil {
		return err
	}
	got, err := overSources(bases, func(base string) (updateFetch, error) {
		fmt.Fprintf(os.Stderr, "正在验证 %s 的签名发布清单 …\n", base)
		path, version, err := downloadSignedUpdate(ctx, base, dir, "android", wanrelease.APKArch(runtime.GOARCH), buildVersion)
		return updateFetch{path: path, version: version}, err
	})
	if err != nil {
		if errors.Is(err, wanrelease.ErrUpToDate) {
			fmt.Fprintf(os.Stderr, "已是最新版本 (%s)\n", buildVersion)
			return nil
		}
		return err
	}
	tmp, version := got.path, got.version
	final := filepath.Join(dir, "wanctl-"+version+".apk")
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("place APK: %w", err)
	}
	if err := os.Chmod(final, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "✓ 已下载并验签 wanctl %s\n", version)
	fmt.Println(final)
	return nil
}

func canWriteDir(dir string) bool {
	f, err := os.CreateTemp(dir, ".wanctl-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}

// splitUpdateViaSudo stops the user daemon, runs `sudo wanctl update --no-restart`
// for the binary swap, and restarts the daemon as the original user.
func splitUpdateViaSudo(ctx context.Context, self, requested string) error {
	if runtime.GOOS == "windows" {
		return fmt.Errorf("升级 %s 需要管理员权限。请用「以管理员身份运行」打开终端再跑 wanctl update", self)
	}
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return fmt.Errorf("升级 %s 需要 root 权限,但本机找不到 sudo。请用 root 身份直接跑: wanctl update", self)
	}

	plan := planUpdateRestart(false)
	if err := applyUpdateStop(plan); err != nil {
		return err
	}

	fmt.Printf("wanctl: %s 需要 sudo 才能替换,请在下方提示输入密码 …\n", filepath.Dir(self))
	args := []string{self, "update", "--no-restart"}
	if requested != "" {
		args = append(args, requested)
	}
	cmd := exec.CommandContext(ctx, sudo, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sudo wanctl update: %w", err)
	}
	if out, err := exec.Command(self, "version").Output(); err == nil {
		return applyUpdateRestart(ctx, self, plan, strings.TrimSpace(string(out)))
	}
	return applyUpdateRestart(ctx, self, plan)
}

type updateRestartPlan struct {
	stopDetached      bool
	restartDetached   bool
	restartManagedPID int
}

// planUpdateRestart restarts an agent only when the config-dir lock proves one
// was already running (never starting an agent on a controller-only host).
func planUpdateRestart(noRestart bool) updateRestartPlan {
	pid, running := agentRunning()
	return planUpdateRestartWithLiveness(noRestart, pid, running)
}

func planUpdateRestartWithLiveness(noRestart bool, pid int, alive bool) updateRestartPlan {
	if noRestart || !alive {
		return updateRestartPlan{}
	}
	// Guard pid > 0 so an unrecorded pid (0) never matches an absent ManagedPID (0).
	if pid > 0 && config.ManagedPID() == pid {
		return updateRestartPlan{restartManagedPID: pid}
	}
	return updateRestartPlan{stopDetached: true, restartDetached: true}
}

func applyUpdateStop(plan updateRestartPlan) error {
	if !plan.stopDetached {
		return nil
	}
	fmt.Println("正在停止后台 agent …")
	if err := cmdStop(); err != nil {
		return fmt.Errorf("stop daemon: %w", err)
	}
	return nil
}

func applyUpdateRestart(ctx context.Context, self string, plan updateRestartPlan, expectedVersion ...string) error {
	switch {
	case plan.restartDetached:
		fmt.Println("正在重启后台 agent …")
		if err := cmdStart(ctx); err != nil {
			return fmt.Errorf("restart daemon: %w", err)
		}
		return nil
	case plan.restartManagedPID > 0:
		fmt.Println("正在通过原 supervisor 重启 agent …")
		return restartManagedAgent(self, plan.restartManagedPID, expectedVersion...)
	default:
		return nil
	}
}

const (
	managedRestartAttempts = 20
	managedRestartPoll     = time.Second
)

type managedRestartResult int

const (
	managedRestartReplaced managedRestartResult = iota
	managedRestartStopped
	managedRestartStuck
)

// restartManagedAgent asks a supervisor-owned agent to exit and verifies that a
// new live PID replaces it (performing one macOS launchd recovery if eligible).
func restartManagedAgent(self string, pid int, expectedVersion ...string) error {
	if !canTerminatePID(pid) {
		return fmt.Errorf(`新二进制已装好,但运行中的 agent (pid %d) 属于另一个账户(由 supervisor 托管),当前用户无权终止它 —— 旧版本仍在服务。
请以管理员/root 重启那个服务,例如:
  Windows 计划任务  Stop-ScheduledTask -TaskName WanctlAgent; Start-ScheduledTask -TaskName WanctlAgent
  systemd           sudo systemctl restart <unit>
  launchd           sudo launchctl kickstart -k system/<label>`, pid)
	}
	if err := scheduleManagedRestart(self, pid); err != nil {
		return fmt.Errorf("restart supervised agent: %w", err)
	}
	result := awaitManagedRestart(pid, processAlive, config.ReadPID, managedRestartAttempts, managedRestartPoll, time.Sleep)
	if result == managedRestartReplaced {
		fmt.Println("✓ agent 已重启,新版本生效")
		return nil
	}

	var snapshot launchdSnapshot
	if managedRestartGOOS == "darwin" {
		snapshot = inspectLaunchd()
		if launchdRecoveryEligible(snapshot, self) {
			recovered, err := recoverLaunchdAndAwait(snapshot, func() managedRestartResult {
				return awaitManagedRestart(pid, processAlive, config.ReadPID, managedRestartAttempts, managedRestartPoll, time.Sleep)
			})
			if err != nil {
				return fmt.Errorf("旧 agent 重启失败，自动恢复 launchd 也失败: %w\n请手动运行:\n  %s\n%s", err, launchdRecoveryCommand(snapshot), launchdDiagnostic(snapshot))
			}
			if recovered == managedRestartReplaced {
				if err := verifyManagedRestartVersion(self, expectedVersion); err != nil {
					return fmt.Errorf("%w\n请手动运行:\n  %s\n%s", err, launchdRecoveryCommand(snapshot), launchdDiagnostic(snapshot))
				}
				version := "这次更新"
				if len(expectedVersion) > 0 && expectedVersion[0] != "" {
					version = "wanctl " + expectedVersion[0]
				}
				fmt.Printf("✓ agent 已重启,%s 生效（已自动恢复 launchd 一次）\n", version)
				return nil
			}
			return fmt.Errorf(`旧 agent (pid %d) 在自动恢复 launchd 后仍未接上新 agent。
请手动运行:
  %s
然后用 wanctl status 确认 pid 变了
%s`, pid, launchdRecoveryCommand(snapshot), launchdDiagnostic(snapshot))
		}
	}

	extra := ""
	if managedRestartGOOS == "darwin" {
		extra = "\n" + launchdDiagnostic(snapshot)
	}
	wait := time.Duration(managedRestartAttempts) * managedRestartPoll
	if result == managedRestartStopped {
		return fmt.Errorf("旧 agent (pid %d) 已停止,但 %s 内没有新 agent 接上 —— 这台机器现在没有 agent 在跑。\n如果它由「登录时触发」的任务托管,重新登录或手动启动该服务;或者跑 wanctl start 先把它拉起来%s",
			pid, wait, extra)
	}
	return fmt.Errorf("旧 agent (pid %d) 在 %s 后仍在运行,新二进制没有生效。\n手动重启它托管的服务,然后用 wanctl status 确认 pid 变了%s",
		pid, wait, extra)
}

func verifyManagedRestartVersion(self string, expected []string) error {
	if len(expected) == 0 || expected[0] == "" {
		return nil
	}
	out, err := exec.Command(self, "version").Output()
	if err != nil {
		return fmt.Errorf("新 agent 已接上,但无法核对 wanctl 版本 %s: %w", expected[0], err)
	}
	if got := strings.TrimSpace(string(out)); got != expected[0] {
		return fmt.Errorf("新 agent 已接上,但版本是 %s，不是这次更新的 %s", got, expected[0])
	}
	return nil
}

func awaitManagedRestart(oldPID int, alive func(int) bool, currentPID func() int, attempts int, poll time.Duration, sleep func(time.Duration)) managedRestartResult {
	for attempt := 0; ; attempt++ {
		if pid := currentPID(); pid > 0 && pid != oldPID && alive(pid) {
			return managedRestartReplaced
		}
		if attempt >= attempts {
			break
		}
		sleep(poll)
	}
	if alive(oldPID) {
		return managedRestartStuck
	}
	return managedRestartStopped
}

func managedRestartCommand(self string, pid int, prof string) *exec.Cmd {
	args := []string{"__restart-managed"}
	if prof != "" {
		args = append(args, "--profile", prof)
	}
	args = append(args, strconv.Itoa(pid))
	cmd := selfCommand(self, args...)
	if prof != "" {
		cmd.Env = withEnvVar(os.Environ(), apppaths.EnvProfile, prof)
	}
	return cmd
}

func scheduleManagedRestart(self string, pid int) error {
	prof, _, err := apppaths.ActiveProfile()
	if err != nil {
		return err
	}
	cmd := managedRestartCommand(self, pid, prof)
	cmd.SysProcAttr = detachSysProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func cmdRestartManaged(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("internal managed restart expects one pid")
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid <= 0 {
		return fmt.Errorf("invalid managed agent pid %q", args[0])
	}
	time.Sleep(time.Second)
	live, running := agentRunning()
	if !running || live != pid || config.ManagedPID() != pid {
		return nil
	}
	return terminatePID(pid)
}

// pathShadow returns the PATH entry that shadows self, or "" when self wins or no bare wanctl resolves.
func pathShadow(self string) string {
	found, lookErr := exec.LookPath("wanctl")
	if lookErr != nil && !errors.Is(lookErr, exec.ErrDot) {
		return ""
	}
	selfInfo, err := os.Stat(self)
	if err != nil {
		return ""
	}
	foundInfo, err := os.Stat(found)
	if err != nil || os.SameFile(selfInfo, foundInfo) {
		return ""
	}
	return found
}

func reportPATHShadow(self string) {
	other := pathShadow(self)
	if other == "" {
		return
	}
	fmt.Fprintf(os.Stderr,
		"提示: 升级的是 %s,但 PATH 上先命中的是 %s —— 直接敲 `wanctl` 仍会跑到那一个。\n"+
			"  先看看它是什么:  %s --version\n"+
			"  确认是旧版后自行删除,或把 %s 排到 PATH 前面。\n",
		self, other, other, filepath.Dir(self))
}

func selectSignedUpdate(ctx context.Context, base, goos, goarch, currentVersion, requested string) (wanrelease.Manifest, wanrelease.Artifact, error) {
	manifestRaw, err := fetchLimited(ctx, base+"/"+wanrelease.ManifestName, wanrelease.MaxManifestSize)
	if err != nil {
		return wanrelease.Manifest{}, wanrelease.Artifact{}, err
	}
	signatureRaw, err := fetchLimited(ctx, base+"/"+wanrelease.SignatureName, 4096)
	if err != nil {
		return wanrelease.Manifest{}, wanrelease.Artifact{}, err
	}
	manifest, err := wanrelease.VerifyManifest(manifestRaw, signatureRaw, wanrelease.TrustedPublicKeys)
	if err != nil {
		return wanrelease.Manifest{}, wanrelease.Artifact{}, fmt.Errorf("verify release manifest: %w", err)
	}
	var artifact wanrelease.Artifact
	if requested == "" {
		artifact, err = wanrelease.Select(manifest, goos, goarch, currentVersion)
	} else {
		artifact, err = wanrelease.SelectExact(manifest, goos, goarch, requested)
	}
	if err != nil {
		return wanrelease.Manifest{}, wanrelease.Artifact{}, err
	}
	return manifest, artifact, nil
}

func checkSignedUpdate(ctx context.Context, base, goos, goarch, currentVersion string) (string, error) {
	manifest, _, err := selectSignedUpdate(ctx, base, goos, goarch, currentVersion, "")
	if err != nil {
		return "", err
	}
	return manifest.Version, nil
}

func downloadSignedUpdate(ctx context.Context, base, dir, goos, goarch, currentVersion string) (string, string, error) {
	return downloadSignedVersion(ctx, base, dir, goos, goarch, currentVersion, "")
}

func fetchReleaseResponse(ctx context.Context, url string, timeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// Use relayhttp.Shared() so CDN-throttled TLS-over-TCP links reuse the tuned relay transport.
	resp, err := (&http.Client{Transport: relayhttp.Shared(), Timeout: timeout}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &updateHTTPError{URL: url, Status: resp.Status, StatusCode: resp.StatusCode}
	}
	return resp, nil
}

func downloadSignedVersion(ctx context.Context, base, dir, goos, goarch, currentVersion, requested string) (string, string, error) {
	manifest, artifact, err := selectSignedUpdate(ctx, base, goos, goarch, currentVersion, requested)
	if err != nil {
		return "", "", err
	}
	resp, err := fetchReleaseResponse(ctx, base+"/"+artifact.Name, 5*time.Minute)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.ContentLength > artifact.Size {
		return "", "", fmt.Errorf("artifact content length %d exceeds signed size %d", resp.ContentLength, artifact.Size)
	}
	f, err := os.CreateTemp(dir, "wanctl-update-*.tmp")
	if err != nil {
		return "", "", fmt.Errorf("create tempfile in %s: %w", dir, err)
	}
	if err := wanrelease.VerifyArtifact(resp.Body, f, artifact); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", "", fmt.Errorf("verify downloaded %s: %w", artifact.Name, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", "", fmt.Errorf("sync downloaded artifact: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	return f.Name(), manifest.Version, nil
}

func fetchLimited(ctx context.Context, url string, limit int64) ([]byte, error) {
	resp, err := fetchReleaseResponse(ctx, url, time.Minute)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("fetch %s: response too large", url)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("fetch %s: response too large", url)
	}
	return raw, nil
}

type updateHTTPError struct {
	URL, Status string
	StatusCode  int
}

func (e *updateHTTPError) Error() string { return fmt.Sprintf("fetch %s: %s", e.URL, e.Status) }
