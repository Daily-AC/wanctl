package mcp

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	mcpapi "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// escapeDeviceText escapes C0/C1 control characters (except \n, \r, \t) and
// invalid UTF-8 bytes so untrusted device text cannot inject terminal escapes.
func escapeDeviceText(s string) string {
	var out []byte // nil until the first character that needs escaping
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		escaped := ""
		switch {
		case r == utf8.RuneError && size <= 1:
			escaped = fmt.Sprintf(`\x%02x`, s[i])
		case r == '\n' || r == '\r' || r == '\t':
		case r < 0x20 || r == 0x7f:
			escaped = fmt.Sprintf(`\x%02x`, r)
		case r >= 0x80 && r <= 0x9f:
			escaped = fmt.Sprintf(`\u%04x`, r)
		}
		if escaped != "" && out == nil {
			out = append(make([]byte, 0, len(s)+len(escaped)), s[:i]...)
		}
		switch {
		case escaped != "":
			out = append(out, escaped...)
		case out != nil:
			out = append(out, s[i:i+size]...)
		}
		i += size
	}
	if out == nil {
		return s
	}
	return string(out)
}

// rawContentTool skips escaping on success so wanctl_read stays byte-exact for wanctl_edit.
const rawContentTool = "wanctl_read"

func escapeDeviceOutput(tool string, next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcpapi.CallToolRequest) (*mcpapi.CallToolResult, error) {
		res, err := next(ctx, req)
		if err != nil {
			if msg := escapeDeviceText(err.Error()); msg != err.Error() {
				err = errors.New(msg)
			}
			return res, err
		}
		if res == nil || (tool == rawContentTool && !res.IsError) {
			return res, nil
		}
		escapeResult(res)
		return res, nil
	}
}

func escapeResult(res *mcpapi.CallToolResult) {
	for i, content := range res.Content {
		switch c := content.(type) {
		case openCUContent:
			res.Content[i] = c.escapeText()
		case mcpapi.TextContent:
			c.Text = escapeDeviceText(c.Text)
			res.Content[i] = c
		case *mcpapi.TextContent:
			c.Text = escapeDeviceText(c.Text)
		}
	}
}
