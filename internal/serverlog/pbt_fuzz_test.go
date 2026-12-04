package serverlog

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func TestPBT_ServerlogRedactionNeverLeaksSecrets(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 41))
	alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
	randToken := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.IntN(len(alphabet))]
		}
		return string(b)
	}

	keys := []string{"token", "secret", "password", "api_key", "api-key", "TOKEN", "SECRET"}
	for i := 0; i < 300; i++ {
		secret := randToken(36 + rng.IntN(24))
		k := keys[rng.IntN(len(keys))]
		samples := []string{
			"Authorization: Bearer " + secret,
			k + "=" + secret + " extra=ok",
			`{"` + k + `":"` + secret + `"}`,
			"raw blob " + secret + " end",
		}
		for _, line := range samples {
			redacted := Redact(line)
			if strings.Contains(redacted, secret) {
				t.Fatalf("case %d secret leaked after Redact:\n  in:  %q\n  out: %q", i, line, redacted)
			}
			// Grep-oracle invariant: querying the buffer for the secret must return 0 matches.
			buf := New(8, 4096)
			buf.AppendAt(time.Now(), line)
			resp := buf.Read(Query{Service: "relay", Limit: 10, Since: time.Hour, Grep: secret})
			if len(resp.Logs) != 0 {
				t.Fatalf("case %d grep oracle leaked secret match: %v", i, resp.Logs)
			}
		}
	}
}

func FuzzServerlogRedaction(f *testing.F) {
	f.Add("Bearer", "supersecretvalue1234567890abcdef1234567890")
	f.Add("token", "wanctl_0123456789abcdef0123456789abcdef01234567")
	f.Add("api_key", "example_api_key_ABCDEFGHIJKLMNOPQRSTUVWXYZ012345")
	f.Fuzz(func(t *testing.T, key, rawSecret string) {
		var clean strings.Builder
		for i := 0; i < len(rawSecret); i++ {
			c := rawSecret[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
				clean.WriteByte(c)
			}
		}
		secret := clean.String()
		if len(secret) < 32 {
			return
		}
		if out := Redact("Authorization: Bearer " + secret); strings.Contains(out, secret) {
			t.Fatalf("bearer secret leaked: %q", out)
		}
		if out := Redact("prefix " + secret + " suffix"); strings.Contains(out, secret) {
			t.Fatalf("base64-like secret leaked: %q", out)
		}
		_ = key
	})
}
