package elevate

import (
	"encoding/json"
	"os"
	"time"
)

type deviceState struct {
	ADB *adbState `json:"adb"`
}

type adbState struct {
	Port      int    `json:"port"`
	UpdatedAt string `json:"updated_at"`
}

// Backstop against stale state files no longer maintained by the app.
const maxADBPortAge = 24 * time.Hour

// DiscoveredPort returns the wireless-debugging port last written by the app, or 0.
func DiscoveredPort() int { return portFromState(os.Getenv(StateEnv)) }

// portFromState reads the app-discovered wireless-debugging port, or 0.
func portFromState(path string) int {
	if path == "" {
		return 0
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var st deviceState
	if err := json.Unmarshal(data, &st); err != nil || st.ADB == nil {
		return 0
	}
	if st.ADB.Port <= 0 || st.ADB.Port > 65535 {
		return 0
	}
	if st.ADB.UpdatedAt != "" {
		t, err := time.Parse(time.RFC3339Nano, st.ADB.UpdatedAt)
		if err != nil || time.Since(t) > maxADBPortAge {
			return 0
		}
	}
	return st.ADB.Port
}
