// Package config resolves wanctl's deployment-specific settings. Precedence,
// highest first: command-line flag (applied by the caller) > environment
// variable > persisted config file (`wanctl config set …`) > optional default
// injected at build time.
package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
)

var (
	// DefaultRelay may be set at build time with -ldflags -X.
	DefaultRelay = ""
	// DefaultPortal may be set at build time with -ldflags -X.
	DefaultPortal = ""
	// DefaultReleaseBase may be set at build time with -ldflags -X: the base URL
	// under which signed release artifacts live flat (manifest.json,
	// wanctl-<os>-<arch>, …). Official builds point it at the project's GitHub
	// releases so `wanctl update` needs no relay-side mirror.
	DefaultReleaseBase = ""
)

const (
	// DefaultTransport uses proxy-agnostic HTTP long-poll because the public
	// edge may not forward WebSocket upgrades.
	DefaultTransport = "http"
	// DefaultAutoUpdate makes an unattended agent keep itself current. The
	// alternative default — every device waiting for a human to run `wanctl
	// update` — is what this setting exists to stop.
	DefaultAutoUpdate = "on"
	// DefaultTelemetry keeps cloud telemetry upload disabled until the user
	// explicitly opts in (`wanctl config set telemetry=on` or Web Portal toggle).
	DefaultTelemetry = "off"
	// Portal trust is deployment data injected by the installer, never a
	// compile-time fleet root. Kept as an empty compatibility constant.
	DefaultPortalFP = ""
	// DefaultRelayNode selects the lowest-RTT healthy relay node automatically.
	DefaultRelayNode = "auto"
	// DefaultLANDirect enables own-device same-LAN on-demand direct upgrade.
	DefaultLANDirect = "auto"
)

func init() {
	settingFiles["relay_node"] = "relay-node"
	settingFiles["lan_direct"] = "lan-direct"
	settingFiles["clientd"] = "clientd"
}

// Setting resolves one endpoint setting and reports where the value came from
// ("env WANCTL_…", "config file", "build default", or "" when unset). The keys
// are the ones `wanctl config` exposes: relay, portal, transport,
// release_base, auto_update, telemetry, proxy.
func Setting(key string) (value, source string) {
	envKey, def := "", ""
	switch key {
	case "relay":
		envKey, def = "WANCTL_RELAY", DefaultRelay
	case "portal":
		envKey, def = "WANCTL_PORTAL", DefaultPortal
	case "transport":
		envKey, def = "WANCTL_TRANSPORT", DefaultTransport
	case "release_base":
		envKey, def = "WANCTL_RELEASE_BASE", DefaultReleaseBase
	case "auto_update":
		envKey, def = "WANCTL_AUTO_UPDATE", DefaultAutoUpdate
	case "telemetry":
		envKey, def = "WANCTL_TELEMETRY", DefaultTelemetry
	case "relay_node":
		envKey, def = "WANCTL_RELAY_NODE", DefaultRelayNode
	case "lan_direct":
		envKey, def = "WANCTL_LAN_DIRECT", DefaultLANDirect
	case "clientd":
		envKey, def = "WANCTL_CLIENTD", "off"
	case "proxy":
		return ProxySetting()
	default:
		return "", ""
	}
	if v := os.Getenv(envKey); v != "" {
		return v, "env " + envKey
	}
	if v := StoredSetting(key); v != "" {
		return v, "config file"
	}
	if def != "" {
		return def, "build default"
	}
	return "", ""
}

// ClientdEnabled is opt-in, per controller profile. An explicit environment
// setting, including 0, overrides the stored preference.
func ClientdEnabled() bool {
	v, _ := Setting("clientd")
	return v == "1" || v == "on"
}

// Relay resolves the public relay URL or explains how to configure one.
func Relay() (string, error) {
	relay, _ := Setting("relay")
	if relay == "" {
		return "", fmt.Errorf("no relay configured: run `wanctl config set relay=https://your-relay` (or set WANCTL_RELAY)")
	}
	return relay, nil
}

// Portal resolves the portal URL or explains how to configure one.
func Portal() (string, error) {
	portal, _ := Setting("portal")
	if portal == "" {
		return "", fmt.Errorf("no portal configured: run `wanctl config set portal=https://your-portal` (or set WANCTL_PORTAL)")
	}
	return portal, nil
}

// Transport resolves the controller/device transport: "ws" or "http". Always
// non-empty — the build default backstops it.
func Transport() string {
	t, _ := Setting("transport")
	return t
}

// ReleaseBase returns the base URL for signed release downloads (empty = relay /dl mirror).
func ReleaseBase() string {
	base, _ := Setting("release_base")
	return base
}

// AutoUpdateEnabled reports whether the agent may self-update (re-read live on
// each check; anything other than the exact value "off" is enabled).
func AutoUpdateEnabled() bool {
	v, _ := Setting("auto_update")
	return v != "off"
}

// TelemetryEnabled reports whether cloud telemetry upload is enabled.
// Telemetry is opt-in (default "off"): only an effective value of "on" enables it.
func TelemetryEnabled() bool {
	enabled, _, _ := TelemetryEffective()
	return enabled
}

// ValidateRelayNode validates a relay_node setting ("auto" or a valid node ID).
func ValidateRelayNode(raw string) error {
	v := strings.TrimSpace(raw)
	if v == "" {
		return fmt.Errorf("relay_node: value must not be empty (use \"auto\" for automatic RTT selection)")
	}
	if strings.EqualFold(v, DefaultRelayNode) {
		return nil
	}
	if !protocol.ValidNodeID(strings.ToLower(v)) {
		return fmt.Errorf("relay_node: invalid node ID %q (want \"auto\" or [a-z0-9][a-z0-9_-]*)", raw)
	}
	return nil
}

// RelayNode returns the active relay_node preference ("auto" or pinned node ID).
func RelayNode() string {
	v, _ := Setting("relay_node")
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || v == DefaultRelayNode || !protocol.ValidNodeID(v) {
		return DefaultRelayNode
	}
	return v
}

// ValidateLANDirect validates a lan_direct setting ("auto" or "off").
func ValidateLANDirect(raw string) error {
	v := strings.TrimSpace(raw)
	if v != "auto" && v != "off" {
		return fmt.Errorf("lan_direct: want auto or off, got %q", raw)
	}
	return nil
}

// LANDirectEnabled reports whether on-demand own-device LAN direct upgrade is enabled.
func LANDirectEnabled() bool {
	v, _ := Setting("lan_direct")
	return !strings.EqualFold(strings.TrimSpace(v), "off")
}

// TelemetryEffective resolves the active telemetry upload state, its source
// ("env WANCTL_TELEMETRY", "config file", or "build default"), and its last
// persisted update timestamp (zero when driven by env or build default).
func TelemetryEffective() (enabled bool, source string, updatedAt time.Time) {
	if v := os.Getenv("WANCTL_TELEMETRY"); v != "" {
		return v == "on", "env WANCTL_TELEMETRY", time.Time{}
	}
	if pref, ok := StoredTelemetryPref(); ok {
		return pref.Enabled, "config file", pref.UpdatedAt
	}
	return DefaultTelemetry == "on", "build default", time.Time{}
}

// RelayHTTPOrigin converts a relay's dial URL to the HTTP(S) base used by
// peers, long-poll, enrollment, and other finite HTTP requests.
func RelayHTTPOrigin(raw string) (string, error) {
	return relayhttp.RelayHTTPOrigin(raw)
}

// EnvOr returns the value of env var key, or def if unset/empty.
func EnvOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
