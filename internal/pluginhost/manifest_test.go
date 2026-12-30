package pluginhost

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"

	"wanctl/internal/release"
)

type signingFixture struct {
	private ed25519.PrivateKey
	id      string
}

func signer(t *testing.T) signingFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	trusted, revoked := release.TrustedPublicKeys, RevokedKeyIDs
	t.Cleanup(func() { release.TrustedPublicKeys = trusted; RevokedKeyIDs = revoked })
	release.TrustedPublicKeys = base64.StdEncoding.EncodeToString(pub)
	RevokedKeyIDs = ""
	return signingFixture{priv, release.KeyID(pub)}
}

func (s signingFixture) manifest(data []byte) Manifest {
	sum := sha256.Sum256(data)
	name := "remote-desktop"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return Manifest{Schema: 1, ID: "remote-desktop", Version: "1.0.0", HostAPI: 1, MinHost: "v1.1.0",
		KeyID: s.id, License: "MIT", Runtime: "stdio-v1", Privilege: "user",
		Ops: []string{"view", "control"}, Requires: []string{"desktop.view", "desktop.input"},
		Artifacts: []release.Artifact{{OS: runtime.GOOS, Arch: runtime.GOARCH, Name: name, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}},
	}
}

func (s signingFixture) sign(raw []byte) []byte {
	return ed25519.Sign(s.private, append([]byte(signatureDomain), raw...))
}

func (s signingFixture) bundle(m Manifest, data []byte) Bundle {
	raw, _ := json.Marshal(m)
	return Bundle{raw, s.sign(raw), bytes.NewReader(data)}
}

func TestManifestRawSignatureAndRotation(t *testing.T) {
	s := signer(t)
	m := s.manifest([]byte("sample"))
	raw, _ := json.MarshalIndent(m, "", "  ")
	sig := s.sign(raw)
	verify := func(raw, sig []byte, revoked ...string) error {
		_, _, err := VerifyManifest(raw, sig, "v1.2.0", revoked...)
		return err
	}
	if err := verify(raw, sig); err != nil {
		t.Fatal(err)
	}
	if err := verify(raw, sig, s.id); !errors.Is(err, ErrSignature) {
		t.Fatal("policy revocation ignored")
	}
	if err := verify(append(raw, '\n'), sig); !errors.Is(err, ErrSignature) {
		t.Fatal("reserialization accepted")
	}
	if err := verify(raw, ed25519.Sign(s.private, raw)); !errors.Is(err, ErrSignature) {
		t.Fatal("cross-protocol signature accepted")
	}
	if err := verify(raw, sig[:63]); !errors.Is(err, ErrSignature) {
		t.Fatal("short signature")
	}
	old := release.TrustedPublicKeys
	release.TrustedPublicKeys = ""
	if err := verify(raw, sig); !errors.Is(err, ErrSignature) {
		t.Fatal("empty trust store")
	}
	pub, _, _ := ed25519.GenerateKey(nil)
	release.TrustedPublicKeys = base64.StdEncoding.EncodeToString(pub)
	if err := verify(raw, sig); !errors.Is(err, ErrSignature) {
		t.Fatal("unknown key")
	}
	release.TrustedPublicKeys += "," + old
	if err := verify(raw, sig); err != nil {
		t.Fatal("rotation overlap rejected")
	}
	RevokedKeyIDs = "older," + s.id
	if err := verify(raw, sig); !errors.Is(err, ErrSignature) {
		t.Fatal("compiled revocation ignored")
	}
}

func TestManifestSchemaFailuresEvenWhenSigned(t *testing.T) {
	s := signer(t)
	data := []byte("sample")
	for name, mutate := range map[string]func(*Manifest){
		"schema":             func(m *Manifest) { m.Schema = 2 },
		"host-api":           func(m *Manifest) { m.HostAPI = 2 },
		"host-minimum":       func(m *Manifest) { m.MinHost = "2.0.0" },
		"bad-version":        func(m *Manifest) { m.Version = "01.0.1" },
		"not-user":           func(m *Manifest) { m.Privilege = "system" },
		"missing-privilege":  func(m *Manifest) { m.Privilege = "" },
		"runtime":            func(m *Manifest) { m.Runtime = "shell" },
		"license":            func(m *Manifest) { m.License = "unknown" },
		"op":                 func(m *Manifest) { m.Ops[0] = "install" },
		"duplicate-op":       func(m *Manifest) { m.Ops = append(m.Ops, "view") },
		"extra-cap":          func(m *Manifest) { m.Requires = append(m.Requires, "exec") },
		"duplicate-cap":      func(m *Manifest) { m.Requires = append(m.Requires, "desktop.view") },
		"missing-cap":        func(m *Manifest) { m.Requires = m.Requires[:1] },
		"path":               func(m *Manifest) { m.Artifacts[0].Name = "../tool" },
		"alternate-data":     func(m *Manifest) { m.Artifacts[0].Name = "x.exe:extra" },
		"id":                 func(m *Manifest) { m.ID = "../other" },
		"no-artifact":        func(m *Manifest) { m.Artifacts = nil },
		"duplicate-platform": func(m *Manifest) { m.Artifacts = append(m.Artifacts, m.Artifacts[0]) },
		"unsupported-os":     func(m *Manifest) { m.Artifacts[0].OS = "other" },
		"wrong-arch": func(m *Manifest) {
			m.Artifacts[0].Arch = "amd64"
			if runtime.GOARCH == "amd64" {
				m.Artifacts[0].Arch = "arm64"
			}
		},
		"size":  func(m *Manifest) { m.Artifacts[0].Size = release.MaxArtifactSize + 1 },
		"empty": func(m *Manifest) { m.Artifacts[0].Size = 0 },
		"hash":  func(m *Manifest) { m.Artifacts[0].SHA256 = "abc" },
		"upper": func(m *Manifest) { m.Artifacts[0].SHA256 = strings.Repeat("A", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			m := s.manifest(data)
			mutate(&m)
			b := s.bundle(m, data)
			if _, _, err := VerifyManifest(b.Manifest, b.Signature, "1.2.0"); err == nil {
				t.Fatal("accepted invalid manifest")
			}
		})
	}
	raw, _ := json.Marshal(s.manifest(data))
	for _, malformed := range []string{
		string(raw) + " true", string(raw) + "!", strings.Replace(string(raw), "{", `{"extra":0,`, 1),
		strings.Replace(string(raw), "{", `{"ID":"alias",`, 1),
		strings.Replace(string(raw), "{", `{"id":"duplicate",`, 1),
		strings.Replace(string(raw), `"sha256":`, `"sha256":"duplicate","sha256":`, 1),
		strings.Replace(string(raw), `"arch":`, `"unknown":true,"arch":`, 1),
		strings.Replace(string(raw), `"size":`, `"\u0073ize":1,"size":`, 1),
	} {
		if _, _, err := VerifyManifest([]byte(malformed), s.sign([]byte(malformed)), "1.2.0"); err == nil {
			t.Fatal("accepted invalid JSON schema")
		}
	}
	large := make([]byte, release.MaxManifestSize+1)
	if _, _, err := VerifyManifest(large, nil, "1.2.0"); !errors.Is(err, ErrManifest) {
		t.Fatal("manifest size limit")
	}
}
