package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	wanrelease "wanctl/internal/release"
)

type releaseFixture struct {
	dir        string
	edPub      ed25519.PublicKey
	edPriv     ed25519.PrivateKey
	edPubPath  string
	rsaKey     *rsa.PrivateKey
	rsaPubPath string
}

func createAndSignFixture(t *testing.T, version string) releaseFixture {
	t.Helper()
	dir := t.TempDir()
	artifacts := map[string][]byte{
		"wanctl-linux-amd64":       []byte("synthetic-elf-linux-amd64-binary-payload-0123456789"),
		"wanctl-darwin-arm64":      []byte("synthetic-macho-darwin-arm64-binary-payload-abcdef"),
		"wanctl-windows-amd64.exe": []byte("synthetic-pe-windows-amd64-binary-payload-9876543210"),
		"wanctl-android-arm64.apk": []byte("synthetic-apk-android-arm64-archive-payload-xyz"),
	}
	for name, body := range artifacts {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	rsaKey := testKey(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}

	t.Setenv("WANCTL_RELEASE_SIGNING_KEY", base64.StdEncoding.EncodeToString(edPriv.Seed()))
	t.Setenv("WANCTL_RELEASE_RSA_KEY", base64.StdEncoding.EncodeToString(pkcs8))

	if err := create(version, dir); err != nil {
		t.Fatalf("create(%s): %v", version, err)
	}
	if err := sign(dir); err != nil {
		t.Fatalf("sign: %v", err)
	}

	keyDir := t.TempDir()
	edPubPath := filepath.Join(keyDir, "release-public.pem")
	rsaPubPath := filepath.Join(keyDir, "release-public-rsa.pem")
	writePublicKeyPEM(t, edPubPath, edPub)
	writePublicKeyPEM(t, rsaPubPath, &rsaKey.PublicKey)

	return releaseFixture{
		dir:        dir,
		edPub:      edPub,
		edPriv:     edPriv,
		edPubPath:  edPubPath,
		rsaKey:     rsaKey,
		rsaPubPath: rsaPubPath,
	}
}

func TestCreateSignVerifyRoundTripEd25519AndRSA(t *testing.T) {
	fx := createAndSignFixture(t, "v1.4.2")

	// Signature files must exist with expected properties.
	edSig, err := os.ReadFile(filepath.Join(fx.dir, wanrelease.SignatureName))
	if err != nil {
		t.Fatalf("read ed25519 sig: %v", err)
	}
	if len(edSig) != ed25519.SignatureSize {
		t.Fatalf("ed25519 sig len = %d, want %d", len(edSig), ed25519.SignatureSize)
	}
	rsaSig, err := os.ReadFile(filepath.Join(fx.dir, wanrelease.RSASignatureName))
	if err != nil {
		t.Fatalf("read rsa sig: %v", err)
	}
	if len(rsaSig) != fx.rsaKey.Size() {
		t.Fatalf("rsa sig len = %d, want %d", len(rsaSig), fx.rsaKey.Size())
	}

	// Verify with RSA key taken from WANCTL_RELEASE_RSA_KEY env var (CI path).
	if err := verify(fx.dir, fx.edPubPath, ""); err != nil {
		t.Fatalf("verify (env RSA key): %v", err)
	}

	// Verify in publisher mode with BOTH private keys removed from env.
	t.Setenv("WANCTL_RELEASE_SIGNING_KEY", "")
	t.Setenv("WANCTL_RELEASE_RSA_KEY", "")
	if err := verify(fx.dir, fx.edPubPath, fx.rsaPubPath); err != nil {
		t.Fatalf("verify (publisher PEM-only mode): %v", err)
	}

	// Wrong Ed25519 public key must fail.
	otherEdPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	wrongEdPath := filepath.Join(t.TempDir(), "wrong-ed.pem")
	writePublicKeyPEM(t, wrongEdPath, otherEdPub)
	if err := verify(fx.dir, wrongEdPath, fx.rsaPubPath); err == nil {
		t.Fatal("verify accepted release with wrong Ed25519 public key")
	}

	// Wrong RSA public key must fail.
	otherRSA := testKey(t)
	wrongRSAPath := filepath.Join(t.TempDir(), "wrong-rsa.pem")
	writePublicKeyPEM(t, wrongRSAPath, &otherRSA.PublicKey)
	if err := verify(fx.dir, fx.edPubPath, wrongRSAPath); err == nil {
		t.Fatal("verify accepted release with wrong RSA public key")
	}
}

func TestVerifyRejectsTamperingAcrossManifestSignaturesAndBinary(t *testing.T) {
	t.Run("tampered manifest.json same-length valid JSON", func(t *testing.T) {
		fx := createAndSignFixture(t, "v1.2.3")
		manifestPath := filepath.Join(fx.dir, wanrelease.ManifestName)
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatal(err)
		}
		mutated := bytes.Replace(raw, []byte(`"v1.2.3"`), []byte(`"v1.2.4"`), 1)
		if bytes.Equal(raw, mutated) || len(raw) != len(mutated) {
			t.Fatal("fixture failed to produce same-length manifest mutation")
		}
		if err := os.WriteFile(manifestPath, mutated, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := verify(fx.dir, fx.edPubPath, fx.rsaPubPath); err == nil {
			t.Fatal("verify accepted tampered manifest.json")
		}
	})

	t.Run("tampered manifest.json.sig 1-bit flip", func(t *testing.T) {
		fx := createAndSignFixture(t, "v1.2.3")
		sigPath := filepath.Join(fx.dir, wanrelease.SignatureName)
		sig, err := os.ReadFile(sigPath)
		if err != nil {
			t.Fatal(err)
		}
		sig[len(sig)/2] ^= 0x01
		if err := os.WriteFile(sigPath, sig, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := verify(fx.dir, fx.edPubPath, fx.rsaPubPath); err == nil {
			t.Fatal("verify accepted tampered manifest.json.sig")
		}
	})

	t.Run("tampered manifest.json.rsa.sig 1-bit flip", func(t *testing.T) {
		fx := createAndSignFixture(t, "v1.2.3")
		rsaSigPath := filepath.Join(fx.dir, wanrelease.RSASignatureName)
		rsaSig, err := os.ReadFile(rsaSigPath)
		if err != nil {
			t.Fatal(err)
		}
		rsaSig[len(rsaSig)/2] ^= 0x01
		if err := os.WriteFile(rsaSigPath, rsaSig, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := verify(fx.dir, fx.edPubPath, fx.rsaPubPath); err == nil {
			t.Fatal("verify accepted tampered manifest.json.rsa.sig")
		}
	})

	t.Run("tampered artifact binary same-size 1-bit flip", func(t *testing.T) {
		fx := createAndSignFixture(t, "v1.2.3")
		binPath := filepath.Join(fx.dir, "wanctl-linux-amd64")
		orig, err := os.ReadFile(binPath)
		if err != nil {
			t.Fatal(err)
		}
		flipped := append([]byte(nil), orig...)
		flipped[len(flipped)/2] ^= 0x01
		if len(flipped) != len(orig) {
			t.Fatal("fixture changed binary size")
		}
		if err := os.WriteFile(binPath, flipped, 0o644); err != nil {
			t.Fatal(err)
		}
		err = verify(fx.dir, fx.edPubPath, fx.rsaPubPath)
		if err == nil {
			t.Fatal("verify accepted same-size 1-bit flipped binary")
		}
		if !strings.Contains(strings.ToLower(err.Error()), "sha256") {
			t.Fatalf("expected sha256 error on same-size binary flip, got: %v", err)
		}
	})

	t.Run("missing signature files rejected", func(t *testing.T) {
		for _, sigFile := range []string{wanrelease.SignatureName, wanrelease.RSASignatureName} {
			t.Run(sigFile, func(t *testing.T) {
				fx := createAndSignFixture(t, "v1.2.3")
				if err := os.Remove(filepath.Join(fx.dir, sigFile)); err != nil {
					t.Fatal(err)
				}
				if err := verify(fx.dir, fx.edPubPath, fx.rsaPubPath); err == nil {
					t.Fatalf("verify succeeded with missing %s", sigFile)
				}
			})
		}
	})
}

func TestSigningKeyAcceptsSeedOrFullKeyAndRejectsInvalid(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("32-byte seed", func(t *testing.T) {
		t.Setenv("WANCTL_RELEASE_SIGNING_KEY", "  "+base64.StdEncoding.EncodeToString(priv.Seed())+"\n")
		got, err := signingKey()
		if err != nil {
			t.Fatalf("signingKey(seed): %v", err)
		}
		if !bytes.Equal(got, priv) || !bytes.Equal(got.Public().(ed25519.PublicKey), pub) {
			t.Fatal("signingKey(seed) derived mismatched key")
		}
	})

	t.Run("64-byte full private key", func(t *testing.T) {
		t.Setenv("WANCTL_RELEASE_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv))
		got, err := signingKey()
		if err != nil {
			t.Fatalf("signingKey(full): %v", err)
		}
		if !bytes.Equal(got, priv) || !bytes.Equal(got.Public().(ed25519.PublicKey), pub) {
			t.Fatal("signingKey(full) returned mismatched key")
		}
	})

	invalid := map[string]string{
		"empty":         "",
		"whitespace":    "   \t\n ",
		"bad base64":    "!!!not-base64!!!",
		"16 bytes":      base64.StdEncoding.EncodeToString(make([]byte, 16)),
		"31 bytes":      base64.StdEncoding.EncodeToString(make([]byte, 31)),
		"33 bytes":      base64.StdEncoding.EncodeToString(make([]byte, 33)),
		"63 bytes":      base64.StdEncoding.EncodeToString(make([]byte, 63)),
		"65 bytes":      base64.StdEncoding.EncodeToString(make([]byte, 65)),
		"0 bytes empty": base64.StdEncoding.EncodeToString(nil),
	}
	for name, val := range invalid {
		t.Run("reject "+name, func(t *testing.T) {
			t.Setenv("WANCTL_RELEASE_SIGNING_KEY", val)
			if _, err := signingKey(); err == nil {
				t.Fatalf("signingKey(%s) unexpectedly succeeded", name)
			}
		})
	}
}

func TestCreateRejectsInvalidDirArtifactsAndVersion(t *testing.T) {
	t.Run("empty dir", func(t *testing.T) {
		if err := create("v1.0.0", t.TempDir()); err == nil {
			t.Fatal("create accepted empty dir")
		}
	})

	t.Run("zero-byte artifact", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "wanctl-linux-amd64"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := create("v1.0.0", dir); err == nil {
			t.Fatal("create accepted zero-byte artifact")
		}
	})

	t.Run("unrecognized wanctl artifact name", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "wanctl-linux-amd64.exe"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := create("v1.0.0", dir); err == nil {
			t.Fatal("create accepted non-windows .exe artifact")
		}
	})

	t.Run("invalid version", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "wanctl-linux-amd64"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := create("1.0.0", dir); err == nil {
			t.Fatal("create accepted version without v prefix")
		}
	})
}
