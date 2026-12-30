package protocol

import "strings"

// DefaultNodeID is the synthetic node identifier assigned when a relay operates
// without an explicit WANCTL_NODE_ID or when talking to a legacy single relay.
const DefaultNodeID = "default"

// ValidNodeID reports whether id is a safe relay node identifier:
// 1..64 ASCII lowercase letters, digits, '-' or '_', starting with alphanumeric.
func ValidNodeID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha && !isDigit {
				return false
			}
			continue
		}
		if !isAlpha && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// NormalizeNodeID trims whitespace and lowercases a node identifier, validating it.
func NormalizeNodeID(raw string) (string, bool) {
	id := strings.ToLower(strings.TrimSpace(raw))
	if !ValidNodeID(id) {
		return "", false
	}
	return id, true
}

// RelayNode describes one relay node in the primary hub's node directory.
type RelayNode struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Region  string `json:"region,omitempty"`
	Primary bool   `json:"primary,omitempty"`
	Healthy bool   `json:"healthy"`
	Load    int    `json:"load,omitempty"`
}

// NodeDirectory is the wire response for GET /nodes and GET /h/nodes.
type NodeDirectory struct {
	DefaultNode string      `json:"default_node"`
	Nodes       []RelayNode `json:"nodes"`
}

// NodeRegisterRequest is sent by a satellite relay to POST /admin/nodes/register.
type NodeRegisterRequest struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Region string `json:"region,omitempty"`
	Load   int    `json:"load,omitempty"`
}

// NodePresenceEvent is sent by a satellite relay to POST /admin/nodes/presence
// whenever an agent connects, heartbeats, or disconnects.
type NodePresenceEvent struct {
	NodeID           string `json:"node_id"`
	Inst             string `json:"inst,omitempty"`
	Namespace        string `json:"namespace"`
	DeviceID         string `json:"device_id"`
	DisplayName      string `json:"display_name,omitempty"`
	FP               string `json:"fp,omitempty"`
	Online           bool   `json:"online"`
	Heartbeat        bool   `json:"heartbeat,omitempty"`
	Transport        string `json:"transport,omitempty"`
	Delegation       bool   `json:"delegation,omitempty"`
	ScopedExec       bool   `json:"scoped_exec,omitempty"`
	DesktopDisplay   string `json:"desktop_display,omitempty"`
	DesktopSynthetic string `json:"desktop_synthetic,omitempty"`
	WanctlVersion    string `json:"wanctl_version,omitempty"`
	OpenCUVersion    string `json:"opencu_version,omitempty"`
}

// NodePresenceResponse is returned by POST /admin/nodes/presence.
type NodePresenceResponse struct {
	Replaced bool `json:"replaced,omitempty"`
}

// NodeInvalidateRequest is pushed by the primary hub to POST /admin/nodes/invalidate
// on registered satellites when a token is revoked, an account is disabled, or a device is removed.
type NodeInvalidateRequest struct {
	EventID   string `json:"event_id,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	TokenHash string `json:"token_hash,omitempty"`
	Device    string `json:"device,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// NodeRegisterDeviceRequest proxies device registration and legacy promotion
// checks from a satellite relay to POST /admin/nodes/register-device on primary.
type NodeRegisterDeviceRequest struct {
	Namespace     string `json:"namespace"`
	DeviceID      string `json:"device_id,omitempty"`
	Device        string `json:"device"`
	Name          string `json:"name,omitempty"`
	Fingerprint   string `json:"fingerprint,omitempty"`
	Legacy        bool   `json:"legacy,omitempty"`
	WanctlVersion string `json:"wanctl_version,omitempty"`
	OpenCUVersion string `json:"opencu_version,omitempty"`
	HasVersions   bool   `json:"has_versions,omitempty"`
}

// NodeRegisterDeviceResponse is returned by POST /admin/nodes/register-device.
type NodeRegisterDeviceResponse struct {
	Created bool `json:"created"`
}

// NodeACLCheckRequest queries POST /admin/acl/check on primary.
type NodeACLCheckRequest struct {
	CallerNamespace string `json:"caller_namespace"`
	TargetNamespace string `json:"target_namespace"`
	Device          string `json:"device"`
}

// NodeACLCheckResponse is returned by POST /admin/acl/check.
type NodeACLCheckResponse struct {
	Allowed bool `json:"allowed"`
	Manage  bool `json:"manage"`
}

// NodeResolveTargetRequest queries POST /admin/devices/resolve-target on primary.
type NodeResolveTargetRequest struct {
	Namespace string `json:"namespace"`
	Target    string `json:"target"`
}

// NodeResolveTargetResponse is returned by POST /admin/devices/resolve-target.
type NodeResolveTargetResponse struct {
	Device string `json:"device"`
	Found  bool   `json:"found"`
}

// NodeResolveRequest queries POST /admin/nodes/resolve on primary.
type NodeResolveRequest struct {
	CallerNamespace string   `json:"caller_namespace"`
	Delegated       bool     `json:"delegated,omitempty"`
	AllowedTargets  []string `json:"allowed_targets,omitempty"`
	Target          string   `json:"target"`
}

// NodeResolveResponse is returned by /resolve and /admin/nodes/resolve.
type NodeResolveResponse struct {
	Target       string `json:"target"`
	LegacyTarget string `json:"legacy_target,omitempty"`
	NodeID       string `json:"node_id,omitempty"`
	NodeURL      string `json:"node_url,omitempty"`
}
