package elevate

import (
	"runtime"
	"strings"
)

// SwitchEnv opts in to Android elevation (off by default).
const SwitchEnv = "WANCTL_ELEVATION"

// Configure builds the elevation manager (Android-only by design; ADR 0004).
func Configure(goos, configDir string, getenv func(string) string) *Manager {
	if goos != "android" {
		return NewManager(false, "elevation channels exist only on Android; this device is "+goos)
	}
	channels := []Channel{NewSu(), NewADB(configDir, adbKeyName(getenv))}
	if !truthy(getenv(SwitchEnv)) {
		return NewManager(false, "turn on 提权通道 in the wanctl app (or set "+SwitchEnv+"=1)", channels...)
	}
	return NewManager(true, "", channels...)
}

func ConfigureDefault(configDir string, getenv func(string) string) *Manager {
	return Configure(runtime.GOOS, configDir, getenv)
}

func adbKeyName(getenv func(string) string) string {
	name := strings.TrimSpace(getenv("WANCTL_DEVICE_NAME"))
	if name == "" {
		return "wanctl-agent"
	}
	return "wanctl@" + name
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
