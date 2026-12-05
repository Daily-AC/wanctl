package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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
}

// KnownSetting reports whether key is a persistable endpoint setting.
func KnownSetting(key string) bool { _, ok := settingFiles[key]; return ok }

// StoredSetting returns the persisted value for key, or "".
func StoredSetting(key string) string {
	name, ok := settingFiles[key]
	if !ok {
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
	return writeTrimmed(name, value)
}

// RemoveSetting deletes a persisted setting. Missing file is not an error.
func RemoveSetting(key string) error {
	name, ok := settingFiles[key]
	if !ok {
		return fmt.Errorf("unknown setting %q", key)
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
