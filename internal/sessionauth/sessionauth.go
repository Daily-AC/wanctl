// Package sessionauth defines relay-issued authorization metadata for a
// controller session. Metadata travels only over the authenticated agent
// control channel; controller traffic cannot declare or modify it.
package sessionauth

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type Capabilities uint8

const (
	Exec Capabilities = 1 << iota
	Read
	Write
	Logs
	Console
)

const (
	// UseCapabilities is using the device: running commands, moving files,
	// reading its log. Every session carries these, an owner's and a grantee's
	// alike; the device's own mode, rules and approvals decide each request.
	UseCapabilities = Exec | Read | Write | Logs
	// FullCapabilities adds the device's control plane -- approvals, rules,
	// mode. An owner always has it. A grantee has it only where the owner
	// turned that share's single management switch on.
	// See docs/adr/0007-shared-devices-inherit-owner-rights.md.
	FullCapabilities = UseCapabilities | Console
)

var capabilityNames = []struct {
	name string
	cap  Capabilities
}{
	{"exec", Exec},
	{"read", Read},
	{"write", Write},
	{"logs", Logs},
	{"console", Console},
}

func (c Capabilities) Has(required Capabilities) bool { return c&required == required }

func (c Capabilities) Valid() bool { return c != 0 && c&^FullCapabilities == 0 }

func (c Capabilities) String() string {
	var names []string
	for _, item := range capabilityNames {
		if c.Has(item.cap) {
			names = append(names, item.name)
		}
	}
	return strings.Join(names, ",")
}

func Parse(value string) (Capabilities, error) {
	if strings.TrimSpace(value) == "" {
		return 0, fmt.Errorf("empty capabilities")
	}
	var caps Capabilities
	for _, raw := range strings.Split(value, ",") {
		name := strings.TrimSpace(raw)
		var found Capabilities
		for _, item := range capabilityNames {
			if name == item.name {
				found = item.cap
				break
			}
		}
		if found == 0 {
			return 0, fmt.Errorf("unknown capability %q", name)
		}
		if caps.Has(found) {
			return 0, fmt.Errorf("duplicate capability %q", name)
		}
		caps |= found
	}
	return caps, nil
}

func (c Capabilities) MarshalJSON() ([]byte, error) {
	if !c.Valid() {
		return nil, fmt.Errorf("invalid capabilities %#x", uint8(c))
	}
	return json.Marshal(c.String())
}

func (c *Capabilities) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("capabilities must be a string: %w", err)
	}
	parsed, err := Parse(value)
	if err != nil {
		return err
	}
	*c = parsed
	return nil
}

// Open is relay-authenticated metadata for one E2E controller session.
type Open struct {
	Op              string `json:"op,omitempty"`
	Session         string `json:"session"`
	URL             string `json:"url,omitempty"`
	CallerNamespace string `json:"caller_namespace"`
	OwnerNamespace  string `json:"owner_namespace"`
	// ExtensionSource is positive relay attestation for user extensions.
	// Older relays and all non-owner, Portal or delegated opens leave it
	// empty. Legacy agents decode open messages into a string map.
	ExtensionSource       string       `json:"extension_source,omitempty"`
	Device                string       `json:"device"`
	Capabilities          Capabilities `json:"capabilities"`
	GrantID               string       `json:"grant_id,omitempty"`
	CredentialID          string       `json:"credential_id,omitempty"`
	ControllerFingerprint string       `json:"controller_fingerprint,omitempty"`
	ExpiresAt             time.Time    `json:"expires_at,omitempty"`
	// ExecOnly, when set, is the one command this session may run: a scoped
	// command token's scope (docs/adr/0021-scoped-command-token.md). The relay
	// stamps it here, on the authenticated agent control channel, and the agent
	// refuses every request that is not exactly that command.
	ExecOnly string `json:"exec_only,omitempty"`

	// LAN direct signaling fields (used when Op == "lan_open" or "lan_revoke").
	// Session remains empty so pre-M3.1 agents reject it via ValidFor rather
	// than attempting to dial a relay data session.
	LANRequestID string `json:"lan_request_id,omitempty"`
	LANTicket    string `json:"lan_ticket,omitempty"`
	LANReason    string `json:"lan_reason,omitempty"`
}

// ControllerOK reports whether the controller that completed the handshake
// (fingerprint fp) is the one this grant names. A scoped command token names
// none: it works for whoever holds it, behind the device's own pairing gate.
func (o Open) ControllerOK(fp string) bool {
	if o.ExecOnly != "" {
		return true
	}
	return o.ControllerFingerprint != "" && o.ControllerFingerprint == fp
}

func (o Open) ValidFor(device string) bool {
	if o.ExecOnly != "" {
		// A scoped session is a grant session that may only execute: exec-only
		// capabilities, no file or log verbs. An agent from before scoped
		// tokens requires UseCapabilities for a grant session and so drops this
		// one instead of serving it with the scope ignored.
		if o.GrantID == "" || o.CredentialID == "" || o.ExpiresAt.IsZero() || !time.Now().Before(o.ExpiresAt) || o.Capabilities != Exec {
			return false
		}
	} else if o.GrantID != "" && (o.CredentialID == "" || o.ControllerFingerprint == "" || o.ExpiresAt.IsZero() || !time.Now().Before(o.ExpiresAt) || o.Capabilities != UseCapabilities) {
		return false
	}
	return o.Session != "" && o.CallerNamespace != "" && o.OwnerNamespace != "" &&
		o.Device == device && o.Capabilities.Valid()
}
