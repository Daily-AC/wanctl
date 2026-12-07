package apppaths

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	// DefaultProfile is the built-in profile mapped directly to BaseDir for
	// seamless backward compatibility with single-config layouts.
	DefaultProfile = "default"
	// EnvProfile overrides the active profile for a process.
	EnvProfile = "WANCTL_PROFILE"

	activeProfileFile = "active-profile"
	profilesDirName   = "profiles"
)

var (
	activeProfileMu sync.RWMutex
	activeProfile   string
)

// ValidateProfileName checks whether name is a valid profile identifier
// ("default" or matching ^[a-z0-9][a-z0-9_-]{0,31}$).
func ValidateProfileName(name string) error {
	if len(name) == 0 || len(name) > 32 {
		return fmt.Errorf("invalid profile name %q: must be 1-32 characters matching [a-z0-9][a-z0-9_-]*", name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		lower := c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		extra := i > 0 && (c == '_' || c == '-')
		if !lower && !digit && !extra {
			return fmt.Errorf("invalid profile name %q: must match ^[a-z0-9][a-z0-9_-]{0,31}$", name)
		}
	}
	return nil
}

// ValidateNewProfileName validates a user-created profile name (rejecting "default").
func ValidateNewProfileName(name string) error {
	if err := ValidateProfileName(name); err != nil {
		return err
	}
	if name == DefaultProfile {
		return fmt.Errorf("profile name %q is reserved", DefaultProfile)
	}
	return nil
}

// SetActiveProfile sets the runtime profile override (e.g. from CLI --profile).
// Passing "" clears the override.
func SetActiveProfile(name string) error {
	if name == "" {
		activeProfileMu.Lock()
		activeProfile = ""
		activeProfileMu.Unlock()
		return nil
	}
	if err := ValidateProfileName(name); err != nil {
		return err
	}
	activeProfileMu.Lock()
	activeProfile = name
	activeProfileMu.Unlock()
	return nil
}

// ActiveProfileOverride returns the runtime profile set via SetActiveProfile, or "".
func ActiveProfileOverride() string {
	activeProfileMu.RLock()
	defer activeProfileMu.RUnlock()
	return activeProfile
}

// ActiveProfile resolves the effective profile name and source according to:
// SetActiveProfile > WANCTL_PROFILE > <BaseDir>/active-profile > "default".
func ActiveProfile() (name, source string, err error) {
	if override := ActiveProfileOverride(); override != "" {
		return override, "flag --profile", nil
	}
	if env := os.Getenv(EnvProfile); env != "" {
		if err := ValidateProfileName(env); err != nil {
			return "", "", fmt.Errorf("%s: %w", EnvProfile, err)
		}
		return env, "env " + EnvProfile, nil
	}
	base, err := BaseDir()
	if err != nil {
		return "", "", err
	}
	return activeProfileInBase(base)
}

func activeProfileInBase(base string) (name, source string, err error) {
	if override := ActiveProfileOverride(); override != "" {
		return override, "flag --profile", nil
	}
	if env := os.Getenv(EnvProfile); env != "" {
		if err := ValidateProfileName(env); err != nil {
			return "", "", fmt.Errorf("%s: %w", EnvProfile, err)
		}
		return env, "env " + EnvProfile, nil
	}
	data, err := os.ReadFile(filepath.Join(base, activeProfileFile))
	if os.IsNotExist(err) {
		return DefaultProfile, "default", nil
	}
	if err != nil {
		return "", "", err
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return DefaultProfile, "default", nil
	}
	if err := ValidateProfileName(val); err != nil {
		return "", "", fmt.Errorf("%s: %w", activeProfileFile, err)
	}
	return val, activeProfileFile, nil
}

// StoredActiveProfile reads <BaseDir>/active-profile directly (ignoring runtime
// flags and WANCTL_PROFILE), returning "default" if unset or empty.
func StoredActiveProfile() (string, error) {
	base, err := BaseDir()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(base, activeProfileFile))
	if os.IsNotExist(err) {
		return DefaultProfile, nil
	}
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return DefaultProfile, nil
	}
	if err := ValidateProfileName(val); err != nil {
		return "", fmt.Errorf("%s: %w", activeProfileFile, err)
	}
	return val, nil
}

// ProfileDir returns the directory path for profile name without creating a
// named profile subdirectory.
func ProfileDir(name string) (string, error) {
	if err := ValidateProfileName(name); err != nil {
		return "", err
	}
	base, err := BaseDir()
	if err != nil {
		return "", err
	}
	if name == DefaultProfile {
		return base, nil
	}
	return filepath.Join(base, profilesDirName, name), nil
}

// ProfilesRoot returns <BaseDir>/profiles.
func ProfilesRoot() (string, error) {
	base, err := BaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, profilesDirName), nil
}

func activeConfigDir() (string, error) {
	base, err := BaseDir()
	if err != nil {
		return "", err
	}
	name, _, err := activeProfileInBase(base)
	if err != nil {
		return "", err
	}
	if name == DefaultProfile {
		return base, nil
	}
	dir := filepath.Join(base, profilesDirName, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// ListProfiles returns "default" followed by all valid named profile directories
// under <BaseDir>/profiles in sorted order.
func ListProfiles() ([]string, error) {
	base, err := BaseDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(base, profilesDirName))
	if os.IsNotExist(err) {
		return []string{DefaultProfile}, nil
	}
	if err != nil {
		return nil, err
	}
	var named []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if err := ValidateNewProfileName(e.Name()); err != nil {
			continue
		}
		named = append(named, e.Name())
	}
	sort.Strings(named)
	return append([]string{DefaultProfile}, named...), nil
}

// ProfileExists reports whether profile name exists ("default" always exists).
func ProfileExists(name string) (bool, error) {
	if err := ValidateProfileName(name); err != nil {
		return false, err
	}
	if name == DefaultProfile {
		return true, nil
	}
	dir, err := ProfileDir(name)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(dir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// SaveActiveProfile persists name to <BaseDir>/active-profile atomically.
func SaveActiveProfile(name string) error {
	exists, err := ProfileExists(name)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("profile %q does not exist", name)
	}
	base, err := BaseDir()
	if err != nil {
		return err
	}
	target := filepath.Join(base, activeProfileFile)
	tmp, err := os.CreateTemp(base, activeProfileFile+".*.tmp")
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
	if _, err := tmp.WriteString(name + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}
