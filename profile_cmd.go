package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"wanctl/internal/apppaths"
	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/relayhttp"
)

const profileHelp = `wanctl profile list                                  列出所有档案
wanctl profile create <name> [flags]                 新建隔离档案 (别名: add)
  --relay URL       中继地址
  --portal URL      门户地址
  --transport T     传输协议: ws 或 http
  --use             创建后立即设为当前活动档案
wanctl profile use <name>                            切换当前活动档案
wanctl profile show [name] [--json]                  查看档案详情
wanctl profile remove <name>                         删除档案 (别名: rm)`

func cmdProfile(args []string) error {
	return dispatchSubcmd(args, profileHelp, profileList, map[string]func([]string) error{
		"list":   func(rest []string) error { return profileListArgs(rest) },
		"ls":     func(rest []string) error { return profileListArgs(rest) },
		"create": profileCreate,
		"add":    profileCreate,
		"use":    profileUse,
		"remove": profileRemove,
		"rm":     profileRemove,
		"show":   profileShow,
	})
}

func profileListArgs(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: wanctl profile list")
	}
	return profileList()
}

func profileList() error {
	names, err := config.ListProfiles()
	if err != nil {
		return err
	}
	for _, name := range names {
		info, err := config.InspectProfile(name)
		if err != nil {
			fmt.Printf("  %-14s error: %v\n", name, err)
			continue
		}
		mark := " "
		if info.Active {
			mark = "*"
		}
		auth := "not logged in"
		if info.LoggedIn {
			auth = "logged-in"
		}
		agentState := "agent=stopped"
		if info.AgentRunning {
			if info.AgentPID > 0 {
				agentState = fmt.Sprintf("agent=running (pid %d)", info.AgentPID)
			} else {
				agentState = "agent=running"
			}
		}
		relay := orDefault(info.Relay, "(not set)")
		fmt.Printf("%s %-14s relay=%-32s %-14s %s\n", mark, info.Name, relay, auth, agentState)
	}
	return nil
}

func profileCreate(args []string) error {
	fs := contFlagSet("profile")
	relayURL := fs.String("relay", "", "relay URL for this profile")
	portalURL := fs.String("portal", "", "portal URL for this profile")
	tr := fs.String("transport", "", "transport for this profile: ws or http")
	useNow := fs.Bool("use", false, "switch active profile to the newly created profile")
	pos := parseAroundPositionals(fs, args)
	if len(pos) != 1 {
		return fmt.Errorf("usage: wanctl profile create <name> [--relay URL] [--portal URL] [--transport ws|http] [--use]")
	}
	name := pos[0]
	if err := apppaths.ValidateNewProfileName(name); err != nil {
		return err
	}
	if *relayURL != "" {
		if err := validateSetting("relay", *relayURL); err != nil {
			return err
		}
	}
	if *portalURL != "" {
		if err := validateSetting("portal", *portalURL); err != nil {
			return err
		}
	}
	if *tr != "" {
		if err := validateSetting("transport", *tr); err != nil {
			return err
		}
	}
	dir, err := config.CreateProfile(name, *relayURL, *portalURL, *tr)
	if err != nil {
		return err
	}
	if *useNow {
		if err := config.UseProfile(name); err != nil {
			return err
		}
		fmt.Printf("✓ 已创建并切换到档案 %q (%s)\n", name, dir)
		return nil
	}
	fmt.Printf("✓ 已创建档案 %q (%s)\n", name, dir)
	return nil
}

func profileUse(args []string) error {
	fs := contFlagSet("profile")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: wanctl profile use <name>")
	}
	name := fs.Arg(0)
	if err := config.UseProfile(name); err != nil {
		return err
	}
	if env := os.Getenv(apppaths.EnvProfile); env != "" && env != name {
		fmt.Fprintf(os.Stderr, "注意: 环境变量 %s=%s 仍会覆盖已切换的档案\n", apppaths.EnvProfile, env)
	}
	fmt.Printf("✓ 当前活动档案已切换为 %q\n", name)
	return nil
}

func profileRemove(args []string) error {
	fs := contFlagSet("profile")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: wanctl profile remove <name>")
	}
	name := fs.Arg(0)
	if err := config.RemoveProfile(name); err != nil {
		return err
	}
	fmt.Printf("✓ 已删除档案 %q\n", name)
	return nil
}

func profileShow(args []string) error {
	fs := contFlagSet("profile")
	jsonOut := fs.Bool("json", false, "output profile details as JSON")
	pos := parseAroundPositionals(fs, args)
	if len(pos) > 1 {
		return fmt.Errorf("usage: wanctl profile show [name] [--json]")
	}
	var name string
	if len(pos) == 1 {
		name = pos[0]
	} else {
		var err error
		name, _, err = apppaths.ActiveProfile()
		if err != nil {
			return err
		}
	}
	info, err := config.InspectProfile(name)
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(info)
	}
	activeLine := "no"
	if info.Active {
		activeLine = fmt.Sprintf("yes (%s)", info.ActiveSource)
	}
	loginLine := "not logged in"
	if info.LoggedIn {
		loginLine = "logged-in"
	}
	agentLine := "stopped"
	if info.AgentRunning {
		if info.AgentPID > 0 {
			agentLine = fmt.Sprintf("running (pid %d)", info.AgentPID)
		} else {
			agentLine = "running"
		}
	}
	fmt.Printf("profile:   %s\n", info.Name)
	fmt.Printf("active:    %s\n", activeLine)
	fmt.Printf("dir:       %s\n", info.Dir)
	fmt.Printf("relay:     %s\n", orDefault(info.Relay, "(not set)"))
	fmt.Printf("portal:    %s\n", orDefault(info.Portal, "(not set)"))
	fmt.Printf("transport: %s\n", orDefault(info.Transport, "(default)"))
	fmt.Printf("proxy:     %s\n", orDefault(info.Proxy, "(unset)"))
	fmt.Printf("telemetry: %s\n", orDefault(info.Telemetry, "off"))
	fmt.Printf("relay_node:%s\n", " "+orDefault(info.RelayNode, "auto"))
	fmt.Printf("login:     %s\n", loginLine)
	fmt.Printf("agent:     %s\n", agentLine)
	if info.DeviceID != "" {
		fmt.Printf("device_id: %s\n", info.DeviceID)
	}
	return nil
}

type profilePeersResult struct {
	info config.ProfileInfo
	view client.Peers
	err  error
}

func cmdPeersAllProfiles(ctx context.Context) error {
	names, err := config.ListProfiles()
	if err != nil {
		return err
	}
	results := make([]profilePeersResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		info, err := config.InspectProfile(name)
		if err != nil {
			results[i] = profilePeersResult{info: config.ProfileInfo{Name: name}, err: err}
			continue
		}
		if !info.LoggedIn || info.Relay == "" {
			results[i] = profilePeersResult{info: info}
			continue
		}
		wg.Add(1)
		go func(idx int, p config.ProfileInfo) {
			defer wg.Done()
			qctx := ctx
			var cancel context.CancelFunc
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				qctx, cancel = context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
			}
			tr := relayhttp.New(nil)
			tr.SetProxyFunc(config.ProfileProxyFunc(p.Proxy))
			defer tr.CloseIdleConnections()
			c := client.NewWith(nil, nil, p.Relay, p.Token, p.Transport)
			c.SetHTTPTransport(tr)
			view, err := c.PeersAndShared(qctx)
			results[idx] = profilePeersResult{info: p, view: view, err: err}
		}(i, info)
	}
	wg.Wait()

	return withDeviceOut(os.Stdout, func(out io.Writer) error {
		for i, res := range results {
			if i > 0 {
				fmt.Fprintln(out)
			}
			fmt.Fprintf(out, "[profile: %s]\n", res.info.Name)
			if res.err != nil {
				fmt.Fprintf(out, "  error: %v\n", res.err)
				continue
			}
			if !res.info.LoggedIn {
				fmt.Fprintln(out, "  (not logged in)")
				continue
			}
			if res.info.Relay == "" {
				fmt.Fprintln(out, "  (no relay configured)")
				continue
			}
			if len(res.view.Devices) == 0 && len(res.view.Shared) == 0 {
				fmt.Fprintln(out, "  no devices online for this token")
				continue
			}
			if len(res.view.Devices) == 0 {
				fmt.Fprintln(out, "  no devices of your own are online")
			}
			for _, d := range res.view.Devices {
				if alias := res.view.Aliases[d]; alias != "" {
					fmt.Fprintf(out, "  %s  (%s)\n", d, alias)
				} else {
					fmt.Fprintf(out, "  %s\n", d)
				}
			}
			if len(res.view.Shared) > 0 {
				fmt.Fprint(out, sharedPeerLines(res.view.Shared))
			}
		}
		return nil
	})
}
