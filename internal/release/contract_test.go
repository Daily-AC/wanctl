package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type failingWriter struct {
	failAfter int
	written   int
	err       error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.written >= w.failAfter {
		return 0, w.err
	}
	remain := w.failAfter - w.written
	if len(p) <= remain {
		w.written += len(p)
		return len(p), nil
	}
	w.written += remain
	return remain, w.err
}

type failingReader struct {
	data []byte
	pos  int
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

type countingZeroReader struct {
	read int64
}

func (r *countingZeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	r.read += int64(len(p))
	return len(p), nil
}

func mustGenKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	return pub, priv
}

func makeArtifact(goos, goarch string, payload []byte) Artifact {
	sum := sha256.Sum256(payload)
	return Artifact{
		OS:     goos,
		Arch:   goarch,
		Name:   ArtifactName(goos, goarch),
		Size:   int64(len(payload)),
		SHA256: hex.EncodeToString(sum[:]),
	}
}

func TestVerifyArtifactSameSizeOneBitFlipTruncatedOversizeAndIOErrors(t *testing.T) {
	orig := []byte("wanctl-signed-release-binary-payload-0123456789abcdef")
	artifact := makeArtifact("linux", "amd64", orig)

	t.Run("valid payload copies exact bytes", func(t *testing.T) {
		var dst bytes.Buffer
		if err := VerifyArtifact(bytes.NewReader(orig), &dst, artifact); err != nil {
			t.Fatalf("VerifyArtifact valid: %v", err)
		}
		if !bytes.Equal(dst.Bytes(), orig) {
			t.Fatalf("copied bytes differ: got %q, want %q", dst.Bytes(), orig)
		}
	})

	// Mutation-resilient check: exact same size with a single bit flipped.
	// Deleting the SHA256 check would pass the size check and fail this test.
	for _, tc := range []struct {
		name string
		idx  int
		mask byte
	}{
		{"first byte bit 0", 0, 0x01},
		{"middle byte bit 3", len(orig) / 2, 0x08},
		{"last byte bit 7", len(orig) - 1, 0x80},
	} {
		t.Run("same-size 1-bit flip "+tc.name, func(t *testing.T) {
			flipped := append([]byte(nil), orig...)
			flipped[tc.idx] ^= tc.mask
			if int64(len(flipped)) != artifact.Size {
				t.Fatalf("fixture size changed: %d vs %d", len(flipped), artifact.Size)
			}
			err := VerifyArtifact(bytes.NewReader(flipped), &bytes.Buffer{}, artifact)
			if err == nil {
				t.Fatal("accepted same-size 1-bit flipped artifact")
			}
			if !strings.Contains(strings.ToLower(err.Error()), "sha256") {
				t.Fatalf("expected sha256 mismatch error, got: %v", err)
			}
		})
	}

	t.Run("truncated stream", func(t *testing.T) {
		for _, trunc := range [][]byte{orig[:len(orig)-1], orig[:1], nil} {
			err := VerifyArtifact(bytes.NewReader(trunc), &bytes.Buffer{}, artifact)
			if err == nil {
				t.Fatalf("accepted truncated stream len=%d (want %d)", len(trunc), artifact.Size)
			}
			if !strings.Contains(strings.ToLower(err.Error()), "size") {
				t.Fatalf("expected size mismatch error for len=%d, got: %v", len(trunc), err)
			}
		}
	})

	t.Run("oversized stream is bounded", func(t *testing.T) {
		cr := &countingZeroReader{}
		err := VerifyArtifact(cr, io.Discard, artifact)
		if err == nil {
			t.Fatal("accepted oversized stream")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "size") {
			t.Fatalf("expected size mismatch error, got: %v", err)
		}
		if cr.read > artifact.Size+1 {
			t.Fatalf("VerifyArtifact read %d bytes from unbounded stream, want <= %d", cr.read, artifact.Size+1)
		}
	})

	t.Run("dst write error immediate and mid-stream", func(t *testing.T) {
		errDiskFull := errors.New("simulated disk full")
		for _, after := range []int{0, len(orig) / 2} {
			err := VerifyArtifact(bytes.NewReader(orig), &failingWriter{failAfter: after, err: errDiskFull}, artifact)
			if !errors.Is(err, errDiskFull) {
				t.Fatalf("failAfter=%d: expected error wrapping errDiskFull, got: %v", after, err)
			}
		}
	})

	t.Run("source read error", func(t *testing.T) {
		errReset := errors.New("simulated connection reset")
		err := VerifyArtifact(&failingReader{data: orig[:10], err: errReset}, &bytes.Buffer{}, artifact)
		if !errors.Is(err, errReset) {
			t.Fatalf("expected error wrapping errReset, got: %v", err)
		}
	})
}

func TestSelectExactContract(t *testing.T) {
	linuxArt := makeArtifact("linux", "amd64", []byte("linux-bin"))
	winArt := makeArtifact("windows", "amd64", []byte("win-bin"))
	apkArt := makeArtifact("android", APKArch("arm64"), []byte("apk-bin"))

	stableManifest := Manifest{
		Schema:      1,
		Version:     "v1.5.0",
		PublishedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		Artifacts:   []Artifact{linuxArt, winArt, apkArt},
	}
	betaManifest := Manifest{
		Schema:      1,
		Version:     "v1.6.0-beta.2",
		PublishedAt: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC),
		Artifacts:   []Artifact{linuxArt},
	}

	t.Run("exact match stable and windows and apk", func(t *testing.T) {
		got, err := SelectExact(stableManifest, "linux", "amd64", "v1.5.0")
		if err != nil || got != linuxArt {
			t.Fatalf("SelectExact linux = %#v, %v", got, err)
		}
		gotWin, err := SelectExact(stableManifest, "windows", "amd64", "v1.5.0")
		if err != nil || gotWin != winArt || gotWin.Name != "wanctl-windows-amd64.exe" {
			t.Fatalf("SelectExact windows = %#v, %v", gotWin, err)
		}
		gotAPK, err := SelectExact(stableManifest, "android", AndroidAPKArch, "v1.5.0")
		if err != nil || gotAPK != apkArt || gotAPK.Name != "wanctl-android-arm64.apk" {
			t.Fatalf("SelectExact android apk = %#v, %v", gotAPK, err)
		}
	})

	t.Run("exact match allows explicit beta selection", func(t *testing.T) {
		got, err := SelectExact(betaManifest, "linux", "amd64", "v1.6.0-beta.2")
		if err != nil || got != linuxArt {
			t.Fatalf("SelectExact beta = %#v, %v", got, err)
		}
	})

	t.Run("version mismatch returns ExactVersionMismatchError", func(t *testing.T) {
		_, err := SelectExact(stableManifest, "linux", "amd64", "v1.4.9")
		var mismatch *ExactVersionMismatchError
		if !errors.As(err, &mismatch) {
			t.Fatalf("want *ExactVersionMismatchError, got %T: %v", err, err)
		}
		if mismatch.Offered != "v1.5.0" || mismatch.Requested != "v1.4.9" {
			t.Fatalf("unexpected mismatch fields: %+v", mismatch)
		}

		_, err = SelectExact(stableManifest, "linux", "amd64", "v1.5.0-beta.1")
		mismatch = nil
		if !errors.As(err, &mismatch) || mismatch.Offered != "v1.5.0" || mismatch.Requested != "v1.5.0-beta.1" {
			t.Fatalf("stable vs beta mismatch = %+v, err=%v", mismatch, err)
		}
	})

	t.Run("invalid requested version grammar", func(t *testing.T) {
		for _, bad := range []string{"", "dev", "1.5.0", "v01.5.0", "v1.5", "v1.5.0-beta.0", "v1.5.0-beta.01", "v1.5.0+meta", "v1.5.0\n"} {
			_, err := SelectExact(stableManifest, "linux", "amd64", bad)
			if err == nil {
				t.Errorf("accepted invalid requested version %q", bad)
				continue
			}
			var mismatch *ExactVersionMismatchError
			if errors.As(err, &mismatch) {
				t.Errorf("invalid version %q returned ExactVersionMismatchError instead of grammar error", bad)
			}
		}
	})

	t.Run("missing platform", func(t *testing.T) {
		_, err := SelectExact(stableManifest, "darwin", "arm64", "v1.5.0")
		if err == nil {
			t.Fatal("expected error for missing platform")
		}
		var mismatch *ExactVersionMismatchError
		if errors.As(err, &mismatch) {
			t.Fatalf("missing platform returned ExactVersionMismatchError: %v", err)
		}
	})
}

func TestVerifyDirectoryValidMissingTamperedAndSizeMismatch(t *testing.T) {
	pub, priv := mustGenKey(t)
	trusted := base64.StdEncoding.EncodeToString(pub)

	linuxPayload := []byte("elf-linux-binary-contents-123456")
	winPayload := []byte("pe-windows-binary-contents-abcdef")
	artifacts := []Artifact{
		makeArtifact("linux", "amd64", linuxPayload),
		makeArtifact("windows", "amd64", winPayload),
	}
	m := Manifest{
		Schema:      1,
		Version:     "v2.1.0",
		PublishedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		Artifacts:   artifacts,
	}
	manifestRaw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	sigRaw := ed25519.Sign(priv, manifestRaw)

	setupDir := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, artifacts[0].Name), linuxPayload, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, artifacts[1].Name), winPayload, 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("valid directory", func(t *testing.T) {
		dir := setupDir(t)
		if err := VerifyDirectory(dir, manifestRaw, sigRaw, trusted); err != nil {
			t.Fatalf("VerifyDirectory valid: %v", err)
		}
	})

	t.Run("missing artifact file", func(t *testing.T) {
		dir := setupDir(t)
		if err := os.Remove(filepath.Join(dir, artifacts[1].Name)); err != nil {
			t.Fatal(err)
		}
		if err := VerifyDirectory(dir, manifestRaw, sigRaw, trusted); err == nil {
			t.Fatal("VerifyDirectory accepted directory with missing file")
		}
	})

	t.Run("same-size 1-bit tampered file", func(t *testing.T) {
		dir := setupDir(t)
		tampered := append([]byte(nil), linuxPayload...)
		tampered[5] ^= 0x01
		if err := os.WriteFile(filepath.Join(dir, artifacts[0].Name), tampered, 0o644); err != nil {
			t.Fatal(err)
		}
		err := VerifyDirectory(dir, manifestRaw, sigRaw, trusted)
		if err == nil {
			t.Fatal("VerifyDirectory accepted same-size tampered file")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "sha256") {
			t.Fatalf("expected sha256 error, got: %v", err)
		}
	})

	t.Run("size mismatch truncated and extended", func(t *testing.T) {
		for name, mutated := range map[string][]byte{
			"truncated": winPayload[:len(winPayload)-1],
			"extended":  append(append([]byte(nil), winPayload...), 'Z'),
		} {
			t.Run(name, func(t *testing.T) {
				dir := setupDir(t)
				if err := os.WriteFile(filepath.Join(dir, artifacts[1].Name), mutated, 0o644); err != nil {
					t.Fatal(err)
				}
				err := VerifyDirectory(dir, manifestRaw, sigRaw, trusted)
				if err == nil {
					t.Fatalf("VerifyDirectory accepted %s artifact", name)
				}
				if !strings.Contains(strings.ToLower(err.Error()), "size") {
					t.Fatalf("expected size mismatch error, got: %v", err)
				}
			})
		}
	})
}

func TestParseTrustedKeysAndVerifyManifestRotationAndFailureModes(t *testing.T) {
	pub1, priv1 := mustGenKey(t)
	pub2, priv2 := mustGenKey(t)
	_, privUntrusted := mustGenKey(t)

	k1 := base64.StdEncoding.EncodeToString(pub1)
	k2 := base64.StdEncoding.EncodeToString(pub2)
	rotatedTrusted := " " + k1 + " , " + k2 + " "

	m := Manifest{
		Schema:      1,
		Version:     "v3.0.0",
		PublishedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Artifacts:   []Artifact{makeArtifact("linux", "amd64", []byte("bin"))},
	}
	manifestRaw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("2-key rotation accepts key 1 or key 2 and rejects key 3", func(t *testing.T) {
		keys, err := ParseTrustedKeys(rotatedTrusted)
		if err != nil {
			t.Fatalf("ParseTrustedKeys: %v", err)
		}
		if len(keys) != 2 {
			t.Fatalf("parsed %d keys, want 2", len(keys))
		}
		if !bytes.Equal(keys[KeyID(pub1)], pub1) || !bytes.Equal(keys[KeyID(pub2)], pub2) {
			t.Fatalf("KeyID map entries do not match public keys")
		}

		sig1 := ed25519.Sign(priv1, manifestRaw)
		if _, err := VerifyManifest(manifestRaw, sig1, rotatedTrusted); err != nil {
			t.Fatalf("VerifyManifest with key 1 failed: %v", err)
		}
		sig2 := ed25519.Sign(priv2, manifestRaw)
		if _, err := VerifyManifest(manifestRaw, sig2, rotatedTrusted); err != nil {
			t.Fatalf("VerifyManifest with key 2 failed: %v", err)
		}
		sig3 := ed25519.Sign(privUntrusted, manifestRaw)
		if _, err := VerifyManifest(manifestRaw, sig3, rotatedTrusted); err == nil {
			t.Fatal("VerifyManifest accepted signature from untrusted key 3")
		}
	})

	t.Run("invalid base64 and wrong key length fail closed", func(t *testing.T) {
		cases := map[string]string{
			"invalid base64":      "!!!not-base64!!!",
			"31-byte key":         base64.StdEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize-1)),
			"33-byte key":         base64.StdEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize+1)),
			"valid plus bad item": k1 + ",not-valid-base64",
			"valid plus short":    k1 + "," + base64.StdEncoding.EncodeToString(make([]byte, 16)),
		}
		for name, raw := range cases {
			t.Run(name, func(t *testing.T) {
				if _, err := ParseTrustedKeys(raw); err == nil {
					t.Fatalf("ParseTrustedKeys(%q) accepted invalid input", raw)
				}
			})
		}
	})

	t.Run("empty trusted keys fail closed", func(t *testing.T) {
		sig := ed25519.Sign(priv1, manifestRaw)
		for _, empty := range []string{"", "   ", ",", " , , "} {
			if _, err := ParseTrustedKeys(empty); err == nil {
				t.Errorf("ParseTrustedKeys(%q) succeeded", empty)
			}
			if _, err := VerifyManifest(manifestRaw, sig, empty); err == nil {
				t.Errorf("VerifyManifest with trusted=%q succeeded", empty)
			}
		}
	})

	t.Run("bad signature length != 64 and 1-bit flipped signature", func(t *testing.T) {
		sig := ed25519.Sign(priv1, manifestRaw)
		for _, badLen := range [][]byte{
			nil,
			{},
			sig[:ed25519.SignatureSize-1],
			append(append([]byte(nil), sig...), 0x00),
			bytes.Repeat([]byte{0xaa}, 128),
		} {
			if _, err := VerifyManifest(manifestRaw, badLen, k1); err == nil {
				t.Errorf("VerifyManifest accepted signature of length %d", len(badLen))
			}
		}
		flippedSig := append([]byte(nil), sig...)
		flippedSig[0] ^= 0x01
		if _, err := VerifyManifest(manifestRaw, flippedSig, k1); err == nil {
			t.Fatal("VerifyManifest accepted 1-bit flipped signature")
		}
	})

	t.Run("trailing JSON data rejected even when validly signed", func(t *testing.T) {
		for _, suffix := range []string{" {}", " null", " 123", ` "extra"`, " trailing"} {
			withTrailing := append(append([]byte(nil), manifestRaw...), suffix...)
			sig := ed25519.Sign(priv1, withTrailing)
			if _, err := ParseManifest(withTrailing); err == nil {
				t.Errorf("ParseManifest accepted trailing data %q", suffix)
			}
			if _, err := VerifyManifest(withTrailing, sig, k1); err == nil {
				t.Errorf("VerifyManifest accepted signed manifest with trailing data %q", suffix)
			}
		}
	})
}

func TestParseManifestValidationBoundaries(t *testing.T) {
	validSHA := strings.Repeat("a", 64)
	validBase := func() Manifest {
		return Manifest{
			Schema:      1,
			Version:     "v1.2.3",
			PublishedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
			Artifacts: []Artifact{{
				OS:     "linux",
				Arch:   "amd64",
				Name:   "wanctl-linux-amd64",
				Size:   1024,
				SHA256: validSHA,
			}},
		}
	}

	marshal := func(t *testing.T, m Manifest) []byte {
		t.Helper()
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("exact artifact size boundaries accepted", func(t *testing.T) {
		for _, sz := range []int64{1, MaxArtifactSize} {
			m := validBase()
			m.Artifacts[0].Size = sz
			if _, err := ParseManifest(marshal(t, m)); err != nil {
				t.Errorf("boundary Size=%d rejected: %v", sz, err)
			}
		}
	})

	rejectCases := []struct {
		name   string
		mutate func(*Manifest)
	}{
		{"path traversal ../x", func(m *Manifest) { m.Artifacts[0].Name = "../x" }},
		{"path traversal ../wanctl-linux-amd64", func(m *Manifest) { m.Artifacts[0].Name = "../wanctl-linux-amd64" }},
		{"nested path sub/wanctl-linux-amd64", func(m *Manifest) { m.Artifacts[0].Name = "sub/wanctl-linux-amd64" }},
		{"absolute path /wanctl-linux-amd64", func(m *Manifest) { m.Artifacts[0].Name = "/wanctl-linux-amd64" }},
		{"name mismatch wrong platform", func(m *Manifest) { m.Artifacts[0].Name = "wanctl-darwin-amd64" }},
		{"windows name missing .exe", func(m *Manifest) {
			m.Artifacts[0].OS = "windows"
			m.Artifacts[0].Name = "wanctl-windows-amd64"
		}},
		{"size zero", func(m *Manifest) { m.Artifacts[0].Size = 0 }},
		{"size negative", func(m *Manifest) { m.Artifacts[0].Size = -1 }},
		{"size over MaxArtifactSize", func(m *Manifest) { m.Artifacts[0].Size = MaxArtifactSize + 1 }},
		{"uppercase sha256", func(m *Manifest) { m.Artifacts[0].SHA256 = strings.ToUpper(validSHA) }},
		{"mixed-case sha256", func(m *Manifest) { m.Artifacts[0].SHA256 = "A" + validSHA[1:] }},
		{"short sha256", func(m *Manifest) { m.Artifacts[0].SHA256 = validSHA[:62] }},
		{"long sha256", func(m *Manifest) { m.Artifacts[0].SHA256 = validSHA + "aa" }},
		{"non-hex sha256", func(m *Manifest) { m.Artifacts[0].SHA256 = strings.Repeat("g", 64) }},
		{"duplicate os/arch", func(m *Manifest) {
			m.Artifacts = append(m.Artifacts, m.Artifacts[0])
		}},
		{"schema 0", func(m *Manifest) { m.Schema = 0 }},
		{"schema 2", func(m *Manifest) { m.Schema = 2 }},
		{"schema negative", func(m *Manifest) { m.Schema = -1 }},
		{"zero published_at", func(m *Manifest) { m.PublishedAt = time.Time{} }},
		{"empty artifacts", func(m *Manifest) { m.Artifacts = nil }},
		{"empty os", func(m *Manifest) { m.Artifacts[0].OS = "" }},
		{"empty arch", func(m *Manifest) { m.Artifacts[0].Arch = "" }},
		{"empty name", func(m *Manifest) { m.Artifacts[0].Name = "" }},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			m := validBase()
			tc.mutate(&m)
			if _, err := ParseManifest(marshal(t, m)); err == nil {
				t.Fatalf("ParseManifest unexpectedly accepted %s", tc.name)
			}
		})
	}

	t.Run("empty raw manifest", func(t *testing.T) {
		if _, err := ParseManifest(nil); err == nil {
			t.Fatal("ParseManifest accepted nil")
		}
		if _, err := ParseManifest([]byte{}); err == nil {
			t.Fatal("ParseManifest accepted empty slice")
		}
	})
}
