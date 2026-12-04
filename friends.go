package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"

	"wanctl/internal/protocol"
)

const friendsHelp = `wanctl friends subcommands:
  friends                         list friends and pending requests
  friends add <namespace>         send a friend request
  friends accept <namespace>      accept an incoming request
  friends decline <namespace>     decline an incoming request
  friends remove <namespace>      remove a friend and revoke shares in both directions`

const shareHelp = `wanctl share subcommands:
  share list
  share grant --device DEV --to NS [--manage]
  share manage --device DEV --to NS on|off
  share revoke --device DEV --to NS`

func cmdFriends(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return friendsList(ctx)
	}
	if isHelpFlag(args[0]) || args[0] == "help" {
		fmt.Println(friendsHelp)
		return nil
	}
	if len(args) != 2 {
		return fmt.Errorf("%s", friendsHelp)
	}
	peer := args[1]
	if args[0] == "add" {
		var result struct {
			Status string `json:"status"`
		}
		err := userRequest(ctx, http.MethodPost, "/u/friends/request", map[string]string{"namespace": peer}, &result)
		if isRelayError(err, http.StatusNotFound, "no-such-user") {
			return fmt.Errorf("对方还没注册 wanctl：%s", peer)
		}
		if err != nil {
			return err
		}
		if result.Status == "accepted" {
			fmt.Printf("✓ %s 也已请求添加你，现已成为好友\n", peer)
		} else {
			fmt.Printf("✓ 已向 %s 发送好友请求\n", peer)
		}
		return nil
	}
	action, ok := map[string]struct{ path, msg string }{
		"accept":  {"/u/friends/accept", "✓ 已接受 %s 的好友请求\n"},
		"decline": {"/u/friends/decline", "✓ 已拒绝 %s 的好友请求\n"},
		"remove":  {"/u/friends/remove", "✓ 已删除好友 %s，并撤销双方之间的所有设备共享\n"},
	}[args[0]]
	if !ok {
		return fmt.Errorf("unknown subcommand %q\n%s", args[0], friendsHelp)
	}
	if err := friendPost(ctx, action.path, peer); err != nil {
		return err
	}
	fmt.Printf(action.msg, peer)
	return nil
}

func friendPost(ctx context.Context, path, peer string) error {
	err := userRequest(ctx, http.MethodPost, path, map[string]string{"namespace": peer}, nil)
	if isRelayError(err, http.StatusNotFound, "no-such-friend") {
		return fmt.Errorf("没有匹配的好友关系或待处理请求：%s", peer)
	}
	return err
}

func friendsList(ctx context.Context) error {
	var result struct {
		Friends []protocol.Friend `json:"friends"`
	}
	if err := userRequest(ctx, http.MethodGet, "/u/friends", nil, &result); err != nil {
		return err
	}
	printFriendSection("好友", result.Friends, func(f protocol.Friend) bool { return f.Status == "accepted" })
	printFriendSection("待你接受", result.Friends, func(f protocol.Friend) bool { return f.Status == "pending" && f.Direction == "incoming" })
	printFriendSection("等待对方接受", result.Friends, func(f protocol.Friend) bool { return f.Status == "pending" && f.Direction == "outgoing" })
	return nil
}

func printFriendSection(title string, friends []protocol.Friend, include func(protocol.Friend) bool) {
	fmt.Println(title + "：")
	count := 0
	for _, friend := range friends {
		if !include(friend) {
			continue
		}
		fmt.Printf("  %-24s %s\n", friend.Namespace, friend.Since.Local().Format("2006-01-02 15:04"))
		count++
	}
	if count == 0 {
		fmt.Println("  (无)")
	}
}

func cmdShare(ctx context.Context, args []string) error {
	return dispatchSubcmd(args, shareHelp, func() error { return fmt.Errorf("%s", shareHelp) }, map[string]func([]string) error{
		"list": func(rest []string) error {
			if len(rest) != 0 {
				return fmt.Errorf("usage: wanctl share list")
			}
			return shareList(ctx)
		},
		"grant":  func(rest []string) error { return shareGrant(ctx, rest) },
		"manage": func(rest []string) error { return shareManage(ctx, rest) },
		"revoke": func(rest []string) error { return shareRevoke(ctx, rest) },
	})
}

func bindShareFlags(fs *flag.FlagSet) (device, to *string) {
	return fs.String("device", "", "device name"), fs.String("to", "", "friend namespace")
}

func shareGrant(ctx context.Context, args []string) error {
	fs := contFlagSet("share grant")
	device, to := bindShareFlags(fs)
	manage := fs.Bool("manage", false, "also let them administer the device (approvals, rules, mode)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *device == "" || *to == "" || fs.NArg() != 0 {
		return fmt.Errorf("usage: wanctl share grant --device DEV --to NS [--manage]")
	}
	var result struct {
		ID int `json:"id"`
	}
	err := userRequest(ctx, http.MethodPost, "/u/shares/grant", map[string]any{
		"device": *device, "grantee": *to, "manage": *manage,
	}, &result)
	if isRelayError(err, http.StatusForbidden, "not-friends") {
		return fmt.Errorf("%s 还不是你的好友；请先运行 `wanctl friends add %s`", *to, *to)
	}
	if err != nil {
		return err
	}
	fmt.Printf("✓ 已将设备 %s 共享给 %s（授权 #%d）。对方对这台设备的使用权限与你相同%s。解绑和撤销共享仍然只有你能做。\n",
		*device, *to, result.ID, manageSuffix(*manage))
	return nil
}

func shareManage(ctx context.Context, args []string) error {
	device, to, manage, err := parseShareManage(args)
	if err != nil {
		return err
	}
	if err := userRequest(ctx, http.MethodPost, "/u/shares/manage", map[string]any{
		"device": device, "grantee": to, "manage": manage,
	}, nil); err != nil {
		return err
	}
	if manage {
		fmt.Printf("✓ %s 现在可以管理设备 %s（审批、规则、模式）\n", to, device)
	} else {
		fmt.Printf("✓ %s 不再能管理设备 %s，仍然可以使用它\n", to, device)
	}
	return nil
}

func parseShareManage(args []string) (device, to string, manage bool, err error) {
	usage := fmt.Errorf("usage: wanctl share manage --device DEV --to NS on|off")
	fs := quietFlagSet("share manage")
	dev, grantee := bindShareFlags(fs)
	if err := fs.Parse(args); err != nil {
		return "", "", false, err
	}
	if *dev == "" || *grantee == "" || fs.NArg() != 1 {
		return "", "", false, usage
	}
	switch fs.Arg(0) {
	case "on":
		manage = true
	case "off":
		manage = false
	default:
		return "", "", false, usage
	}
	return *dev, *grantee, manage, nil
}

func manageLabel(manage bool) string {
	if manage {
		return "可管理"
	}
	return "仅使用"
}

func manageSuffix(manage bool) string {
	if manage {
		return "，并且可以管理这台设备（审批、规则、模式）"
	}
	return "，但不能管理这台设备（审批、规则、模式）"
}

func shareRevoke(ctx context.Context, args []string) error {
	fs := contFlagSet("share revoke")
	device, to := bindShareFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *device == "" || *to == "" || fs.NArg() != 0 {
		return fmt.Errorf("usage: wanctl share revoke --device DEV --to NS")
	}
	if err := userRequest(ctx, http.MethodPost, "/u/shares/revoke", map[string]string{
		"device": *device, "grantee": *to,
	}, nil); err != nil {
		return err
	}
	fmt.Printf("✓ 已撤销 %s 对设备 %s 的访问\n", *to, *device)
	return nil
}

func shareList(ctx context.Context) error {
	var result struct {
		Given []struct {
			ID      int    `json:"id"`
			Device  string `json:"device"`
			Grantee string `json:"grantee"`
			Manage  bool   `json:"manage"`
		} `json:"given"`
		Received []protocol.ReceivedShare `json:"received"`
	}
	if err := userRequest(ctx, http.MethodGet, "/u/shares", nil, &result); err != nil {
		return err
	}
	fmt.Println("我授出的共享：")
	if len(result.Given) == 0 {
		fmt.Println("  (无)")
	}
	for _, share := range result.Given {
		fmt.Printf("  %-20s -> %-20s %-8s (#%d)\n", share.Device, share.Grantee, manageLabel(share.Manage), share.ID)
	}
	fmt.Println("好友授给我的共享：")
	if len(result.Received) == 0 {
		fmt.Println("  (无)")
	}
	for _, share := range result.Received {
		fmt.Printf("  %-20s / %-20s %s\n", share.Owner, share.Device, manageLabel(share.Manage))
	}
	return nil
}
