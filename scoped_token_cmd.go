package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"wanctl/internal/protocol"
)

const scopedTokenHelp = `wanctl scoped-token subcommands:
  scoped-token create --device DEV --command CMD [--days N] [--label TEXT]
  scoped-token list
  scoped-token revoke ID`

func cmdScopedToken(ctx context.Context, args []string) error {
	return dispatchSubcmd(args, scopedTokenHelp, nil, map[string]func([]string) error{
		"create": func(rest []string) error { return scopedTokenCreate(ctx, rest) },
		"list": func(rest []string) error {
			if len(rest) != 0 {
				return fmt.Errorf("usage: wanctl scoped-token list")
			}
			return scopedTokenList(ctx)
		},
		"revoke": func(rest []string) error { return scopedTokenRevoke(ctx, rest) },
	})
}

func scopedTokenCreate(ctx context.Context, args []string) error {
	fs := contFlagSet("scoped-token create")
	device := fs.String("device", "", "device of yours the token may use")
	command := fs.String("command", "", "the one command it may run, exactly as the shell will see it")
	days := fs.Int("days", protocol.ScopedDefaultDays, fmt.Sprintf("lifetime in days (1-%d)", protocol.ScopedMaxDays))
	label := fs.String("label", "", "a note for yourself about who holds it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *device == "" || *command == "" || fs.NArg() != 0 {
		return fmt.Errorf("usage: wanctl scoped-token create --device DEV --command CMD [--days N] [--label TEXT]")
	}
	var result struct {
		Token string               `json:"token"`
		Info  protocol.ScopedToken `json:"info"`
	}
	err := userRequest(ctx, http.MethodPost, "/u/scoped-tokens", map[string]any{
		"device": *device, "command": *command, "label": *label, "days": *days,
	}, &result)
	if err != nil {
		return err
	}
	// Only the token goes to stdout so `T=$(wanctl scoped-token create ...)` captures just the secret.
	fmt.Println(result.Token)
	fmt.Fprintf(os.Stderr, "Scoped token #%d for device %s, valid until %s. Shown once; it cannot be recovered.\n"+
		"It can run exactly this and nothing else:\n  %s\n"+
		"Use it:  WANCTL_TOKEN=<token> wanctl exec --target %s --oneshot -- %s\n"+
		"The device's own rules and pairing still apply to it. Revoke:  wanctl scoped-token revoke %d\n",
		result.Info.ID, result.Info.Device, result.Info.ExpiresAt.Local().Format("2006-01-02"), result.Info.Command,
		result.Info.Device, strconv.Quote(result.Info.Command), result.Info.ID)
	return nil
}

func scopedTokenList(ctx context.Context) error {
	var result struct {
		Tokens []protocol.ScopedToken `json:"tokens"`
	}
	if err := userRequest(ctx, http.MethodGet, "/u/scoped-tokens", nil, &result); err != nil {
		return err
	}
	if len(result.Tokens) == 0 {
		fmt.Println("(no scoped tokens)")
		return nil
	}
	for _, t := range result.Tokens {
		state := "valid until " + t.ExpiresAt.Local().Format("2006-01-02")
		switch {
		case t.RevokedAt != nil:
			state = "revoked"
		case time.Now().After(t.ExpiresAt):
			state = "expired"
		}
		label := ""
		if t.Label != "" {
			label = "  [" + t.Label + "]"
		}
		fmt.Printf("#%-4d %-18s %s  device %s%s\n", t.ID, state, strconv.Quote(t.Command), t.Device, label)
	}
	return nil
}

func scopedTokenRevoke(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: wanctl scoped-token revoke ID")
	}
	id, err := strconv.Atoi(args[0])
	if err != nil || id <= 0 {
		return fmt.Errorf("usage: wanctl scoped-token revoke ID")
	}
	err = userRequest(ctx, http.MethodPost, "/u/scoped-tokens/revoke", map[string]int{"id": id}, nil)
	if isRelayError(err, http.StatusNotFound, "not-found") {
		return fmt.Errorf("no live scoped token #%d of yours (see `wanctl scoped-token list`)", id)
	}
	if err != nil {
		return err
	}
	fmt.Printf("Revoked scoped token #%d. Its next request is refused.\n", id)
	return nil
}
