package adb

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"golang.org/x/crypto/hkdf"
)

// Android 11+ wireless-debugging pairing (AOSP pairing_connection):
// TLS 1.3 (unverified self-signed) -> ExportKeyingMaterial appended to 6-digit
// code -> BoringSSL SPAKE2 -> AES-128-GCM encrypted 8192-byte PeerInfo exchange.
const (
	pairingHeaderSize    = 6
	pairingHeaderVersion = 1
	pairingSPAKE2Msg     = 0
	pairingPeerInfo      = 1
	peerInfoSize         = 8192
	adbRSAPublicKey      = 0
	maxPairingPayload    = 16384
	exportedKeySize      = 64

	// Trailing NULs match AOSP's sizeof() on char arrays; hkdfInfo uses sizeof()-1.
	exportLabel     = "adb-label\x00"
	hkdfInfo        = "adb pairing_auth aes-128-gcm key"
	spakeClientName = "adb pair client\x00"
	spakeServerName = "adb pair server\x00"
)

// Pair registers key with adbd using the six-digit wireless-debugging code.
func Pair(ctx context.Context, addr string, key *Key, code string) error {
	cert, err := selfSignedCert()
	if err != nil {
		return err
	}
	var d net.Dialer
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("adb pair: dial %s: %w", addr, err)
	}
	defer raw.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(deadline)
	}

	conn := tls.Client(raw, &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true, // auth comes from SPAKE2 bound to exported TLS keying material
		MinVersion:         tls.VersionTLS13,
	})
	if err := conn.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("adb pair: TLS handshake: %w", err)
	}

	state := conn.ConnectionState()
	material, err := state.ExportKeyingMaterial(exportLabel, nil, exportedKeySize)
	if err != nil {
		return fmt.Errorf("adb pair: export keying material: %w", err)
	}
	password := append([]byte(code), material...)

	s := newSPAKE2(spake2Alice, spakeClientName, spakeServerName)
	myMsg, err := s.generateMsg(password)
	if err != nil {
		return err
	}
	if err := writePairingPacket(conn, pairingSPAKE2Msg, myMsg); err != nil {
		return fmt.Errorf("adb pair: send SPAKE2 message: %w", err)
	}
	typ, theirMsg, err := readPairingPacket(conn)
	if err != nil {
		return fmt.Errorf("adb pair: read SPAKE2 message: %w", err)
	}
	if typ != pairingSPAKE2Msg {
		return fmt.Errorf("adb pair: expected a SPAKE2 message, got packet type %d", typ)
	}
	keyMaterial, err := s.processMsg(theirMsg)
	if err != nil {
		return fmt.Errorf("adb pair: %w", err)
	}

	pc, err := newPairingCipher(keyMaterial)
	if err != nil {
		return err
	}
	sealed, err := pc.seal(peerInfoPayload(key))
	if err != nil {
		return err
	}
	if err := writePairingPacket(conn, pairingPeerInfo, sealed); err != nil {
		return fmt.Errorf("adb pair: send peer info: %w", err)
	}

	typ, encrypted, err := readPairingPacket(conn)
	if err != nil {
		return fmt.Errorf("adb pair: no peer info from the device (%w); "+
			"this is what a wrong pairing code looks like", err)
	}
	if typ != pairingPeerInfo {
		return fmt.Errorf("adb pair: expected peer info, got packet type %d", typ)
	}
	if _, err := pc.open(encrypted); err != nil {
		return fmt.Errorf("adb pair: could not decrypt the device's peer info (%w); "+
			"the pairing code was probably wrong", err)
	}
	return nil
}

func peerInfoPayload(key *Key) []byte {
	buf := make([]byte, peerInfoSize)
	buf[0] = adbRSAPublicKey
	copy(buf[1:], key.PublicKey())
	return buf
}

// pairingCipher uses AES-128-GCM with separate little-endian sequence nonces per direction.
type pairingCipher struct {
	aead   cipher.AEAD
	encSeq uint64
	decSeq uint64
}

func newPairingCipher(keyMaterial []byte) (*pairingCipher, error) {
	k := make([]byte, 16)
	if _, err := io.ReadFull(hkdf.New(sha256.New, keyMaterial, nil, []byte(hkdfInfo)), k); err != nil {
		return nil, err
	}
	aead, err := newAESGCM(k)
	if err != nil {
		return nil, err
	}
	return &pairingCipher{aead: aead}, nil
}

func (c *pairingCipher) nonce(seq uint64) []byte {
	n := make([]byte, c.aead.NonceSize())
	binary.LittleEndian.PutUint64(n, seq)
	return n
}

func (c *pairingCipher) seal(plaintext []byte) ([]byte, error) {
	out := c.aead.Seal(nil, c.nonce(c.encSeq), plaintext, nil)
	c.encSeq++
	return out, nil
}

func (c *pairingCipher) open(ciphertext []byte) ([]byte, error) {
	out, err := c.aead.Open(nil, c.nonce(c.decSeq), ciphertext, nil)
	if err != nil {
		return nil, err
	}
	c.decSeq++
	return out, nil
}

// writePairingPacket frames version, type, and a BIG-endian length
// (unlike SPAKE2's little-endian transcript lengths).
func writePairingPacket(w io.Writer, typ byte, payload []byte) error {
	var hdr [pairingHeaderSize]byte
	hdr[0] = pairingHeaderVersion
	hdr[1] = typ
	binary.BigEndian.PutUint32(hdr[2:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func readPairingPacket(r io.Reader) (byte, []byte, error) {
	var hdr [pairingHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	if hdr[0] != pairingHeaderVersion {
		return 0, nil, fmt.Errorf("adb pair: unsupported pairing header version %d", hdr[0])
	}
	size := binary.BigEndian.Uint32(hdr[2:])
	if size > maxPairingPayload {
		return 0, nil, fmt.Errorf("adb pair: payload of %d bytes exceeds the %d-byte limit", size, maxPairingPayload)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[1], payload, nil
}

func selfSignedCert() (tls.Certificate, error) {
	priv, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return tls.Certificate{}, err
	}
	return signClientCert(priv, "wanctl adb pairing", time.Now().Add(24*time.Hour))
}

var errShortKey = errors.New("adb: AES key must be 16 bytes")

func newAESGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 16 {
		return nil, errShortKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
