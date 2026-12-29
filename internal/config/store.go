package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"wanctl/internal/apppaths"
)

func fileIn(name string) (string, error) {
	dir, err := apppaths.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func readTrimmed(name string) string {
	p, err := fileIn(name)
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writeTrimmed(name, value string) error {
	p, err := fileIn(name)
	if err != nil {
		return err
	}
	return os.WriteFile(p, []byte(strings.TrimSpace(value)+"\n"), 0o600)
}

func removeFile(name string) error {
	p, err := fileIn(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func readInt(name string) int {
	n, _ := strconv.Atoi(readTrimmed(name))
	return n
}

// TokenPath is where the OAuth-enrolled agent token is stored.
func TokenPath() (string, error) { return fileIn("token") }

// StoredToken returns the token saved by `wanctl start`/`wanctl login`, or "".
func StoredToken() string { return readTrimmed("token") }

// SaveToken writes the token to the config dir with owner-only permissions.
func SaveToken(token string) error { return writeTrimmed("token", token) }

// ClearToken removes the stored token (logout). Missing file is not an error.
func ClearToken() error { return removeFile("token") }

// LabelPath is where the controller's self-description is persisted for pairing prompts.
func LabelPath() (string, error) { return fileIn("label") }

// StoredLabel returns the persisted controller label, or "".
func StoredLabel() string { return readTrimmed("label") }

// SaveLabel persists the controller label; an empty value clears it.
func SaveLabel(label string) error {
	if strings.TrimSpace(label) == "" {
		return removeFile("label")
	}
	return writeTrimmed("label", label)
}

var settingFiles = map[string]string{
	"relay":        "relay",
	"portal":       "portal",
	"transport":    "transport",
	"release_base": "release-base",
	"auto_update":  "auto-update",
	"telemetry":    "telemetry",
}

// KnownSetting reports whether key is a persistable endpoint setting.
func KnownSetting(key string) bool { _, ok := settingFiles[key]; return ok }

// StoredSetting returns the persisted value for key, or "".
func StoredSetting(key string) string {
	name, ok := settingFiles[key]
	if !ok {
		return ""
	}
	if key == "telemetry" {
		telemetryMu.Lock()
		defer telemetryMu.Unlock()
		if raw := readTrimmed(name); raw != "" {
			if strings.HasPrefix(raw, "{") {
				var pref TelemetryPref
				if json.Unmarshal([]byte(raw), &pref) == nil {
					if pref.Enabled {
						return "on"
					}
					return "off"
				}
			}
			return raw
		}
		return ""
	}
	return readTrimmed(name)
}

// SaveSetting persists a setting with owner-only permissions.
func SaveSetting(key, value string) error {
	name, ok := settingFiles[key]
	if !ok {
		return fmt.Errorf("unknown setting %q", key)
	}
	if key == "telemetry" {
		telemetryMu.Lock()
		defer telemetryMu.Unlock()
		return saveTelemetryRawLocked(strings.TrimSpace(value), time.Now().UTC())
	}
	return writeTrimmed(name, value)
}

// RemoveSetting deletes a persisted setting. Missing file is not an error.
func RemoveSetting(key string) error {
	name, ok := settingFiles[key]
	if !ok {
		return fmt.Errorf("unknown setting %q", key)
	}
	if key == "telemetry" {
		telemetryMu.Lock()
		defer telemetryMu.Unlock()
		if err := removeFile(name); err != nil {
			return err
		}
		return removeFile(telemetryUpdatedAtFile)
	}
	return removeFile(name)
}

// SettingsDir returns the directory settings persist in, for display.
func SettingsDir() string {
	dir, err := apppaths.ConfigDir()
	if err != nil {
		return ""
	}
	return dir
}

// PIDPath and LogPath locate the background agent's pid and log files.
func PIDPath() (string, error) { return fileIn("agent.pid") }
func LogPath() (string, error) { return fileIn("agent.log") }

// ReadPID returns the recorded background-agent pid, or 0 if none recorded.
func ReadPID() int { return readInt("agent.pid") }

// WritePID records the background-agent pid.
func WritePID(pid int) error { return writeTrimmed("agent.pid", strconv.Itoa(pid)) }

// RemovePID clears the recorded pid (on stop). Missing file is not an error.
func RemovePID() error { return removeFile("agent.pid") }

// ManagedPIDPath records that the current agent is owned by an external supervisor.
func ManagedPIDPath() (string, error) { return fileIn("agent.managed") }
func ManagedPID() int                 { return readInt("agent.managed") }
func WriteManagedPID(pid int) error   { return writeTrimmed("agent.managed", strconv.Itoa(pid)) }

// RemoveManagedPID removes the supervisor marker only if owned by pid so an old
// agent cannot delete a replacement's marker.
func RemoveManagedPID(pid int) error {
	if ManagedPID() != pid {
		return nil
	}
	return removeFile("agent.managed")
}

const telemetryUpdatedAtFile = "telemetry.updated_at"

var telemetryMu sync.Mutex

// TelemetryPref represents the persisted telemetry opt-in state and timestamp.
type TelemetryPref struct {
	Enabled   bool      `json:"enabled"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

func writeAtomicInConfig(name, value string) error {
	p, err := fileIn(name)
	if err != nil {
		return err
	}
	return writeAtomicConfigFile(p, value)
}

func writeAtomicConfigFile(p, value string) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), filepath.Base(p)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(strings.TrimSpace(value) + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, p); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readTelemetryPrefLocked() (TelemetryPref, bool) {
	raw := readTrimmed("telemetry")
	if raw == "" {
		return TelemetryPref{}, false
	}
	if strings.HasPrefix(raw, "{") {
		var pref TelemetryPref
		if json.Unmarshal([]byte(raw), &pref) == nil {
			if !pref.UpdatedAt.IsZero() {
				pref.UpdatedAt = pref.UpdatedAt.UTC()
			}
			return pref, true
		}
	}
	pref := TelemetryPref{Enabled: raw == "on"}
	if tsRaw := readTrimmed(telemetryUpdatedAtFile); tsRaw != "" {
		if ts, err := time.Parse(time.RFC3339Nano, tsRaw); err == nil {
			pref.UpdatedAt = ts.UTC()
		}
	}
	return pref, true
}

func saveTelemetryRawLocked(rawVal string, updatedAt time.Time) error {
	if err := writeAtomicInConfig("telemetry", rawVal); err != nil {
		return err
	}
	if updatedAt.IsZero() {
		return removeFile(telemetryUpdatedAtFile)
	}
	return writeAtomicInConfig(telemetryUpdatedAtFile, updatedAt.UTC().Format(time.RFC3339Nano))
}

// StoredTelemetryPref returns the persisted local telemetry preference and
// timestamp (if present). Legacy plain "on"/"off" files without a timestamp
// report a zero UpdatedAt.
func StoredTelemetryPref() (TelemetryPref, bool) {
	telemetryMu.Lock()
	defer telemetryMu.Unlock()
	return readTelemetryPrefLocked()
}

// SaveTelemetryPref persists the telemetry preference and timestamp atomically.
// If updatedAt is zero, time.Now().UTC() is stamped.
func SaveTelemetryPref(enabled bool, updatedAt time.Time) error {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	} else {
		updatedAt = updatedAt.UTC()
	}
	val := "off"
	if enabled {
		val = "on"
	}
	telemetryMu.Lock()
	defer telemetryMu.Unlock()
	return saveTelemetryRawLocked(val, updatedAt)
}

// ReconcileTelemetryPref reconciles the local telemetry preference with the
// cloud preference by newest updated_at timestamp. When WANCTL_TELEMETRY is
// set in the environment, it always wins locally and never mutates local state
// or requests a remote push. Otherwise, if remoteUpdatedAt is strictly newer
// than local (or local is unset/unstamped), local state is updated to match
// remote. If local is strictly newer, pushRemote is true so the caller can
// push the local state to POST /u/telemetry-pref.
func ReconcileTelemetryPref(remoteEnabled bool, remoteUpdatedAt time.Time) (pref TelemetryPref, pushRemote bool, err error) {
	if env := os.Getenv("WANCTL_TELEMETRY"); env != "" {
		return TelemetryPref{Enabled: env == "on"}, false, nil
	}
	telemetryMu.Lock()
	defer telemetryMu.Unlock()

	local, localSet := readTelemetryPrefLocked()
	var remoteTS time.Time
	if !remoteUpdatedAt.IsZero() {
		remoteTS = remoteUpdatedAt.UTC()
	}

	if !remoteTS.IsZero() && (!localSet || remoteTS.After(local.UpdatedAt)) {
		val := "off"
		if remoteEnabled {
			val = "on"
		}
		if err := saveTelemetryRawLocked(val, remoteTS); err != nil {
			return TelemetryPref{}, false, err
		}
		return TelemetryPref{Enabled: remoteEnabled, UpdatedAt: remoteTS}, false, nil
	}

	if localSet && local.UpdatedAt.After(remoteTS) {
		return local, true, nil
	}

	if !localSet {
		return TelemetryPref{Enabled: false}, false, nil
	}
	if local.Enabled != remoteEnabled && remoteTS.IsZero() && local.Enabled {
		return local, true, nil
	}
	return local, false, nil
}
