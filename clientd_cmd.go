package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/clientd"
	"wanctl/internal/config"
)

func cmdClientd(ctx context.Context, args []string) error {
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var idle time.Duration
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "--idle":
		idle = 2 * time.Minute
	case len(args) == 1 && args[0] == "ping":
		var reply struct {
			OK bool `json:"ok"`
		}
		if err := clientdResult(ctx, clientd.Start{Op: "ping", BudgetMS: 5000}, &reply); err != nil {
			return err
		}
		if !reply.OK {
			return clientd.ErrProtocol
		}
		fmt.Println("clientd ready")
		return nil
	default:
		return errors.New("usage: wanctl clientd [--idle | ping]")
	}
	return clientd.Serve(ctx, idle)
}

func controllerStatus(ctx context.Context, c *client.Client, target string) (client.AgentStatus, error) {
	if config.ClientdEnabled() {
		var status client.AgentStatus
		err := clientdResult(ctx, clientd.Start{Op: "status", Target: target}, &status)
		if !errors.Is(err, clientd.ErrUnavailable) {
			return status, err
		}
	}
	return c.Status(ctx, target)
}

func controllerExec(ctx context.Context, c *client.Client, req client.ExecRequest, stdout, stderr io.Writer) (int, error) {
	if config.ClientdEnabled() {
		code, err := (clientd.Local{AutoStart: true}).ExecTo(ctx, req, stdout, stderr)
		if !errors.Is(err, clientd.ErrUnavailable) {
			return code, err
		}
	}
	return c.ExecTo(ctx, req, stdout, stderr)
}

func clientdResult(ctx context.Context, s clientd.Start, out any) error {
	call, err := (clientd.Local{AutoStart: true}).Open(ctx, s)
	if err != nil {
		return err
	}
	event, err := call.Recv()
	if err != nil {
		return err
	}
	switch event.Kind {
	case "error":
		return errors.New(string(event.Data))
	case "result":
		return json.Unmarshal(event.Data, out)
	default:
		call.Cancel()
		return clientd.ErrProtocol
	}
}

// Best-effort wakeup after a local trust change. Never launch a daemon just
// to invalidate one. The daemon also checks before each call and on a timer.
func invalidateClientd() {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	call, err := (clientd.Local{}).Open(ctx, clientd.Start{Op: "invalidate"})
	if err == nil {
		_, _ = call.Recv()
	}
}
