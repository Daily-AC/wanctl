// Package apppaths resolves the per-user configuration directory used across
// wanctl roles without pulling in TLS, networking, or platform transport code.
package apppaths

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ConfigDir returns the active profile's per-user directory where wanctl stores
// its identity, config, rules, and logs, creating it if needed.
// For the default profile this is BaseDir(); for named profiles it is
// <BaseDir>/profiles/<name>.
func ConfigDir() (string, error) {
	return activeConfigDir()
}

// BaseDir returns the root per-user configuration directory (ignoring profile
// subdirectories), creating it if needed. WANCTL_CONFIG_DIR overrides the
// location (used for test isolation and for running multiple roles on one
// machine).
func BaseDir() (string, error) {
	if override := os.Getenv("WANCTL_CONFIG_DIR"); override != "" {
		if err := os.MkdirAll(override, 0o700); err != nil {
			return "", err
		}
		return override, nil
	}
	base, err := os.UserConfigDir()
	if err == nil {
		dir := filepath.Join(base, "wanctl")
		if mkErr := os.MkdirAll(dir, 0o700); mkErr == nil {
			return dir, nil
		} else if runtime.GOOS != "android" {
			return "", mkErr
		}
	} else if runtime.GOOS != "android" {
		return "", err
	}
	if dir := AndroidConfigDir(os.Getenv, os.Executable, os.MkdirAll); dir != "" {
		return dir, nil
	}
	return "", fmt.Errorf("no writable config directory on android; set WANCTL_CONFIG_DIR")
}

// AndroidConfigDir finds somewhere writable to keep node state on Android,
// where $HOME is not dependable (for example under an adb shell).
func AndroidConfigDir(getenv func(string) string, executable func() (string, error), mkdirAll func(string, os.FileMode) error) string {
	var candidates []string
	if tmp := strings.TrimSpace(getenv("TMPDIR")); tmp != "" {
		candidates = append(candidates, filepath.Join(tmp, "wanctl"))
	}
	if self, err := executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(self), ".wanctl"))
	}
	candidates = append(candidates, "/data/local/tmp/.wanctl")
	for _, dir := range candidates {
		if err := mkdirAll(dir, 0o700); err == nil {
			return dir
		}
	}
	return ""
}
