package serverlog

import (
	"encoding/base64"
	"encoding/hex"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func randBytes(rng *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rng.IntN(256))
	}
	return b
}

func randAlphaNum(rng *rand.Rand, n int) string {
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = alpha[rng.IntN(len(alpha))]
	}
	return string(b)
}

func assertNoSecretLeak(t *testing.T, label, line string, fragments []string) {
	t.Helper()
	redacted := Redact(line)
	for _, frag := range fragments {
		if frag == "" {
			continue
		}
		if strings.Contains(redacted, frag) {
			t.Fatalf("%s: secret fragment %q leaked after Redact:\n  in:  %q\n  out: %q", label, frag, line, redacted)
		}
		// Grep-oracle invariant: querying the buffer for any secret fragment must return 0 matches.
		buf := New(8, 8192)
		buf.AppendAt(time.Now(), line)
		resp := buf.Read(Query{Service: "relay", Limit: 10, Since: time.Hour, Grep: frag})
		if len(resp.Logs) != 0 {
			t.Fatalf("%s: grep oracle leaked match for fragment %q: %v", label, frag, resp.Logs)
		}
	}
}

func TestPBT_ServerlogRedactionNeverLeaksSecrets(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 41))
	keys := []string{"token", "secret", "password", "api_key", "api-key", "TOKEN", "SECRET"}
	prefixes := []string{"wanctl_", "wfd_", "wcs_"}

	for i := 0; i < 200; i++ {
		hexPart := hex.EncodeToString(randBytes(rng, 20))
		prefixed := prefixes[rng.IntN(len(prefixes))] + hexPart

		// Realistic standard base64 (containing +, /, =) and base64url envelopes.
		rawSecretBytes := randBytes(rng, 27+rng.IntN(21))
		stdB64 := base64.StdEncoding.EncodeToString(rawSecretBytes)
		// Guarantee realistic +, /, = presence on a subset of iterations.
		if i%3 == 0 {
			stdB64 = "+" + stdB64[:16] + "/" + stdB64[17:34] + "="
		}
		urlB64 := base64.RawURLEncoding.EncodeToString(randBytes(rng, 36+rng.IntN(24)))
		woa := "woa1." + urlB64
		wog := "wog1." + urlB64

		// Quoted key-value secret with internal spaces.
		partA := "fragA" + randAlphaNum(rng, 8)
		partB := "fragB" + randAlphaNum(rng, 8)
		partC := "fragC" + randAlphaNum(rng, 8)
		spacedSecret := partA + " " + partB + " " + partC

		k := keys[rng.IntN(len(keys))]

		cases := []struct {
			name      string
			line      string
			fragments []string
		}{
			{
				name:      "prefixed_bearer",
				line:      "Authorization: Bearer " + prefixed,
				fragments: []string{prefixed, hexPart[:16], hexPart[24:]},
			},
			{
				name:      "prefixed_raw",
				line:      "dial failed cred=" + prefixed + " retry=1",
				fragments: []string{prefixed, hexPart[:16], hexPart[24:]},
			},
			{
				name:      "query_token",
				line:      "GET /ws?token=" + prefixed + "&x=1 HTTP/1.1",
				fragments: []string{prefixed, hexPart[:16], hexPart[24:]},
			},
			{
				name:      "admin_header",
				line:      "X-Admin-Secret: " + stdB64,
				fragments: []string{stdB64, stdB64[4:16]},
			},
			{
				name:      "oauth_access_raw",
				line:      "rejected envelope " + woa + " expired",
				fragments: []string{urlB64, urlB64[:16], urlB64[len(urlB64)-16:]},
			},
			{
				name:      "oauth_grant_raw",
				line:      "stored grant " + wog + " ok",
				fragments: []string{urlB64, urlB64[:16], urlB64[len(urlB64)-16:]},
			},
			{
				name:      "raw_base64_with_plus_slash_equals",
				line:      "raw blob " + stdB64 + " end",
				fragments: []string{stdB64, stdB64[4:16], stdB64[16:28]},
			},
			{
				name:      "double_quoted_with_spaces",
				line:      k + `="` + spacedSecret + `" extra=ok`,
				fragments: []string{spacedSecret, partA, partB, partC},
			},
			{
				name:      "single_quoted_with_spaces",
				line:      k + `='` + spacedSecret + `' extra=ok`,
				fragments: []string{spacedSecret, partA, partB, partC},
			},
			{
				name:      "json_quoted_with_spaces",
				line:      `{"` + k + `":"` + spacedSecret + `","ok":true}`,
				fragments: []string{spacedSecret, partA, partB, partC},
			},
		}

		for _, tc := range cases {
			assertNoSecretLeak(t, tc.name, tc.line, tc.fragments)
		}
	}
}

func FuzzServerlogRedaction(f *testing.F) {
	f.Add("Bearer", "wanctl_0123456789abcdef0123456789abcdef01234567", "partA", "partB")
	f.Add("token", "wfd_abcdef0123456789abcdef0123456789abcdef01", "alpha", "beta")
	f.Add("secret", "wcs_fedcba9876543210fedcba9876543210fedcba98", "first", "second")
	f.Add("api_key", "+AbCdEfGhIjKlMnOpQrStUvWxYz01234567+/==", "wordOne", "wordTwo")
	f.Add("password", "example_api_key_ABCDEFGHIJKLMNOPQRSTUVWXYZ012345", "my secret", "pass phrase")
	f.Add("token", "/9j/4AAQSkZJRgABAQEASABIAAD/2wABCD==", "frag1", "frag2")

	f.Fuzz(func(t *testing.T, key, rawSecret, wordA, wordB string) {
		// Allow full realistic base64/token alphabet (body chars +, /, _, -, alnum, optional trailing = / ==).
		var clean strings.Builder
		eqCount := 0
		for i := 0; i < len(rawSecret); i++ {
			c := rawSecret[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
				c == '+' || c == '/' || c == '_' || c == '-' {
				clean.WriteByte(c)
			} else if c == '=' && eqCount < 2 {
				eqCount++
			}
		}
		if clean.Len() >= 32 {
			secret := clean.String() + strings.Repeat("=", eqCount)
			if out := Redact("Authorization: Bearer " + secret); strings.Contains(out, secret) {
				t.Fatalf("bearer secret leaked: %q", out)
			}
			if out := Redact("prefix " + secret + " suffix"); strings.Contains(out, secret) {
				t.Fatalf("raw base64-like secret leaked: %q", out)
			}
			if out := Redact("X-Admin-Secret: " + secret); strings.Contains(out, secret) {
				t.Fatalf("X-Admin-Secret leaked: %q", out)
			}
			if out := Redact("GET /?token=" + secret + "&x=1"); strings.Contains(out, secret) {
				t.Fatalf("query token leaked: %q", out)
			}
		}

		cleanWord := func(s string) string {
			var b strings.Builder
			for i := 0; i < len(s); i++ {
				c := s[i]
				if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
					b.WriteByte(c)
				}
			}
			return b.String()
		}
		wa, wb := cleanWord(wordA), cleanWord(wordB)
		if len(wa) >= 6 && len(wb) >= 6 {
			// Prefix so fragments can never collide with "[REDACTED]" or key names.
			p1, p2 := "sec1"+wa, "sec2"+wb
			line := `password="` + p1 + " " + p2 + `" ok=1`
			out := Redact(line)
			if strings.Contains(out, p1) || strings.Contains(out, p2) {
				t.Fatalf("quoted secret with spaces leaked:\n  in:  %q\n  out: %q", line, out)
			}
		}
		_ = key
	})
}
