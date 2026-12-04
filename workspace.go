package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/protocol"
)

// workspaceFlag binds --workspace to the caller's environment (never persisted in config dir).
func workspaceFlag(fs *flag.FlagSet) *string {
	return fs.String("workspace", os.Getenv("WANCTL_WORKSPACE"), "workspace reference (defaults to WANCTL_WORKSPACE in this caller's environment)")
}

func workspaceRoute(target, raw string) (client.WorkspaceRef, error) {
	if raw == "" {
		return client.WorkspaceRef{Target: target}, nil
	}
	if target != "" {
		return client.WorkspaceRef{}, fmt.Errorf("pass workspace OR target, not both; unset WANCTL_WORKSPACE before using a legacy target")
	}
	return client.ParseWorkspace(raw)
}

func encodeWorkspaceJSON(w io.Writer, ref client.WorkspaceRef, result *protocol.WorkspaceResult) error {
	return json.NewEncoder(w).Encode(struct {
		Workspace string `json:"workspace"`
		*protocol.WorkspaceResult
	}{ref.String(), result})
}

func printWorkspace(ref client.WorkspaceRef, result *protocol.WorkspaceResult) error {
	return withDeviceOut(os.Stdout, func(out io.Writer) error {
		return encodeWorkspaceJSON(out, ref, result)
	})
}

func cmdWorkspace(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: wanctl workspace enter|attach|status|poll|cancel|exit [options]; see wanctl help workspace")
	}
	action := args[0]
	switch action {
	case "enter", "attach", "status", "poll", "cancel", "exit":
	default:
		return fmt.Errorf("unknown workspace action %q", action)
	}
	fs := contFlagSet("workspace")
	raw := workspaceFlag(fs)
	target := fs.String("target", "", "device to enter")
	root := fs.String("root", "", "absolute project root on the device")
	rid := fs.String("request-id", "", "command to inspect, poll or cancel")
	offset := fs.Int64("offset", 0, "byte offset returned by the previous poll")
	if err := fs.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected workspace argument %q", fs.Arg(0))
	}
	if *offset < 0 || (*offset != 0 && action != "poll") {
		return fmt.Errorf("--offset must be nonnegative and is only supported by poll")
	}
	if (action == "poll" || action == "cancel") && *rid == "" {
		return fmt.Errorf("--request-id is required for %s", action)
	}
	if *rid != "" && action != "poll" && action != "cancel" && action != "status" {
		return fmt.Errorf("--request-id is only supported by status, poll and cancel")
	}
	if action == "enter" && *root == "" {
		return fmt.Errorf("--root is required for enter")
	}
	if action != "enter" && (*target != "" || *root != "") {
		return fmt.Errorf("--target and --root are only supported by enter")
	}
	ref, err := workspaceRoute(*target, *raw)
	if err != nil {
		return err
	}
	if action != "enter" && ref.ID == "" {
		return fmt.Errorf("pass --workspace or set WANCTL_WORKSPACE; there is no account-wide current workspace")
	}
	return withClient(func(c *client.Client) error {
		if action == "enter" && ref.ID == "" {
			if ref, err = c.PrepareWorkspace(ctx, *target); err != nil {
				return err
			}
		}
		// Print chosen ID before open so an interrupted controller can recover it.
		if action == "enter" {
			fmt.Fprintf(os.Stderr, "workspace=%s\n", ref.String())
		}
		switch action {
		case "enter":
			action = "open"
		case "attach":
			action = "status"
		case "exit":
			action = "close"
		}
		result, err := c.Workspace(ctx, ref, action, protocol.Message{Path: *root, RequestID: *rid, Offset: *offset})
		if err != nil {
			return err
		}
		return printWorkspace(ref, result)
	})
}

// execWorkspace submits a command or script to ref; interrupting ctx stops waiting without killing remote work.
func execWorkspace(ctx context.Context, c *client.Client, ref client.WorkspaceRef, req protocol.Message, sourcePath, interp string, async bool, out, diagnostic io.Writer) (int, error) {
	if req.OneShot || req.Elevate || req.Via != "" {
		return 1, fmt.Errorf("workspace exec does not support --oneshot, --elevate or --via")
	}
	if req.RequestID == "" {
		req.RequestID = client.NewRequestID()
	}
	action := "exec"
	if sourcePath != "" {
		// Read once so policy command and script payload describe the exact same bytes.
		data, err := os.ReadFile(sourcePath)
		if err != nil {
			return 1, err
		}
		cmd, in, err := encodeScript(sourcePath, interp, data)
		if err != nil {
			return 1, err
		}
		req.Command, req.Script, req.Interp = cmd, string(data), string(in)
		action = "exec_script"
	}
	fmt.Fprintf(diagnostic, "workspace=%s request_id=%s\n", ref.String(), req.RequestID)
	if !async {
		req.WaitMillis = 250
	}
	result, err := c.Workspace(ctx, ref, action, req)
	if err != nil {
		return 1, err
	}
	if async {
		return 0, encodeWorkspaceJSON(out, ref, result)
	}
	result, err = awaitWorkspace(ctx, c, ref, req.RequestID, result, out)
	if err != nil {
		return 1, err
	}
	if result.Truncated {
		fmt.Fprintln(diagnostic, "wanctl: workspace output truncated; redirect large output to a remote file")
	}
	if result.Error != "" {
		return 1, fmt.Errorf("%s", result.Error)
	}
	return result.Code, nil
}

// awaitWorkspace streams output to out until the command completes and every retained page is read.
func awaitWorkspace(ctx context.Context, c *client.Client, ref client.WorkspaceRef, requestID string, result *protocol.WorkspaceResult, out io.Writer) (*protocol.WorkspaceResult, error) {
	for {
		if _, err := io.WriteString(out, result.Output); err != nil {
			return nil, err
		}
		if result.Done && result.NextOffset >= result.RetainedBytes {
			return result, nil
		}
		if result.NextOffset >= result.RetainedBytes {
			timer := time.NewTimer(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		var err error
		result, err = c.Workspace(ctx, ref, "poll", protocol.Message{RequestID: requestID, Offset: result.NextOffset})
		if err != nil {
			return nil, err
		}
	}
}
