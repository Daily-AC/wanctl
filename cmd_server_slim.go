//go:build slimagent

package main

import (
	"context"
	"errors"
)

var errSlimAgentServerExcluded = errors.New("this slimagent build excludes relay/portal/mcp/webfetch; use the full wanctl binary")

func cmdRelay(args []string) error {
	return errSlimAgentServerExcluded
}

func cmdPortal(args []string) error {
	return errSlimAgentServerExcluded
}

func cmdMCP(ctx context.Context, args []string) error {
	return errSlimAgentServerExcluded
}
