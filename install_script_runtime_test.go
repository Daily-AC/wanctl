package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	wanrelease "wanctl/internal/release"
)

var (
	installTestRSAOnce sync.Once
	installTestRSAKey  *rsa.PrivateKey
	installTestRSAPEM  string
	installTestRSAErr  error

	installTestBinOnce sync.Once
	installTestBinDir  string
	installTestBinErr  error
)

func getInstallTestBinDir(t *testing.T) string {
	t.Helper()
	installTestBinOnce.Do(func() {
		// Build a hermetic immutable PATH containing symlinks ONLY to real system
		// utilities (including real openssl) plus our curl/uname shims. Caching in
		// a user-private content-addressed dir avoids re-writing identical #! shims
		// per test (which macOS syspolicyd serializes at ~300ms per fresh inode).
		requiredTools := []string{"openssl", "awk", "mktemp", "rm", "cat", "wc", "tr", "cp", "chmod", "mv", "mkdir", "dirname", "dd"}
		links := make([][2]string, 0, len(requiredTools)+2)
		for _, tool := range requiredTools {
			p, err := exec.LookPath(tool)
			if err != nil {
				installTestBinErr = fmt.Errorf("required host tool %q not found on PATH: %w", tool, err)
				return
			}
			links = append(links, [2]string{tool, p})
		}
		hasHasher := false
		for _, tool := range []string{"sha256sum", "shasum"} {
			if p, err := exec.LookPath(tool); err == nil {
				links = append(links, [2]string{tool, p})
				hasHasher = true
			}
		}
		if !hasHasher {
			installTestBinErr = fmt.Errorf("neither sha256sum nor shasum found on host PATH")
			return
		}
		// Mock curl: enforces HTTPS/TLS flags from install.sh and copies local files from MOCK_DIST_DIR.
		const curlShim = `#!/bin/sh
set -eu
out=""
url=""
saw_proto=0
saw_proto_redir=0
saw_tls=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    --proto) [ "$2" = "=https" ] && saw_proto=1; shift 2 ;;
    --proto-redir) [ "$2" = "=https" ] && saw_proto_redir=1; shift 2 ;;
    --tlsv1.2) saw_tls=1; shift ;;
    --max-filesize) shift 2 ;;
    -fL|-f|-L) shift ;;
    https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
if [ "$saw_proto" -ne 1 ] || [ "$saw_proto_redir" -ne 1 ] || [ "$saw_tls" -ne 1 ]; then
  echo "mock curl: install.sh dropped HTTPS/TLS hardening flags" >&2
  exit 99
fi
[ -n "$out" ] && [ -n "$url" ] || { echo "mock curl: missing url or -o" >&2; exit 2; }
file="${url##*/}"
src="$MOCK_DIST_DIR/$file"
[ -f "$src" ] || { echo "mock curl: 404 $file" >&2; exit 22; }
cp "$src" "$out"
`
		// Mock uname: returns deterministic OS/arch/operating-system values.
		const unameShim = `#!/bin/sh
set -eu
case "${1:-}" in
  -s) printf '%s\n' "${MOCK_UNAME_S:-Linux}" ;;
  -m) printf '%s\n' "${MOCK_UNAME_M:-x86_64}" ;;
  -o) printf '%s\n' "${MOCK_UNAME_O:-GNU/Linux}" ;;
  *) printf '%s\n' "${MOCK_UNAME_S:-Linux}" ;;
esac
`
		h := sha256.New()
		for _, kv := range links {
			fmt.Fprintf(h, "%s=%s\n", kv[0], kv[1])
		}
		fmt.Fprintf(h, "\x00%s\x00%s", curlShim, unameShim)
		dir := filepath.Join(os.TempDir(), fmt.Sprintf("wanctl-installbin-%d-%x", os.Getuid(), h.Sum(nil)[:8]))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			installTestBinErr = err
			return
		}
		for _, kv := range links {
			dst := filepath.Join(dir, kv[0])
			if _, err := os.Lstat(dst); err != nil {
				_ = os.Symlink(kv[1], dst)
			}
		}
		for _, shim := range [][2]string{{"curl", curlShim}, {"uname", unameShim}} {
			dst := filepath.Join(dir, shim[0])
			if fi, err := os.Stat(dst); err == nil && !fi.IsDir() && fi.Size() == int64(len(shim[1])) {
				continue
			}
			tmp, err := os.CreateTemp(dir, shim[0]+"-*")
			if err != nil {
				installTestBinErr = err
				return
			}
			tmpName := tmp.Name()
			if _, err := tmp.WriteString(shim[1]); err != nil {
				tmp.Close()
				os.Remove(tmpName)
				installTestBinErr = err
				return
			}
			if err := tmp.Chmod(0o755); err != nil {
				tmp.Close()
				os.Remove(tmpName)
				installTestBinErr = err
				return
			}
			if err := tmp.Close(); err != nil {
				os.Remove(tmpName)
				installTestBinErr = err
				return
			}
			if err := os.Rename(tmpName, dst); err != nil {
				os.Remove(tmpName)
				if _, serr := os.Stat(dst); serr != nil {
					installTestBinErr = err
					return
				}
			}
		}
		installTestBinDir = dir
	})
	if installTestBinErr != nil {
		t.Fatal(installTestBinErr)
	}
	return installTestBinDir
}

func getInstallTestRSAKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	installTestRSAOnce.Do(func() {
		var key *rsa.PrivateKey
		key, installTestRSAErr = rsa.GenerateKey(rand.Reader, 2048)
		if installTestRSAErr != nil {
			return
		}
		var der []byte
		der, installTestRSAErr = x509.MarshalPKIXPublicKey(&key.PublicKey)
		if installTestRSAErr != nil {
			return
		}
		installTestRSAKey = key
		installTestRSAPEM = strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})))
	})
	if installTestRSAErr != nil {
		t.Fatal(installTestRSAErr)
	}
	return installTestRSAKey, installTestRSAPEM
}

type installHarness struct {
	root        string
	scriptPath  string
	distDir     string
	binDir      string
	existingDir string
	homeDir     string
	destPath    string
	rsaKey      *rsa.PrivateKey
}

func newInstallHarness(t *testing.T) *installHarness {
	t.Helper()
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Fatalf("real openssl binary is required for install.sh verification tests: %v", err)
	}
	root := t.TempDir()
	distDir := filepath.Join(root, "dist")
	existingDir := filepath.Join(root, "existing")
	homeDir := filepath.Join(root, "home")
	destPath := filepath.Join(root, "installed", "wanctl")
	for _, dir := range []string{distDir, existingDir, homeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Reuse one 2048-bit RSA test signing keypair across subtests and render
	// scripts/install.sh.in with the exact substitutions build-release.sh performs.
	rsaKey, pubPEM := getInstallTestRSAKey(t)

	tmpl, err := os.ReadFile(filepath.Join("scripts", "install.sh.in"))
	if err != nil {
		t.Fatalf("read scripts/install.sh.in: %v", err)
	}
	rendered := strings.NewReplacer(
		"@WANCTL_RELEASE_RSA_PUBLIC_KEY_PEM@", pubPEM,
		"@WANCTL_RELEASE_BASE@", "https://releases.example.invalid",
		"@WANCTL_DEFAULT_RELAY@", "",
	).Replace(string(tmpl))
	if strings.Contains(rendered, "@WANCTL_") {
		t.Fatalf("unsubstituted @WANCTL_ placeholder left in rendered install.sh")
	}
	scriptPath := filepath.Join(root, "install.sh")
	if err := os.WriteFile(scriptPath, []byte(rendered), 0o755); err != nil {
		t.Fatal(err)
	}

	return &installHarness{
		root:        root,
		scriptPath:  scriptPath,
		distDir:     distDir,
		binDir:      getInstallTestBinDir(t),
		existingDir: existingDir,
		homeDir:     homeDir,
		destPath:    destPath,
		rsaKey:      rsaKey,
	}
}

type testArtifact struct {
	osName  string
	arch    string
	name    string
	content []byte
}

func (h *installHarness) stageSignedRelease(t *testing.T, version string, items []testArtifact) []byte {
	t.Helper()
	artifacts := make([]wanrelease.Artifact, 0, len(items))
	for _, it := range items {
		if err := os.WriteFile(filepath.Join(h.distDir, it.name), it.content, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(it.content)
		artifacts = append(artifacts, wanrelease.Artifact{
			OS:     it.osName,
			Arch:   it.arch,
			Name:   it.name,
			Size:   int64(len(it.content)),
			SHA256: hex.EncodeToString(sum[:]),
		})
	}
	manifest := wanrelease.Manifest{
		Schema:      1,
		Version:     version,
		PublishedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Artifacts:   artifacts,
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(filepath.Join(h.distDir, wanrelease.ManifestName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	sig, err := rsa.SignPKCS1v15(rand.Reader, h.rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.distDir, wanrelease.RSASignatureName), sig, 0o644); err != nil {
		t.Fatal(err)
	}
	return raw
}

func (h *installHarness) installMockExistingWanctl(t *testing.T, installedVersion string) string {
	t.Helper()
	p := filepath.Join(h.existingDir, "wanctl")
	script := "#!/bin/sh\nif [ \"${1:-}\" = version ]; then printf '%s\\n' '" + installedVersion + "'; exit 0; fi\nexit 0\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func (h *installHarness) run(t *testing.T, unameS, unameM, unameO, dest string) (string, error) {
	t.Helper()
	if dest == "" {
		dest = h.destPath
	}
	cmd := exec.Command("/bin/sh", h.scriptPath)
	cmd.Dir = h.root
	cmd.Env = []string{
		"PATH=" + h.existingDir + string(os.PathListSeparator) + h.binDir,
		"HOME=" + h.homeDir,
		"TMPDIR=" + h.root,
		"MOCK_DIST_DIR=" + h.distDir,
		"MOCK_UNAME_S=" + unameS,
		"MOCK_UNAME_M=" + unameM,
		"MOCK_UNAME_O=" + unameO,
		"WANCTL_BIN=" + dest,
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestInstallScript_ValidRSAAndSHA256Succeeds(t *testing.T) {
	t.Parallel()
	h := newInstallHarness(t)
	payload := []byte("#!/bin/sh\necho wanctl-v0.26.0-linux-amd64\n")
	h.stageSignedRelease(t, "v0.26.0", []testArtifact{
		{osName: "linux", arch: "amd64", name: "wanctl-linux-amd64", content: payload},
	})

	out, err := h.run(t, "Linux", "x86_64", "GNU/Linux", "")
	if err != nil {
		t.Fatalf("valid install.sh failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "verified and installed: "+h.destPath) {
		t.Fatalf("unexpected install output:\n%s", out)
	}
	got, err := os.ReadFile(h.destPath)
	if err != nil {
		t.Fatalf("read installed binary: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("installed bytes = %q, want %q", got, payload)
	}
	fi, err := os.Stat(h.destPath)
	if err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("installed binary not executable: mode=%v err=%v", fi.Mode(), err)
	}
}

func TestInstallScript_RejectsTamperedManifest(t *testing.T) {
	t.Parallel()
	h := newInstallHarness(t)
	payload := []byte("#!/bin/sh\necho clean-binary\n")
	raw := h.stageSignedRelease(t, "v0.26.0", []testArtifact{
		{osName: "linux", arch: "amd64", name: "wanctl-linux-amd64", content: payload},
	})

	// Tamper 1 byte in manifest.json (same length) without re-signing.
	tampered := bytes.Replace(raw, []byte("v0.26.0"), []byte("v0.26.1"), 1)
	if bytes.Equal(tampered, raw) || len(tampered) != len(raw) {
		t.Fatal("failed to construct same-length tampered manifest")
	}
	if err := os.WriteFile(filepath.Join(h.distDir, wanrelease.ManifestName), tampered, 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := h.run(t, "Linux", "x86_64", "GNU/Linux", "")
	if err == nil {
		t.Fatalf("tampered manifest was accepted!\n%s", out)
	}
	if _, statErr := os.Stat(h.destPath); !os.IsNotExist(statErr) {
		t.Fatalf("binary was installed despite tampered manifest")
	}
}

func TestInstallScript_RejectsTamperedBinarySameSize(t *testing.T) {
	t.Parallel()
	h := newInstallHarness(t)
	goodPayload := []byte("#!/bin/sh\necho GOOD_PAYLOAD_0001\n")
	evilPayload := []byte("#!/bin/sh\necho EVIL_PAYLOAD_0001\n")
	if len(goodPayload) != len(evilPayload) {
		t.Fatalf("test setup error: payload lengths differ (%d vs %d)", len(goodPayload), len(evilPayload))
	}

	h.stageSignedRelease(t, "v0.26.0", []testArtifact{
		{osName: "linux", arch: "amd64", name: "wanctl-linux-amd64", content: goodPayload},
	})
	// Overwrite ONLY the binary on disk with a different payload of the exact same byte length
	// so the size check passes and the SHA256 check itself must reject it.
	if err := os.WriteFile(filepath.Join(h.distDir, "wanctl-linux-amd64"), evilPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := h.run(t, "Linux", "x86_64", "GNU/Linux", "")
	if err == nil {
		t.Fatalf("same-size tampered binary was accepted!\n%s", out)
	}
	if !strings.Contains(out, "artifact sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error (not size mismatch), got:\n%s", out)
	}
	if _, statErr := os.Stat(h.destPath); !os.IsNotExist(statErr) {
		t.Fatalf("tampered binary was installed")
	}
}

func TestInstallScript_RejectsDowngradeAndSameVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		installed string
		target    string
	}{
		{"downgrade_patch", "v0.26.0", "v0.25.9"},
		{"downgrade_minor", "v0.26.0", "v0.25.0"},
		{"same_version", "v0.26.0", "v0.26.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newInstallHarness(t)
			existingPath := h.installMockExistingWanctl(t, tc.installed)
			beforeBytes, err := os.ReadFile(existingPath)
			if err != nil {
				t.Fatal(err)
			}
			h.stageSignedRelease(t, tc.target, []testArtifact{
				{osName: "linux", arch: "amd64", name: "wanctl-linux-amd64", content: []byte("new-payload")},
			})

			out, err := h.run(t, "Linux", "x86_64", "GNU/Linux", existingPath)
			if err == nil {
				t.Fatalf("install.sh allowed %s -> %s:\n%s", tc.installed, tc.target, out)
			}
			if !strings.Contains(out, "refusing release "+tc.target) {
				t.Fatalf("expected refusing release message, got:\n%s", out)
			}
			afterBytes, err := os.ReadFile(existingPath)
			if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatalf("existing binary was modified despite downgrade refusal")
			}
		})
	}
}

// TestInstallScript_AllowsBetaToStableUpgrade enforces the semver upgrade
// contract: a device running a pre-release (v0.26.0-beta.1) MUST be allowed to
// upgrade to the corresponding stable release (v0.26.0).
func TestInstallScript_AllowsBetaToStableUpgrade(t *testing.T) {
	t.Parallel()
	h := newInstallHarness(t)
	existingPath := h.installMockExistingWanctl(t, "v0.26.0-beta.1")
	stablePayload := []byte("#!/bin/sh\necho wanctl-v0.26.0-stable\n")
	h.stageSignedRelease(t, "v0.26.0", []testArtifact{
		{osName: "linux", arch: "amd64", name: "wanctl-linux-amd64", content: stablePayload},
	})

	out, err := h.run(t, "Linux", "x86_64", "GNU/Linux", existingPath)
	if err != nil {
		t.Fatalf("beta->stable upgrade (v0.26.0-beta.1 -> v0.26.0) failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, stablePayload) {
		t.Fatalf("installed bytes after beta->stable = %q, want %q", got, stablePayload)
	}
}

func TestInstallScript_MultiArtifactSelectsExactBinary(t *testing.T) {
	t.Parallel()
	linuxBin := []byte("#!/bin/sh\necho EXACT_LINUX_AMD64_RAW\n")
	linuxTar := []byte("FAKE_TAR_GZ_ARCHIVE_NOT_A_BINARY_LINUX_AMD64")
	androidBin := []byte("#!/bin/sh\necho EXACT_ANDROID_ARM64_RAW\n")
	androidAPK := []byte("FAKE_APK_ARCHIVE_NOT_A_BINARY_ANDROID_ARM64")
	darwinBin := []byte("#!/bin/sh\necho EXACT_DARWIN_ARM64_RAW\n")
	darwinTar := []byte("FAKE_TAR_GZ_ARCHIVE_NOT_A_BINARY_DARWIN_ARM64")

	manifestItems := []testArtifact{
		{osName: "android", arch: "arm64", name: "wanctl-android-arm64", content: androidBin},
		{osName: "android", arch: "arm64.apk", name: "wanctl-android-arm64.apk", content: androidAPK},
		{osName: "darwin", arch: "arm64", name: "wanctl-darwin-arm64", content: darwinBin},
		{osName: "darwin", arch: "arm64.tar.gz", name: "wanctl-darwin-arm64.tar.gz", content: darwinTar},
		{osName: "linux", arch: "amd64", name: "wanctl-linux-amd64", content: linuxBin},
		{osName: "linux", arch: "amd64.tar.gz", name: "wanctl-linux-amd64.tar.gz", content: linuxTar},
	}

	cases := []struct {
		name   string
		unameS string
		unameM string
		unameO string
		want   []byte
	}{
		{"linux_amd64_not_targz", "Linux", "x86_64", "GNU/Linux", linuxBin},
		{"android_arm64_not_apk", "Linux", "aarch64", "Android", androidBin},
		{"darwin_arm64_not_targz", "Darwin", "arm64", "Darwin", darwinBin},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newInstallHarness(t)
			h.stageSignedRelease(t, "v0.30.0", manifestItems)

			out, err := h.run(t, tc.unameS, tc.unameM, tc.unameO, "")
			if err != nil {
				t.Fatalf("install.sh (%s) failed: %v\n%s", tc.name, err, out)
			}
			got, err := os.ReadFile(h.destPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("selected wrong artifact: got %q, want %q", got, tc.want)
			}
		})
	}
}
