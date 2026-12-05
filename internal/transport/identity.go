// Package transport handles the cryptographic identity of a lanctl node and the
// mutually-authenticated TLS connection between client and server.
//
// Every node has a long-lived Ed25519 key pair wrapped in a self-signed
// certificate. A node's "fingerprint" is the SHA-256 of its certificate, shown
// in the familiar "SHA256:<base64>" form. Controllers explicitly confirm an
// unknown server fingerprint before recording it; afterwards a mismatch is a
// hard error. Devices separately authorize controller fingerprints.
package transport

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"wanctl/internal/apppaths"
)

// Identity is this node's persistent key pair and certificate.
type Identity struct {
	Cert        tls.Certificate
	Leaf        *x509.Certificate
	Fingerprint string // "SHA256:<base64>"
}

// ConfigDir returns the per-user directory where wanctl stores its identity and
// trust files, creating it if needed. Delegates to internal/apppaths so lower
// layers can resolve the config directory without importing transport.
func ConfigDir() (string, error) {
	return apppaths.ConfigDir()
}

func androidConfigDir(getenv func(string) string, executable func() (string, error), mkdirAll func(string, os.FileMode) error) string {
	return apppaths.AndroidConfigDir(getenv, executable, mkdirAll)
}

// Fingerprint computes the canonical fingerprint of a DER certificate.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return "SHA256:" + base64.StdEncoding.EncodeToString(sum[:])
}

// LoadOrCreateIdentity loads the node identity from the config dir, generating a
// fresh key pair and self-signed certificate on first run.
func LoadOrCreateIdentity() (*Identity, error) {
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")

	if _, err := os.Stat(certPath); err == nil {
		return loadIdentity(certPath, keyPath)
	}
	return createIdentity(certPath, keyPath)
}

func loadIdentity(certPath, keyPath string) (*Identity, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load identity: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	cert.Leaf = leaf
	return &Identity{Cert: cert, Leaf: leaf, Fingerprint: Fingerprint(cert.Certificate[0])}, nil
}

func buildIdentity(pub ed25519.PublicKey, priv ed25519.PrivateKey, serial *big.Int, cn string, notBefore, notAfter time.Time) (*Identity, []byte, []byte, error) {
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, nil, err
	}
	leaf, _ := x509.ParseCertificate(der)
	cert.Leaf = leaf
	return &Identity{Cert: cert, Leaf: leaf, Fingerprint: Fingerprint(der)}, certPEM, keyPEM, nil
}

func createIdentity(certPath, keyPath string) (*Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "lanctl-node"
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	id, certPEM, keyPEM, err := buildIdentity(pub, priv, serial, "lanctl-"+host, now.Add(-time.Hour), now.AddDate(10, 0, 0))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return nil, err
	}
	return id, nil
}

// IdentityFromSeed builds a deterministic Ed25519 identity (fixed validity
// window for stable DER/fingerprint) from a 32-byte seed.
func IdentityFromSeed(seed []byte, commonName string) (*Identity, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("seed must be %d bytes, got %d", ed25519.SeedSize, len(seed))
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	serial := new(big.Int).SetBytes(seed[:16])
	if serial.Sign() == 0 {
		serial.SetInt64(1)
	}
	id, _, _, err := buildIdentity(pub, priv, serial, commonName,
		time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))
	return id, err
}

// ShortFingerprint returns a human-comparable abbreviation for prompts.
func ShortFingerprint(fp string) string {
	if len(fp) <= 25 {
		return fp
	}
	return fp[:14] + "…" + fp[len(fp)-6:]
}
