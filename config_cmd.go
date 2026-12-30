package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/transport"
)

// cmdConfig shows or edits persisted settings (flag > env > config > build default).
func cmdConfig(args []string) error {
	return dispatchSubcmd(args, configHelp, configShow, map[string]func([]string) error{
		"set":   configSet,
		"unset": configUnset,
	})
}

const configHelp = `wanctl config                      查看生效配置与来源
wanctl config set key=value ...    持久化设置 (relay / portal / transport / release_base / auto_update / telemetry / proxy / relay_node / lan_direct / clientd)
wanctl config unset key ...        删除持久化设置

例:
  wanctl config set relay=https://relay.example.com portal=https://portal.example.com
  wanctl config set transport=ws
  wanctl config set release_base=https://your-relay.example.com/dl
  wanctl config set auto_update=off
  wanctl config set telemetry=on
  wanctl config set proxy=socks5h://127.0.0.1:1080
  wanctl config set relay_node=ls
  wanctl config set lan_direct=off
  wanctl config set clientd=on
  wanctl config unset transport

优先级: 命令行 flag > 环境变量 > 这里的配置 > 编译期默认值。`

var configKeys = []string{"relay", "portal", "transport", "release_base", "auto_update", "telemetry", "proxy", "relay_node", "lan_direct", "clientd"}

type kv struct{ k, v string }

func configShow() error {
	for _, k := range configKeys {
		var v, source string
		if k == "proxy" {
			v, source = config.ProxySetting()
		} else {
			v, source = config.Setting(k)
		}
		if v == "" {
			fmt.Printf("%-12s = (未设置)\n", k)
			continue
		}
		note := source
		if stored := config.StoredSetting(k); stored != "" && stored != v {
			note += fmt.Sprintf("，覆盖了配置文件里的 %s", stored)
		}
		fmt.Printf("%-12s = %s  (%s)\n", k, v, note)
	}
	if dir := config.SettingsDir(); dir != "" {
		fmt.Printf("配置目录: %s\n", dir)
	}
	return nil
}

func configSet(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wanctl config set key=value ...\n%s", configHelp)
	}
	var pending []kv
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return fmt.Errorf("want key=value, got %q", a)
		}
		if err := validateSetting(k, v); err != nil {
			return err
		}
		pending = append(pending, kv{k, v})
	}
	// Validate every pair before writing so a bad entry never leaves partial state.
	var telemetryChanged *bool
	for _, p := range pending {
		if p.k == "telemetry" {
			enabled := p.v == "on"
			if err := config.SaveTelemetryPref(enabled, time.Now().UTC()); err != nil {
				return err
			}
			telemetryChanged = &enabled
			fmt.Printf("✓ %s = %s\n", p.k, p.v)
			continue
		}
		if err := config.SaveSetting(p.k, p.v); err != nil {
			return err
		}
		fmt.Printf("✓ %s = %s\n", p.k, p.v)
	}
	warnEnvShadow(pending)
	if telemetryChanged != nil {
		syncTelemetryAfterConfigSet(*telemetryChanged)
	}
	return nil
}

func configUnset(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wanctl config unset key ...")
	}
	for _, k := range args {
		if !config.KnownSetting(k) {
			return fmt.Errorf("unknown setting %q (known: %s)", k, strings.Join(configKeys, ", "))
		}
		if err := config.RemoveSetting(k); err != nil {
			return err
		}
		fmt.Printf("✓ 已删除 %s\n", k)
	}
	return nil
}

func validateSetting(key, value string) error {
	switch key {
	case "relay", "portal", "release_base":
		u, err := url.Parse(value)
		if err != nil || u.Host == "" {
			return fmt.Errorf("%s: %q is not a URL", key, value)
		}
		schemes := "http/https"
		okScheme := u.Scheme == "http" || u.Scheme == "https"
		if key == "relay" {
			schemes = "http/https/ws/wss"
			okScheme = okScheme || u.Scheme == "ws" || u.Scheme == "wss"
		}
		if !okScheme {
			return fmt.Errorf("%s: scheme %q not supported (want %s)", key, u.Scheme, schemes)
		}
		return nil
	case "transport":
		if value != "ws" && value != "http" {
			return fmt.Errorf("transport: want ws or http, got %q", value)
		}
		return nil
	case "auto_update", "clientd":
		if value != "on" && value != "off" {
			return fmt.Errorf("%s: want on or off, got %q", key, value)
		}
		return nil
	case "telemetry":
		if value != "on" && value != "off" {
			return fmt.Errorf("telemetry: want on or off, got %q", value)
		}
		return nil
	case "proxy":
		return config.ValidateProxy(value)
	case "relay_node":
		return config.ValidateRelayNode(value)
	case "lan_direct":
		return config.ValidateLANDirect(value)
	default:
		return fmt.Errorf("unknown setting %q (known: %s)", key, strings.Join(configKeys, ", "))
	}
}

func syncTelemetryAfterConfigSet(enabled bool) {
	env := os.Getenv("WANCTL_TELEMETRY")
	if env == "off" {
		return
	}
	relayURL, relayErr := config.Relay()
	token := config.EnvOr("WANCTL_TOKEN", config.StoredToken())
	if relayErr != nil || token == "" {
		if enabled {
			fmt.Fprintln(os.Stderr, "注意: 尚未登录或未配置 relay，历史遥测将在下次联机后上传。")
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if env == "" {
		pref, ok := config.StoredTelemetryPref()
		updatedAt := time.Now().UTC()
		if ok && !pref.UpdatedAt.IsZero() {
			updatedAt = pref.UpdatedAt
		}
		if err := client.PushTelemetryPref(ctx, nil, relayURL, token, enabled, updatedAt); err != nil {
			fmt.Fprintf(os.Stderr, "注意: 同步遥测偏好到云端失败（已保存在本地）: %v\n", err)
		}
	}
	if !enabled || !config.TelemetryEnabled() {
		return
	}
	deviceID, _ := transport.LoadOrCreateDeviceID()
	uploaded, err := client.FlushMetrics(ctx, nil, relayURL, token, deviceID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "注意: 历史遥测上传失败（已保留本地队列，将在下次联机时重试）: %v\n", err)
		return
	}
	if uploaded > 0 {
		fmt.Printf("✓ 已上传 %d 条历史遥测记录\n", uploaded)
	}
}

func warnEnvShadow(pending []kv) {
	envKey := map[string]string{
		"clientd": "WANCTL_CLIENTD",
		"relay":   "WANCTL_RELAY", "portal": "WANCTL_PORTAL",
		"transport": "WANCTL_TRANSPORT", "release_base": "WANCTL_RELEASE_BASE",
		"auto_update": "WANCTL_AUTO_UPDATE", "telemetry": "WANCTL_TELEMETRY",
		"proxy": "WANCTL_PROXY", "relay_node": "WANCTL_RELAY_NODE", "lan_direct": "WANCTL_LAN_DIRECT",
	}
	for _, p := range pending {
		if ev := os.Getenv(envKey[p.k]); ev != "" && ev != p.v {
			fmt.Fprintf(os.Stderr, "注意: 环境变量 %s=%s 仍会覆盖刚保存的值\n", envKey[p.k], ev)
		}
	}
}

// ensureEndpointsConfigured ensures relay and portal resolve before enroll/login,
// discovering relay from portal when possible or prompting on an interactive TTY.
func ensureEndpointsConfigured() error {
	_, relayErr := config.Relay()
	portal, portalErr := config.Portal()
	if relayErr != nil && portalErr == nil {
		if err := discoverRelayFromPortal(portal); err != nil {
			if runtime.GOOS == "android" {
				return err
			}
			fmt.Printf("未能从门户自动发现中继（%v），改为手动配置。\n", err)
		} else {
			relayErr = nil
		}
	}
	if relayErr == nil && portalErr == nil {
		return nil
	}
	if runtime.GOOS == "android" {
		return fmt.Errorf("还没配置门户地址：在登录对话框里填写门户地址后重试")
	}
	if !stdioIsTerminal() || promptSuppressed() {
		return errNoInstanceConfigured()
	}
	in := bufio.NewReader(os.Stdin)
	if relayErr != nil {
		if err := askInstance(in, os.Stdout); err != nil {
			return err
		}
		_, portalErr = config.Portal()
	}
	if portalErr != nil {
		v, err := promptSetting(in, os.Stdout, "portal", "Portal URL (e.g. https://portal.example.com): ")
		if err != nil {
			return err
		}
		if err := configSet([]string{"portal=" + v}); err != nil {
			return err
		}
	}
	if dir := config.SettingsDir(); dir != "" {
		fmt.Printf("Settings saved in %s\n", dir)
	}
	return nil
}

func discoverRelayFromPortal(portal string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	inst, err := client.DiscoverInstance(ctx, portal)
	if err != nil {
		return err
	}
	if err := config.SaveSetting("relay", inst.Relay); err != nil {
		return err
	}
	fmt.Printf("✓ 从门户发现中继 %s，已保存\n", inst.Relay)
	// Persist transport only if non-default and not already overridden locally.
	if inst.Transport != "" && inst.Transport != config.DefaultTransport &&
		config.StoredSetting("transport") == "" && os.Getenv("WANCTL_TRANSPORT") == "" {
		if err := config.SaveSetting("transport", inst.Transport); err != nil {
			return err
		}
	}
	return nil
}

func promptSetting(in *bufio.Reader, out io.Writer, key, prompt string) (string, error) {
	for tries := 0; tries < 3; tries++ {
		fmt.Fprint(out, prompt)
		line, err := in.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("read input: %w", err)
		}
		v := strings.TrimSpace(line)
		if v == "" {
			return "", fmt.Errorf("cancelled; configure it later with `wanctl config set %s=...`", key)
		}
		if err := validateSetting(key, v); err != nil {
			fmt.Fprintln(out, err.Error())
			continue
		}
		return v, nil
	}
	return "", fmt.Errorf("three invalid answers; configure it with `wanctl config set %s=...`", key)
}
