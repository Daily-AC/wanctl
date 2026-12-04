package client

import (
	"context"
	"fmt"
	"strings"

	"wanctl/internal/protocol"
)

// AgentStatus is the read-only state a remote agent exposes to a paired
// controller. Detailed is false when the connection reached an older agent
// which predates the status verb.
type AgentStatus struct {
	Name     string
	Mode     protocol.PolicyMode
	Version  string
	Detailed bool
}

// Status connects to target and requests detailed agent status; older agents
// rejecting the verb still count as online (Detailed=false).
func (c *Client) Status(ctx context.Context, target string) (AgentStatus, error) {
	reply, err := c.unaryRPC(ctx, target, protocol.Message{Kind: protocol.KindStatus})
	if err != nil {
		return AgentStatus{}, err
	}
	return decodeStatus(reply)
}

func decodeStatus(reply protocol.Message) (AgentStatus, error) {
	switch reply.Kind {
	case protocol.KindStatus:
		mode := protocol.PolicyMode(reply.ConsoleMode)
		if mode != protocol.PolicyModeNormal && mode != protocol.PolicyModeBypass {
			return AgentStatus{}, fmt.Errorf("remote status: invalid policy mode %q", mode)
		}
		return AgentStatus{Name: reply.Name, Mode: mode, Version: reply.Version, Detailed: true}, nil
	case protocol.KindError:
		if strings.HasPrefix(reply.Reason, "unknown request") || strings.Contains(string(reply.Data), "unknown RPC kind") {
			return AgentStatus{}, nil
		}
		return AgentStatus{}, fmt.Errorf("remote status: %s", reply.Reason)
	case protocol.KindReject:
		return AgentStatus{}, rejectError(reply)
	default:
		return AgentStatus{}, fmt.Errorf("remote status: unexpected device reply %q", reply.Kind)
	}
}
