package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"wanctl/internal/apppaths"
	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/transport"
)

// cmdSupervise runs the restart loop for the Windows Scheduled Task so exits
// and binary replacements restart automatically from the stable path.
func cmdSupervise(ctx context.Context, args []string) error {
	self, err := selfPath()
	if err != nil {
		return err
	}
	prof, _, err := apppaths.ActiveProfile()
	if err != nil {
		return err
	}
	if prof != "" {
		_ = os.Setenv(apppaths.EnvProfile, prof)
	}
	logf, _, err := openAgentLog()
	if err != nil {
		return err
	}
	defer logf.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	exitWithParent(cancel)
	agentArgs := []string{"agent", "--managed"}
	if prof != "" {
		agentArgs = append(agentArgs, "--profile", prof)
	}
	return superviseLoop(ctx, self, append(agentArgs, args...), logf)
}

func superviseLoop(ctx context.Context, self string, agentArgs []string, out io.Writer) error {
	for {
		cmd := exec.CommandContext(ctx, self, agentArgs...)
		cmd.Stdout = out
		cmd.Stderr = out
		err := cmd.Run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Fprintf(out, "wanctl supervisor: agent exited: %v; restarting in 3s\n", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// agentRunning checks liveness via the config-dir lock and removes agent.pid only
// when the recorded PID is provably dead (never when alive, to avoid racing startup).
func agentRunning() (int, bool) {
	pid, running := config.AgentRunning()
	if !running && pid > 0 && !processAlive(pid) {
		_ = config.RemovePID()
	}
	return pid, running
}

// cmdStart enrolls if needed, spawns the agent detached, and records its PID.
func cmdStart(ctx context.Context) error {
	if pid, running := agentRunning(); running {
		fmt.Printf("wanctl 服务已在运行 (pid %d)。停止用: wanctl stop\n", pid)
		return nil
	}
	if config.EnvOr("WANCTL_TOKEN", config.StoredToken()) == "" {
		if err := ensureEndpointsConfigured(); err != nil {
			return err
		}
		t, err := enrollForStart(ctx)
		if err != nil {
			return err
		}
		if err := config.SaveToken(t); err != nil {
			return fmt.Errorf("save token: %w", err)
		}
	}
	self, err := selfPath()
	if err != nil {
		return err
	}
	logf, logPath, err := openAgentLog()
	if err != nil {
		return err
	}
	defer logf.Close()

	prof, _, err := apppaths.ActiveProfile()
	if err != nil {
		return err
	}
	cmd := agentStartCommand(self, prof)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = detachSysProcAttr()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start agent: %w", err)
	}
	pid := cmd.Process.Pid // capture before Release() zeroes it
	if err := config.WritePID(pid); err != nil {
		return fmt.Errorf("write pid: %w", err)
	}
	_ = cmd.Process.Release()
	stopCmd := "wanctl stop"
	if prof != "" && prof != apppaths.DefaultProfile {
		stopCmd = fmt.Sprintf("wanctl --profile %s stop", prof)
	}
	fmt.Printf("✓ 服务已转后台 (pid %d)，日志: %s\n  停止用: %s\n", pid, logPath, stopCmd)
	return nil
}

func agentStartCommand(self, prof string) *exec.Cmd {
	agentArgs := []string{"agent"}
	if prof != "" {
		agentArgs = append(agentArgs, "--profile", prof)
	}
	cmd := selfCommand(self, agentArgs...)
	if prof != "" {
		cmd.Env = withEnvVar(os.Environ(), apppaths.EnvProfile, prof)
	}
	return cmd
}

func withEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, prefix+val)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+val)
	}
	return out
}

var enrollForStart = enroll

// localStatusLine summarizes local login and agent state without side effects.
func localStatusLine() string {
	credential := "未登录"
	if config.EnvOr("WANCTL_TOKEN", config.StoredToken()) != "" {
		credential = "已登录"
	}
	agent := "agent 未运行"
	if pid, running := config.AgentRunning(); running {
		agent = "agent 运行中"
		if pid > 0 {
			agent = fmt.Sprintf("agent 运行中 (pid %d)", pid)
		}
	}
	if prof, _, err := apppaths.ActiveProfile(); err == nil && prof != "" && prof != apppaths.DefaultProfile {
		return fmt.Sprintf("本机 [%s]: %s · %s", prof, credential, agent)
	}
	return fmt.Sprintf("本机: %s · %s", credential, agent)
}

var (
	terminateAgent   = terminatePID
	agentStopTimeout = 10 * time.Second
	agentStopPoll    = 50 * time.Millisecond
)

// cmdStop terminates the lock-holding agent and waits for the config-dir lock to release.
func cmdStop() error {
	recorded := config.ReadPID()
	pid, running := agentRunning()
	if !running {
		if recorded > 0 {
			fmt.Printf("wanctl 服务未在运行（agent.pid 里记的 %d 已失效%s）\n", recorded, staleNote(recorded))
			return nil
		}
		fmt.Println("wanctl 服务未在运行")
		return nil
	}
	if pid <= 0 {
		fmt.Println("wanctl 服务在运行,但没有记录 pid,无法从这里停止它。请停止启动它的那个服务(计划任务/systemd/launchd)")
		return nil
	}
	if err := terminateAgent(pid); err != nil {
		return fmt.Errorf("stop pid %d: %w", pid, err)
	}
	if !awaitAgentLockRelease(config.AgentRunning, agentStopTimeout, agentStopPoll, time.Sleep) {
		return fmt.Errorf("已向 agent (pid %d) 发出停止信号,但它在 %s 内没有释放 %s 的锁 —— 没有重启它,以免两个 agent 抢同一个配置目录。等它退出后再跑 wanctl start",
			pid, agentStopTimeout, configDirForMessage())
	}
	_ = config.RemovePID()
	fmt.Printf("✓ 已停止 wanctl 服务 (pid %d)\n", pid)
	return nil
}

func awaitAgentLockRelease(running func() (int, bool), timeout, poll time.Duration, sleep func(time.Duration)) bool {
	for waited := time.Duration(0); ; waited += poll {
		if _, held := running(); !held {
			return true
		}
		if waited >= timeout {
			return false
		}
		sleep(poll)
	}
}

func configDirForMessage() string {
	if dir, err := transport.ConfigDir(); err == nil {
		return dir
	}
	return "配置目录"
}

func staleNote(pid int) string {
	if processAlive(pid) {
		return "，该 pid 现在属于别的进程，不会去动它"
	}
	return "，已清理"
}

func cmdStatus(ctx context.Context, args []string) error {
	target, allProfiles, err := parseStatusFlags(args)
	if err != nil {
		return err
	}
	if allProfiles {
		if target != "" {
			return fmt.Errorf("--all-profiles cannot be combined with --target")
		}
		if apppaths.ActiveProfileOverride() != "" {
			return fmt.Errorf("--all-profiles cannot be combined with --profile")
		}
		return printAllProfilesStatus()
	}
	if target == "" {
		return printLocalStatus()
	}
	return withClient(func(c *client.Client) error {
		status, err := controllerStatus(ctx, c, target)
		if err != nil {
			return fmt.Errorf("remote device %q: %w", target, err)
		}
		return withDeviceOut(os.Stdout, func(out io.Writer) error {
			fmt.Fprintf(out, "● 远端设备 %s 在线，agent 运行中\n", target)
			if !status.Detailed {
				fmt.Fprintln(out, "  详情: 该设备版本较旧，无法报告 policy mode 或 agent 版本")
				return nil
			}
			fmt.Fprintf(out, "  Policy mode: %s\n", status.Mode)
			fmt.Fprintf(out, "  Agent 版本: %s\n", status.Version)
			return nil
		})
	})
}

func parseStatusArgs(args []string) (string, error) {
	target, allProfiles, err := parseStatusFlags(args)
	if err != nil {
		return "", err
	}
	if allProfiles {
		return "", fmt.Errorf("--all-profiles is not accepted here")
	}
	return target, nil
}

func parseStatusFlags(args []string) (target string, allProfiles bool, err error) {
	fs := quietFlagSet("status")
	t := fs.String("target", "", "device (NS/DEV or DEV)")
	all := fs.Bool("all-profiles", false, "show local status for all profiles")
	if err := fs.Parse(args); err != nil {
		return "", false, err
	}
	if fs.NArg() != 0 {
		return "", false, fmt.Errorf("usage: wanctl status [--target NS/DEV | --all-profiles]")
	}
	sawTarget := false
	for _, a := range args {
		if a == "--target" || a == "-target" || strings.HasPrefix(a, "--target=") || strings.HasPrefix(a, "-target=") {
			sawTarget = true
			break
		}
	}
	if sawTarget && strings.TrimSpace(*t) == "" {
		return "", false, fmt.Errorf("status target must not be empty")
	}
	return *t, *all, nil
}

func printLocalStatus() error {
	fmt.Println("本机 agent:")
	if prof, src, err := apppaths.ActiveProfile(); err == nil && prof != "" && prof != apppaths.DefaultProfile {
		fmt.Printf("  档案: %s (%s)\n", prof, src)
	}
	if pid, running := agentRunning(); running {
		fmt.Printf("● 运行中 (pid %d)\n", pid)
		if !canTerminatePID(pid) {
			fmt.Println("  托管: 由另一个账户运行（supervisor），本用户无法停止或重启它")
			fmt.Println("        升级后需以管理员/root 重启该服务才能生效")
		}
	} else {
		fmt.Println("○ 未运行（运行 `wanctl start` 启动）")
	}
	for _, k := range []string{"relay", "portal"} {
		fmt.Printf("  %s: %s\n", k, orDefault(settingValue(k), "未配置"))
	}
	if config.AutoUpdateEnabled() {
		fmt.Println("  自动更新: 开启")
	} else {
		fmt.Println("  自动更新: 关闭")
	}
	switch {
	case config.StoredToken() != "":
		fmt.Println("  凭证: 已登录")
	case os.Getenv("WANCTL_TOKEN") != "":
		fmt.Println("  凭证: 来自 WANCTL_TOKEN 环境变量")
	default:
		fmt.Println("  凭证: 未登录")
	}
	return nil
}

func printAllProfilesStatus() error {
	names, err := config.ListProfiles()
	if err != nil {
		return err
	}
	for i, name := range names {
		info, err := config.InspectProfile(name)
		if i > 0 {
			fmt.Println()
		}
		if err != nil {
			fmt.Printf("[profile: %s]\n  error: %v\n", name, err)
			continue
		}
		header := fmt.Sprintf("[profile: %s]", info.Name)
		if info.Active {
			header += " (active)"
		}
		fmt.Println(header)
		fmt.Printf("  目录: %s\n", info.Dir)
		if info.AgentRunning {
			if info.AgentPID > 0 {
				fmt.Printf("  agent: ● 运行中 (pid %d)\n", info.AgentPID)
			} else {
				fmt.Println("  agent: ● 运行中")
			}
		} else {
			fmt.Println("  agent: ○ 未运行")
		}
		fmt.Printf("  relay: %s\n", orDefault(info.Relay, "未配置"))
		fmt.Printf("  portal: %s\n", orDefault(info.Portal, "未配置"))
		if info.LoggedIn {
			fmt.Println("  凭证: 已登录")
		} else {
			fmt.Println("  凭证: 未登录")
		}
	}
	return nil
}

func cmdLogout() error {
	_ = cmdStop()
	if err := config.ClearToken(); err != nil {
		return err
	}
	invalidateClientd()
	fmt.Println("✓ 已登出（已清除本地凭证）")
	return nil
}
