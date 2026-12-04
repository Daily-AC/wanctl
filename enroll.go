package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"wanctl/internal/client"
	"wanctl/internal/config"
)

// enroll opens the portal /enroll page, reads the pasted one-time code, and exchanges it for a token.
func enroll(ctx context.Context) (string, error) {
	portal, err := config.Portal()
	if err != nil {
		return "", err
	}
	enrollURL := strings.TrimRight(portal, "/") + "/enroll"

	fmt.Println("正在将本设备授权到 wanctl 空间…")
	fmt.Printf("→ 浏览器打开: %s （浏览器登录后会显示一次性授权 code）\n", enrollURL)
	openBrowser(enrollURL)

	fmt.Print("输入授权 code: ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	code := strings.TrimSpace(line)
	if code == "" {
		return "", fmt.Errorf("未输入 code")
	}
	return exchange(ctx, code)
}

// exchange trades a one-time enrollment code at the relay and seeds the returned portal identity.
func exchange(ctx context.Context, code string) (string, error) {
	relay, err := relayBase()
	if err != nil {
		return "", err
	}
	fmt.Println("正在验证…")
	en, err := client.ExchangeCode(ctx, relay, code)
	if err != nil {
		return "", err
	}
	return applyEnrollment(en), nil
}

func applyEnrollment(en client.Enrollment) string {
	fmt.Printf("✓ 已绑定到空间 \"%s\"\n", en.Namespace)
	seedPortalAdmin(en.PortalFP)
	return en.Token
}

// seedPortalAdmin trusts the portal identity returned during enrollment only,
// printing it for visual comparison against the enroll page.
func seedPortalAdmin(fp string) {
	if fp == "" {
		return
	}
	admins, err := config.OpenPortalAdmins()
	if err != nil {
		fmt.Fprintf(os.Stderr, "! 无法打开门户管理员列表: %v\n", err)
		return
	}
	if admins.Contains(fp) {
		return
	}
	if err := admins.Add(fp); err != nil {
		fmt.Fprintf(os.Stderr, "! 信任门户身份失败: %v\n  网页控制台将连不上本机，可稍后手动执行: wanctl portal-admins add %s\n", err, fp)
		return
	}
	fmt.Printf("✓ 已信任门户身份 %s\n  （请核对它与授权网页上显示的一致）\n", fp)
}

// cmdLogin saves a namespace token locally without starting the device agent.
func cmdLogin(ctx context.Context, args []string) error {
	fs := exitFlagSet("login")
	code := fs.String("code", "", "exchange this enrollment code instead of prompting for one;\n"+
		"\tfor front-ends that ran the browser step themselves (the Android app)")
	fs.Parse(args)

	if os.Getenv("WANCTL_TOKEN") != "" {
		fmt.Println("已通过 WANCTL_TOKEN 环境变量提供凭证；如需重新授权，先 unset 该变量再运行 wanctl login。")
		printLoginNextSteps()
		return nil
	}
	if config.StoredToken() != "" {
		fmt.Println("(覆盖已存在的本地凭证)")
	}
	if err := ensureEndpointsConfigured(); err != nil {
		return err
	}
	var t string
	var err error
	if trimmed := strings.TrimSpace(*code); trimmed != "" {
		t, err = exchange(ctx, trimmed)
	} else {
		t, err = enroll(ctx)
	}
	if err != nil {
		return err
	}
	if err := config.SaveToken(t); err != nil {
		return fmt.Errorf("save token: %w", err)
	}
	dir, _ := config.TokenPath()
	fmt.Printf("✓ 凭证已保存到 %s\n", dir)
	printLoginNextSteps()
	return nil
}

func printLoginNextSteps() {
	fmt.Println("login 只保存登录凭证，不会启动本机的受控服务。")
	fmt.Println("  控制其他设备：wanctl peers 查看设备，再用 wanctl exec / push / pull。")
	fmt.Println("  让本机上线供远程控制：wanctl start。")
	if runtime.GOOS != "android" {
		fmt.Println("  让系统管理本机受控服务、登录后自动启动：wanctl service install。")
	}
	fmt.Println("  完整命令：wanctl help；查看某条命令：wanctl help <command>。")
}

func openBrowser(url string) {
	var cmd string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		cmd, args = "open", []string{url}
	case "windows":
		cmd, args = "cmd", []string{"/c", "start", url}
	case "android":
		cmd, args = "am", []string{"start", "-a", "android.intent.action.VIEW", "-d", url}
	default:
		cmd, args = "xdg-open", []string{url}
	}
	_ = exec.Command(cmd, args...).Start()
}
