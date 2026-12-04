// Package desktop implements one visible, cancellable batch in the logged-in
// Windows user's desktop, plus controller-scoped OpenCU MCP connections.
package desktop

import "wanctl/internal/protocol"

const (
	MaxActions = protocol.DesktopMaxActions
	MaxText    = protocol.DesktopMaxText
)

// Summary is the ONLY action representation allowed into approvals, logs and
// notifications. Delegates to internal/protocol so client and agent share one
// pure wire-level definition.
func Summary(action string, req *protocol.DesktopRequest, coordinates bool) string {
	return protocol.DesktopSummary(action, req, coordinates)
}

func Validate(action string, req *protocol.DesktopRequest) error {
	return protocol.DesktopValidate(action, req)
}

// ParseKeys translates documented key names to virtual keys.
func ParseKeys(combo string) ([]uint16, error) {
	return protocol.DesktopParseKeys(combo)
}
