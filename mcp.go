//go:build !slimagent

package main

import (
	"context"

	"wanctl/internal/mcp"
)

// cmdMCP serves the local stdio MCP server for AI hosts.
func cmdMCP(ctx context.Context, args []string) error {
	fs := exitFlagSet("mcp")
	workspaceSession := fs.Bool("workspace-session", false, "dedicate this stdio process to ONE conversation; bind its workspace and reuse connections")
	fs.Parse(args)
	return mcp.ServeStdioWorkspaceSession(*workspaceSession)
}
