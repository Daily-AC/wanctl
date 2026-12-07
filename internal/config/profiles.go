package config

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"wanctl/internal/apppaths"
)

// ProfileInfo summarizes one profile's configuration, login state, and agent
// liveness without mutating process-global active profile state.
type ProfileInfo struct {
	Name         string `json:"name"`
	Dir          string `json:"dir"`
	Active       bool   `json:"active"`
	ActiveSource string `json:"active_source,omitempty"`
	Relay        string `json:"relay,omitempty"`
	Portal       string `json:"portal,omitempty"`
	Transport    string `json:"transport,omitempty"`
	AutoUpdate   string `json:"auto_update,omitempty"`
	Proxy        string `json:"proxy,omitempty"`
	Telemetry    string `json:"telemetry,omitempty"`
	RelayNode    string `json:"relay_node,omitempty"`
	LANDirect    string `json:"lan_direct,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	LoggedIn     bool   `json:"logged_in"`
	Token        string `json:"-"` // internal only; never serialize
	AgentRunning bool   `json:"agent_running"`
	AgentPID     int    `json:"agent_pid,omitempty"`
}

// ListProfiles returns "default" followed by all named profiles in sorted order.
func ListProfiles() ([]string, error) {
	return apppaths.ListProfiles()
}

// ProfileExists reports whether profile name exists ("default" always exists).
func ProfileExists(name string) (bool, error) {
	return apppaths.ProfileExists(name)
}

// CreateProfile creates a new isolated profile directory under <BaseDir>/profiles/<name>
// and optionally seeds relay, portal, and transport settings.
func CreateProfile(name, relayURL, portalURL, transport string) (string, error) {
	if err := apppaths.ValidateNewProfileName(name); err != nil {
		return "", err
	}
	exists, err := apppaths.ProfileExists(name)
	if err != nil {
		return "", err
	}
	if exists {
		return "", fmt.Errorf("profile %q already exists", name)
	}
	dir, err := apppaths.ProfileDir(name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()

	if relayURL != "" {
		if err := writeTrimmedAt(dir, "relay", relayURL); err != nil {
			return "", err
		}
	}
	if portalURL != "" {
		if err := writeTrimmedAt(dir, "portal", portalURL); err != nil {
			return "", err
		}
	}
	if transport != "" {
		if err := writeTrimmedAt(dir, "transport", transport); err != nil {
			return "", err
		}
	}
	cleanup = false
	return dir, nil
}

// UseProfile switches the persisted active profile (<BaseDir>/active-profile).
func UseProfile(name string) error {
	return apppaths.SaveActiveProfile(name)
}

// RemoveProfile deletes a named profile directory, refusing "default" and any
// profile with an actively running agent.
func RemoveProfile(name string) error {
	if err := apppaths.ValidateNewProfileName(name); err != nil {
		return err
	}
	exists, err := apppaths.ProfileExists(name)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", name)
	}
	dir, err := apppaths.ProfileDir(name)
	if err != nil {
		return err
	}
	if pid, running := AgentRunningInDir(dir); running {
		if pid > 0 {
			return fmt.Errorf("profile %q has a running agent (pid %d); stop it first with `wanctl --profile %s stop`", name, pid, name)
		}
		return fmt.Errorf("profile %q has a running agent; stop it first with `wanctl --profile %s stop`", name, name)
	}
	if stored, err := apppaths.StoredActiveProfile(); err == nil && stored == name {
		if err := apppaths.SaveActiveProfile(apppaths.DefaultProfile); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

// InspectProfile reads one profile's configuration, login status, and agent
// liveness directly from its profile directory.
func InspectProfile(name string) (ProfileInfo, error) {
	exists, err := apppaths.ProfileExists(name)
	if err != nil {
		return ProfileInfo{}, err
	}
	if !exists {
		return ProfileInfo{}, fmt.Errorf("profile %q does not exist", name)
	}
	dir, err := apppaths.ProfileDir(name)
	if err != nil {
		return ProfileInfo{}, err
	}
	activeName, activeSrc, err := apppaths.ActiveProfile()
	if err != nil {
		activeName = ""
		activeSrc = ""
	}
	tok := readTrimmedAt(dir, "token")
	relay := readTrimmedAt(dir, "relay")
	if relay == "" {
		relay = DefaultRelay
	}
	portal := readTrimmedAt(dir, "portal")
	if portal == "" {
		portal = DefaultPortal
	}
	tr := readTrimmedAt(dir, "transport")
	if tr == "" {
		tr = DefaultTransport
	}
	autoUp := readTrimmedAt(dir, "auto-update")
	if autoUp == "" {
		autoUp = DefaultAutoUpdate
	}
	tel := readTrimmedAt(dir, "telemetry")
	if tel == "" {
		tel = DefaultTelemetry
	}
	relayNode := readTrimmedAt(dir, "relay-node")
	if relayNode == "" {
		relayNode = "auto"
	}
	lanDirect := readTrimmedAt(dir, "lan-direct")
	if lanDirect == "" {
		lanDirect = DefaultLANDirect
	}
	pid, running := AgentRunningInDir(dir)
	info := ProfileInfo{
		Name:         name,
		Dir:          dir,
		Active:       activeName == name,
		Relay:        relay,
		Portal:       portal,
		Transport:    tr,
		AutoUpdate:   autoUp,
		Proxy:        readTrimmedAt(dir, "proxy"),
		Telemetry:    tel,
		RelayNode:    relayNode,
		LANDirect:    lanDirect,
		DeviceID:     readTrimmedAt(dir, "device_id"),
		LoggedIn:     tok != "",
		Token:        tok,
		AgentRunning: running,
		AgentPID:     pid,
	}
	if info.Active {
		info.ActiveSource = activeSrc
	}
	return info, nil
}

// AgentRunningInDir probes <dir>/agent.lock non-blockingly and reads <dir>/agent.pid.
func AgentRunningInDir(dir string) (pid int, running bool) {
	pid = readIntAt(dir, "agent.pid")
	path := filepath.Join(dir, "agent.lock")
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return pid, false
	}
	defer f.Close()
	if err := lockAgentFile(f); err != nil {
		return pid, IsAgentLockHeld(err)
	}
	return pid, false
}

func readTrimmedAt(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writeTrimmedAt(dir, name, value string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(strings.TrimSpace(value)+"\n"), 0o600)
}

func readIntAt(dir, name string) int {
	n, _ := strconv.Atoi(readTrimmedAt(dir, name))
	return n
}

// ProfileProxyFunc returns an http.Transport Proxy resolver scoped to rawProxy
// (overridden by WANCTL_PROXY env when set, or falling back to
// http.ProxyFromEnvironment when both are unset).
func ProfileProxyFunc(rawProxy string) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		v := os.Getenv(envProxy)
		if v == "" {
			v = strings.TrimSpace(rawProxy)
		}
		if v == "" {
			return http.ProxyFromEnvironment(req)
		}
		if v == ProxyNone {
			return nil, nil
		}
		if err := ValidateProxy(v); err != nil {
			return nil, err
		}
		return url.Parse(v)
	}
}
