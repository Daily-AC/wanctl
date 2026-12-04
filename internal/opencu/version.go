package opencu

import (
	"encoding/json"
	"path/filepath"
)

const maxVersionManifestBytes = 16 << 10

// InstalledVersion is metadata-only discovery, run from the agent's single
// background reader so redirected-FS opens cannot block RPCs.
func InstalledVersion() string { return readInstalledVersion(versionManifestPath()) }

func readInstalledVersion(path string) string {
	if path == "" {
		return ""
	}
	raw, err := readRegular(path, maxVersionManifestBytes)
	if err != nil {
		return ""
	}
	m, err := parseManifest(raw)
	if err != nil {
		return ""
	}
	var version string
	if json.Unmarshal(m.Version, &version) != nil {
		return ""
	}
	return version
}

// Pure path policy; SYSTEM session 0 never falls back to its own LOCALAPPDATA.
func selectVersionManifestPath(systemSessionZero bool, local string, session uint32, profile func(uint32) (string, error)) string {
	if systemSessionZero {
		if session == 0 || session == ^uint32(0) {
			return ""
		}
		dir, err := profile(session)
		if err != nil || dir == "" {
			return ""
		}
		local = filepath.Join(dir, "AppData", "Local")
	}
	if local == "" {
		return ""
	}
	return filepath.Join(local, "OpenCU", "opencu.json")
}
