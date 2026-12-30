// Package pluginhost verifies and runs signed, user-mode extensions over a
// dedicated framed connection. Signing authenticates code. Isolation requires separate enforcement.
package pluginhost

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"wanctl/internal/protocol"
	"wanctl/internal/release"
)

const (
	HostAPI         = 1
	signatureDomain = "wanctl/plugin/v1\x00"
	manifestName    = "plugin.json"
	signatureName   = "plugin.json.sig"
)

var (
	ErrManifest  = errors.New("invalid_plugin_manifest")
	ErrSignature = errors.New("untrusted_plugin_signature")
	ErrPlatform  = errors.New("unsupported_plugin_platform")
	ErrVersion   = errors.New("incompatible_plugin_version")
	// Additional denylist compiled with -ldflags -X, independent of key rotation.
	RevokedKeyIDs string
)

type Manifest struct {
	Schema    int                `json:"schema"`
	ID        string             `json:"id"`
	Version   string             `json:"version"`
	HostAPI   int                `json:"host_api"`
	MinHost   string             `json:"min_host"`
	KeyID     string             `json:"key_id"`
	License   string             `json:"license"`
	Runtime   string             `json:"runtime"`
	Privilege string             `json:"privilege"`
	Ops       []string           `json:"ops"`
	Requires  []string           `json:"requires"`
	Artifacts []release.Artifact `json:"artifacts"`
}

// Admission, validation and dispatch share a closed v1 capability vocabulary.
// New plugins and methods require explicit host support.
func capability(id, op string) string {
	switch id {
	case "tunnel":
		if op == "connect" {
			return NetworkConnect
		}
	case "remote-desktop":
		switch op {
		case "view":
			return "desktop.view"
		case "control":
			return "desktop.input"
		}
	case "opencu":
		switch op {
		case "discover":
			return "desktop.view"
		case "call":
			return "desktop.input"
		}
	}
	return ""
}

func (m Manifest) permits(op string) bool {
	required := capability(m.ID, op)
	return required != "" && slices.Contains(m.Ops, op) && slices.Contains(m.Requires, required)
}

func validCapabilities(m Manifest) bool {
	if len(m.Ops) == 0 || len(m.Ops) > 8 || len(m.Requires) == 0 || len(m.Requires) > 8 {
		return false
	}
	needed := map[string]bool{}
	for i, op := range m.Ops {
		if !m.permits(op) || slices.Contains(m.Ops[:i], op) {
			return false
		}
		needed[capability(m.ID, op)] = true
	}
	for _, cap := range m.Requires {
		if !needed[cap] {
			return false
		}
		delete(needed, cap)
	}
	return len(needed) == 0
}

func versionTag(v string) string { return "v" + strings.TrimPrefix(v, "v") }

var artifactName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,95}$`)

func validArtifact(a release.Artifact) bool {
	if a.Size <= 0 || a.Size > release.MaxArtifactSize || len(a.SHA256) != sha256.Size*2 || strings.ToLower(a.SHA256) != a.SHA256 {
		return false
	}
	if _, err := hex.DecodeString(a.SHA256); err != nil {
		return false
	}
	if a.Arch != "amd64" && a.Arch != "arm64" && a.Arch != "386" && a.Arch != "arm" {
		return false
	}
	name := a.Name
	switch a.OS {
	case "linux", "darwin":
	case "windows":
		if !strings.HasSuffix(name, ".exe") {
			return false
		}
		name = strings.TrimSuffix(name, ".exe")
		if name == "con" || name == "prn" || name == "aux" || name == "nul" ||
			len(name) == 4 && (strings.HasPrefix(name, "lpt") || strings.HasPrefix(name, "com")) && name[3] >= '0' && name[3] <= '9' {
			return false
		}
	default:
		return false
	}
	return artifactName.MatchString(name)
}

func compiledRevocation(id string) bool {
	for _, entry := range strings.Split(RevokedKeyIDs, ",") {
		if strings.EqualFold(strings.TrimSpace(entry), id) {
			return true
		}
	}
	return false
}

// VerifyManifest checks a detached binary signature over the exact input.
// Only release build keys can grant trust. Callers may add revocations.
func VerifyManifest(raw, sig []byte, hostVersion string, revoked ...string) (Manifest, release.Artifact, error) {
	var zero Manifest
	var selected release.Artifact
	var m Manifest
	if len(raw) == 0 || len(raw) > release.MaxManifestSize || protocol.DecodeStrict(raw, &m) != nil {
		return zero, selected, ErrManifest
	}
	keys, err := release.ParseTrustedKeys(release.TrustedPublicKeys)
	pub, ok := keys[m.KeyID]
	if err != nil || !ok || release.KeyID(pub) != m.KeyID || slices.Contains(revoked, m.KeyID) ||
		compiledRevocation(m.KeyID) ||
		len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, append([]byte(signatureDomain), raw...), sig) {
		return zero, selected, ErrSignature
	}
	if m.Schema != 1 || m.HostAPI != HostAPI || m.Runtime != "stdio-v1" || m.Privilege != "user" ||
		m.License != "MIT" && m.License != "Apache-2.0" || !validCapabilities(m) ||
		len(m.Artifacts) == 0 || len(m.Artifacts) > 32 {
		return zero, selected, ErrManifest
	}
	if cmp, err := release.CompareVersions(versionTag(hostVersion), versionTag(m.MinHost)); err != nil || cmp < 0 ||
		len(m.Version) > 64 || len(m.MinHost) > 64 || release.ValidateVersion(versionTag(m.Version)) != nil {
		return zero, selected, ErrVersion
	}
	seen := make(map[string]bool)
	for _, a := range m.Artifacts {
		key := a.OS + "/" + a.Arch
		if seen[key] || !validArtifact(a) {
			return zero, release.Artifact{}, ErrManifest
		}
		seen[key] = true
		if a.OS == runtime.GOOS && a.Arch == runtime.GOARCH {
			selected = a
		}
	}
	if selected.Name == "" {
		return zero, selected, ErrPlatform
	}
	return m, selected, nil
}
