package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// cmdAdmin manages admission invites and administrative mail via the relay's WANCTL_ADMIN_SECRET API.
func cmdAdmin(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: wanctl admin invite --github LOGIN | invites | invite-revoke ID | notify-email --campaign ID [--dry-run|--send]")
	}
	switch args[0] {
	case "invite":
		fs := exitFlagSet("admin invite")
		github := fs.String("github", "", "the GitHub login to admit on its first sign-in (required)")
		fs.Parse(args[1:])
		if strings.TrimSpace(*github) == "" {
			return fmt.Errorf("usage: wanctl admin invite --github LOGIN")
		}
		var out struct {
			ID          int    `json:"id"`
			GitHubLogin string `json:"github_login"`
		}
		if err := adminCall(http.MethodPost, "/admin/invites", map[string]string{"github_login": *github}, &out); err != nil {
			return err
		}
		fmt.Printf("invite #%d created — GitHub user %q is admitted on sign-in\n", out.ID, out.GitHubLogin)
		return nil
	case "invites":
		var invites []struct {
			ID              int        `json:"id"`
			GitHubLogin     string     `json:"github_login"`
			CreatedAt       time.Time  `json:"created_at"`
			UsedAt          *time.Time `json:"used_at"`
			UsedByNamespace string     `json:"used_by_namespace"`
			HasCode         bool       `json:"has_code"`
		}
		if err := adminCall(http.MethodGet, "/admin/invites", nil, &invites); err != nil {
			return err
		}
		if len(invites) == 0 {
			fmt.Println("no invites")
			return nil
		}
		for _, in := range invites {
			kind := "code (retired)"
			if in.GitHubLogin != "" {
				kind = "github:" + in.GitHubLogin
			}
			state := "unused"
			if in.UsedAt != nil {
				state = "used by " + in.UsedByNamespace + " at " + in.UsedAt.Format(time.RFC3339)
			}
			fmt.Printf("#%-4d %-30s %s (created %s)\n", in.ID, kind, state, in.CreatedAt.Format(time.RFC3339))
		}
		return nil
	case "invite-revoke":
		if len(args) != 2 {
			return fmt.Errorf("usage: wanctl admin invite-revoke ID")
		}
		id, err := strconv.Atoi(args[1])
		if err != nil {
			return fmt.Errorf("invite id must be a number, got %q", args[1])
		}
		if err := adminCall(http.MethodPost, "/admin/invites/revoke", map[string]int{"id": id}, nil); err != nil {
			return err
		}
		fmt.Printf("invite #%d revoked\n", id)
		return nil
	case "notify-email":
		return cmdAdminNotifyEmail(args[1:])
	default:
		return fmt.Errorf("unknown admin subcommand %q (want invite | invites | invite-revoke | notify-email)", args[0])
	}
}

func adminCall(method, path string, body, out any) error {
	return adminCallWithSecretEnv("WANCTL_ADMIN_SECRET", method, path, body, out)
}

func adminCallWithSecretEnv(secretEnv, method, path string, body, out any) error {
	if strings.TrimSpace(secretEnv) == "" {
		return fmt.Errorf("relay secret env var name is required")
	}
	secret := os.Getenv(secretEnv)
	if secret == "" {
		return fmt.Errorf("%s is not set (the relay's admin secret)", secretEnv)
	}
	err := relayJSON(context.Background(), method, path, func(r *http.Request) {
		r.Header.Set("X-Admin-Secret", secret)
	}, 15*time.Second, body, out)
	var he *relayHTTPError
	if errors.As(err, &he) {
		b := he.Body
		if len(b) > 4096 {
			b = strings.TrimSpace(b[:4096])
		}
		return fmt.Errorf("relay admin %s %s: status %d: %s", method, path, he.StatusCode, b)
	}
	return err
}
