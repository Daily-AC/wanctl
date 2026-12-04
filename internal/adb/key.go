package adb

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// keyBits is fixed at 2048 by adbd's 256-byte modulus wire struct.
const keyBits = 2048

// Key is wanctl's RSA identity for adbd, stored in wanctl's config dir.
type Key struct {
	priv *rsa.PrivateKey
	name string
}

// LoadOrCreateKey loads or generates adbkey.pem in dir.
func LoadOrCreateKey(dir, name string) (*Key, error) {
	path := filepath.Join(dir, "adbkey.pem")
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		block, _ := pem.Decode(data)
		if block == nil {
			return nil, fmt.Errorf("adb: %s is not PEM", path)
		}
		priv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("adb: parse %s: %w", path, err)
		}
		return &Key{priv: priv, name: name}, nil
	case !os.IsNotExist(err):
		return nil, err
	}

	priv, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return nil, err
	}
	encoded := pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		return nil, err
	}
	return &Key{priv: priv, name: name}, nil
}

// Sign signs adbd's 20-byte AUTH token directly with PKCS#1 v1.5 SHA-1 DigestInfo.
func (k *Key) Sign(token []byte) ([]byte, error) {
	return rsa.SignPKCS1v15(nil, k.priv, crypto.SHA1, token)
}

// PublicKey encodes BoringSSL's Montgomery RSA struct (base64 + " " + name + "\x00")
// for /data/misc/adb/adb_keys and AUTH public-key packets.
func (k *Key) PublicKey() []byte {
	const modulusBytes = keyBits / 8
	n := k.priv.N

	// n0inv = 2^32 - (n mod 2^32)^-1 mod 2^32
	r32 := new(big.Int).Lsh(big.NewInt(1), 32)
	n0 := new(big.Int).Mod(n, r32)
	n0inv := new(big.Int).ModInverse(n0, r32)
	n0inv.Sub(r32, n0inv)

	// rr = (2^2048)^2 mod n
	rr := new(big.Int).Lsh(big.NewInt(1), keyBits)
	rr.Mod(rr.Mul(rr, rr), n)

	buf := make([]byte, 0, 4+4+modulusBytes+modulusBytes+4)
	buf = binary.LittleEndian.AppendUint32(buf, modulusBytes/4)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(n0inv.Uint64()))
	buf = append(buf, littleEndianPadded(n, modulusBytes)...)
	buf = append(buf, littleEndianPadded(rr, modulusBytes)...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(k.priv.E))

	out := make([]byte, base64.StdEncoding.EncodedLen(len(buf)))
	base64.StdEncoding.Encode(out, buf)
	return append(append(out, ' '), append([]byte(k.name), 0)...)
}

func littleEndianPadded(v *big.Int, size int) []byte {
	be := v.Bytes()
	out := make([]byte, size)
	for i, b := range be {
		if i >= size {
			break
		}
		out[len(be)-1-i] = b
	}
	return out
}

func signClientCert(priv *rsa.PrivateKey, cn string, notAfter time.Time) (tls.Certificate, error) {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, nil
}

// TLSCertificate builds a self-signed STLS client cert carrying this paired RSA key.
func (k *Key) TLSCertificate() (tls.Certificate, error) {
	return signClientCert(k.priv, k.name, time.Now().AddDate(10, 0, 0))
}

// TLSConfig returns the STLS client configuration for this key.
func (k *Key) TLSConfig() (*tls.Config, error) {
	cert, err := k.TLSCertificate()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		// GetClientCertificate bypasses Go's CA-list filter, which would otherwise
		// drop our self-signed cert and fail with "certificate required".
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &cert, nil
		},
		// Loopback to self-signed adbd; adbd authenticates our cert against adb_keys.
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
	}, nil
}
