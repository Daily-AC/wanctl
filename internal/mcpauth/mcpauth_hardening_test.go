package mcpauth

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"
)

func TestExpiryBoundaryExactAndNonPositiveTTL(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("exact_now_equals_ExpiresAt_is_expired", func(t *testing.T) {
		accessTok, accessClaim, err := SealAccess(seed, "alice", "wanctl_tok_1", "client-1", now, time.Hour)
		if err != nil {
			t.Fatalf("SealAccess: %v", err)
		}
		if !accessClaim.Expiry().Equal(time.Unix(accessClaim.ExpiresAt, 0)) {
			t.Fatalf("Expiry() = %v, want unix %d", accessClaim.Expiry(), accessClaim.ExpiresAt)
		}
		// 1 second before expiry succeeds.
		if _, err := OpenAccess(seed, accessTok, time.Unix(accessClaim.ExpiresAt-1, 0)); err != nil {
			t.Fatalf("OpenAccess 1s before expiry failed: %v", err)
		}
		// Exactly at ExpiresAt MUST fail with ErrExpired.
		if _, err := OpenAccess(seed, accessTok, time.Unix(accessClaim.ExpiresAt, 0)); !errors.Is(err, ErrExpired) {
			t.Fatalf("OpenAccess at now == ExpiresAt: err = %v, want ErrExpired", err)
		}
		// 1 second after expiry MUST fail with ErrExpired.
		if _, err := OpenAccess(seed, accessTok, time.Unix(accessClaim.ExpiresAt+1, 0)); !errors.Is(err, ErrExpired) {
			t.Fatalf("OpenAccess 1s after expiry: err = %v, want ErrExpired", err)
		}

		grantTok, grantClaim, err := SealGrant(seed, "alice", "wanctl_tok_1", "client-1", now, 24*time.Hour)
		if err != nil {
			t.Fatalf("SealGrant: %v", err)
		}
		if _, err := OpenGrant(seed, grantTok, time.Unix(grantClaim.ExpiresAt-1, 0)); err != nil {
			t.Fatalf("OpenGrant 1s before expiry failed: %v", err)
		}
		if _, err := OpenGrant(seed, grantTok, time.Unix(grantClaim.ExpiresAt, 0)); !errors.Is(err, ErrExpired) {
			t.Fatalf("OpenGrant at now == ExpiresAt: err = %v, want ErrExpired", err)
		}
	})

	t.Run("non_positive_ttl_never_opens_at_or_after_issue", func(t *testing.T) {
		for _, ttl := range []time.Duration{0, -time.Second, -time.Hour} {
			tok, claim, err := SealAccess(seed, "alice", "wanctl_tok_1", "c", now, ttl)
			if err != nil {
				// If an implementation chooses to reject ttl <= 0 at seal time, that also fails closed.
				continue
			}
			if claim.ExpiresAt > now.Unix() {
				t.Fatalf("ttl=%v produced future ExpiresAt=%d > now=%d", ttl, claim.ExpiresAt, now.Unix())
			}
			if _, err := OpenAccess(seed, tok, now); !errors.Is(err, ErrExpired) {
				t.Fatalf("ttl=%v: OpenAccess at issue time err = %v, want ErrExpired", ttl, err)
			}
			if _, err := OpenAccess(seed, tok, now.Add(time.Second)); !errors.Is(err, ErrExpired) {
				t.Fatalf("ttl=%v: OpenAccess after issue time err = %v, want ErrExpired", ttl, err)
			}

			gtok, gclaim, err := SealGrant(seed, "alice", "wanctl_tok_1", "c", now, ttl)
			if err != nil {
				continue
			}
			if gclaim.ExpiresAt > now.Unix() {
				t.Fatalf("grant ttl=%v produced future ExpiresAt", ttl)
			}
			if _, err := OpenGrant(seed, gtok, now); !errors.Is(err, ErrExpired) {
				t.Fatalf("grant ttl=%v: OpenGrant at issue time err = %v, want ErrExpired", ttl, err)
			}
		}
	})
}

func TestTruncatedAndMalformedBase64Envelopes(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	validAccess, _, err := SealAccess(seed, "alice", "wanctl_tok_1", "c", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Whitespace around a valid token is accepted after TrimSpace.
	if _, err := OpenAccess(seed, "  "+validAccess+"\n", now); err != nil {
		t.Fatalf("valid token with surrounding whitespace failed: %v", err)
	}

	// Every truncated cut of the valid envelope MUST fail with ErrInvalid.
	for cut := len(AccessPrefix); cut < len(validAccess); cut++ {
		trunc := validAccess[:cut]
		if _, err := OpenAccess(seed, trunc, now); !errors.Is(err, ErrInvalid) {
			t.Fatalf("truncated token (len=%d/%d) returned err=%v, want ErrInvalid", cut, len(validAccess), err)
		}
	}

	// Explicitly short valid-base64 payloads below NonceSize(12)+Overhead(16)=28 bytes.
	for _, n := range []int{0, 1, 11, 12, 27} {
		raw := bytes.Repeat([]byte{0x42}, n)
		cred := AccessPrefix + base64.RawURLEncoding.EncodeToString(raw)
		if _, err := OpenAccess(seed, cred, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("short payload (%d bytes): err = %v, want ErrInvalid", n, err)
		}
	}

	// Malformed base64 encodings (invalid chars, standard padding '=', '+' / '/').
	malformed := []string{
		AccessPrefix + "!!!not-base64!!!",
		AccessPrefix + "YWJj====",
		AccessPrefix + "a+b/c",
		"",
		"woa1",
	}
	for _, cred := range malformed {
		if _, err := OpenAccess(seed, cred, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("malformed %q: err = %v, want ErrInvalid", cred, err)
		}
	}
}

func TestSwappedPrefixAADAndTamperedClaims(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	accessTok, _, err := SealAccess(seed, "alice", "wanctl_tok_1", "c", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	grantTok, _, err := SealGrant(seed, "alice", "wanctl_tok_1", "c", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Public prefix swap: woa1.<b64> rewritten as wog1.<b64> and vice versa.
	swappedToGrant := GrantPrefix + strings.TrimPrefix(accessTok, AccessPrefix)
	if _, err := OpenGrant(seed, swappedToGrant, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("access ciphertext with grant prefix opened via OpenGrant: %v", err)
	}
	swappedToAccess := AccessPrefix + strings.TrimPrefix(grantTok, GrantPrefix)
	if _, err := OpenAccess(seed, swappedToAccess, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("grant ciphertext with access prefix opened via OpenAccess: %v", err)
	}

	// Direct AAD isolation: even with identical HKDF info and audience, swapping the prefix
	// MUST fail AEAD tag verification because prefix is bound as AAD.
	sameKeyTok, _, err := seal(seed, AccessPrefix, accessAudience, accessInfo, "alice", "wanctl_tok_1", "c", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	swappedAAD := GrantPrefix + strings.TrimPrefix(sameKeyTok, AccessPrefix)
	if _, err := open(seed, GrantPrefix, accessAudience, accessInfo, swappedAAD, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("same-key ciphertext opened with swapped prefix/AAD: %v", err)
	}

	// Valid AEAD ciphertext carrying malformed or semantically invalid claims MUST fail closed.
	a, err := aead(seed, accessInfo)
	if err != nil {
		t.Fatal(err)
	}
	sealRaw := func(plaintext []byte) string {
		nonce := bytes.Repeat([]byte{0x07}, a.NonceSize())
		ct := a.Seal(nil, nonce, plaintext, []byte(AccessPrefix))
		return AccessPrefix + base64.RawURLEncoding.EncodeToString(append(nonce, ct...))
	}
	marshalClaim := func(c Claim) []byte {
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	goodClaim := Claim{
		Version: version, Audience: accessAudience, IssuedAt: now.Unix(),
		ExpiresAt: now.Add(time.Hour).Unix(), JTI: "jti-1", Namespace: "alice", Token: "wanctl_tok_1", ClientID: "c",
	}

	badPayloads := []struct {
		name string
		raw  []byte
	}{
		{"malformed_json", []byte("{not-json")},
		{"wrong_version", marshalClaim(func() Claim { c := goodClaim; c.Version = 2; return c }())},
		{"wrong_audience", marshalClaim(func() Claim { c := goodClaim; c.Audience = grantAudience; return c }())},
		{"empty_jti", marshalClaim(func() Claim { c := goodClaim; c.JTI = ""; return c }())},
		{"empty_namespace", marshalClaim(func() Claim { c := goodClaim; c.Namespace = ""; return c }())},
		{"empty_token", marshalClaim(func() Claim { c := goodClaim; c.Token = ""; return c }())},
	}
	for _, tc := range badPayloads {
		t.Run("tampered_claim/"+tc.name, func(t *testing.T) {
			if _, err := OpenAccess(seed, sealRaw(tc.raw), now); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s: OpenAccess err = %v, want ErrInvalid", tc.name, err)
			}
		})
	}
}

func TestShortOrEmptySeedRejected(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	// Valid 32-byte and 64-byte seeds must work.
	for _, seedLen := range []int{32, 64} {
		goodSeed := bytes.Repeat([]byte{0x5a}, seedLen)
		at, _, err := SealAccess(goodSeed, "alice", "wanctl_tok_1", "c", now, time.Hour)
		if err != nil {
			t.Fatalf("SealAccess(%d-byte seed) failed: %v", seedLen, err)
		}
		if _, err := OpenAccess(goodSeed, at, now); err != nil {
			t.Fatalf("OpenAccess(%d-byte seed) failed: %v", seedLen, err)
		}
		gt, _, err := SealGrant(goodSeed, "alice", "wanctl_tok_1", "c", now, time.Hour)
		if err != nil {
			t.Fatalf("SealGrant(%d-byte seed) failed: %v", seedLen, err)
		}
		if _, err := OpenGrant(goodSeed, gt, now); err != nil {
			t.Fatalf("OpenGrant(%d-byte seed) failed: %v", seedLen, err)
		}
	}

	// Short or empty seeds (< 32 bytes) MUST be rejected by both seal and open to prevent
	// silently deriving a constant or low-entropy HKDF key.
	weakSeeds := []struct {
		name string
		s    []byte
	}{
		{"nil_seed", nil},
		{"empty_seed", []byte{}},
		{"1_byte_seed", []byte("a")},
		{"16_byte_seed", bytes.Repeat([]byte("k"), 16)},
		{"31_byte_seed", bytes.Repeat([]byte("k"), 31)},
	}

	// Craft a structurally valid AEAD token directly with HKDF+AES-GCM under each weak seed
	// so OpenAccess/OpenGrant are tested on a token that actually decrypts under that weak seed
	// (avoiding a false-pass from mismatched-key authentication failure).
	craftWithSeed := func(t *testing.T, s []byte, prefix, aud, info string) string {
		t.Helper()
		h := hkdf.New(sha256.New, s, nil, []byte(info))
		key := make([]byte, 32)
		if _, err := io.ReadFull(h, key); err != nil {
			t.Fatal(err)
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			t.Fatal(err)
		}
		c := Claim{
			Version: version, Audience: aud, IssuedAt: now.Unix(),
			ExpiresAt: now.Add(time.Hour).Unix(), JTI: "0123456789abcdef0123456789abcdef",
			Namespace: "alice", Token: "wanctl_tok_1", ClientID: "c",
		}
		pt, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		nonce := bytes.Repeat([]byte{0x11}, gcm.NonceSize())
		ct := gcm.Seal(nil, nonce, pt, []byte(prefix))
		return prefix + base64.RawURLEncoding.EncodeToString(append(nonce, ct...))
	}

	for _, tc := range weakSeeds {
		t.Run(tc.name, func(t *testing.T) {
			if tok, _, err := SealAccess(tc.s, "alice", "wanctl_tok_1", "c", now, time.Hour); err == nil {
				t.Errorf("SealAccess silently accepted %s (len=%d) and minted %q", tc.name, len(tc.s), tok)
			}
			if tok, _, err := SealGrant(tc.s, "alice", "wanctl_tok_1", "c", now, time.Hour); err == nil {
				t.Errorf("SealGrant silently accepted %s (len=%d) and minted %q", tc.name, len(tc.s), tok)
			}
			craftedAccess := craftWithSeed(t, tc.s, AccessPrefix, accessAudience, accessInfo)
			if got, err := OpenAccess(tc.s, craftedAccess, now); err == nil {
				t.Errorf("OpenAccess silently accepted %s (len=%d) and decrypted claim %+v", tc.name, len(tc.s), got)
			}
			craftedGrant := craftWithSeed(t, tc.s, GrantPrefix, grantAudience, grantInfo)
			if got, err := OpenGrant(tc.s, craftedGrant, now); err == nil {
				t.Errorf("OpenGrant silently accepted %s (len=%d) and decrypted claim %+v", tc.name, len(tc.s), got)
			}
		})
	}
}

func TestSealUniquenessAndIsAccessToken(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	t1, c1, err := SealAccess(seed, "alice", "wanctl_tok_1", "c", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t2, c2, err := SealAccess(seed, "alice", "wanctl_tok_1", "c", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if t1 == t2 {
		t.Fatal("two SealAccess calls produced identical ciphertexts (nonce reuse)")
	}
	if c1.JTI == c2.JTI || len(c1.JTI) != 32 {
		t.Fatalf("JTIs not unique 32-hex values: %q vs %q", c1.JTI, c2.JTI)
	}

	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"woa1.payload", true},
		{"  woa1.payload\t", true},
		{"wog1.payload", false},
		{"wanctl_0123456789abcdef", false},
		{"woa1", false},
		{"", false},
	} {
		if got := IsAccessToken(tc.in); got != tc.want {
			t.Errorf("IsAccessToken(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
