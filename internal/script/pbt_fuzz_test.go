package script

import (
	"bytes"
	"encoding/base64"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
)

func extractQuotedBase64(t *testing.T, cmd string) string {
	t.Helper()
	first := strings.IndexByte(cmd, '\'')
	last := strings.LastIndexByte(cmd, '\'')
	if first < 0 || last <= first {
		t.Fatalf("missing single-quoted base64 payload in %q", cmd)
	}
	enc := cmd[first+1 : last]
	for i := 0; i < len(enc); i++ {
		c := enc[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '='
		if !ok {
			t.Fatalf("non-base64 char %q leaked into quoted payload", c)
		}
	}
	return enc
}

func TestPBT_ScriptCommandRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 21))
	tricky := []string{
		"$_ | Where-Object { $null -ne $_.Name }",
		"echo 'nested \"quotes\"' && echo `backticks` $HOME %PATH%",
		"\xef\xbb\xbfWrite-Host \"中文测试 🚀 '单引号'\"",
		"line1\r\nline2\n\t$env:FOO='bar'",
	}
	for i := 0; i < 200; i++ {
		var src []byte
		if i < len(tricky) {
			src = []byte(tricky[i])
		} else {
			// Random valid UTF-8 including ASCII specials and CJK runes.
			n := rng.IntN(512)
			var b strings.Builder
			for j := 0; j < n; j++ {
				switch rng.IntN(4) {
				case 0:
					b.WriteByte("$\"'`\\;|&<>()% \n\t"[rng.IntN(16)])
				case 1:
					b.WriteRune(rune(0x4e00 + rng.IntN(200)))
				default:
					b.WriteByte(byte(32 + rng.IntN(95)))
				}
			}
			src = []byte(b.String())
		}

		// POSIX round-trip law
		shCmd, err := Command(POSIX, src)
		if err != nil {
			t.Fatalf("case %d POSIX Command: %v", i, err)
		}
		shRaw, err := base64.StdEncoding.DecodeString(extractQuotedBase64(t, shCmd))
		if err != nil || !bytes.Equal(shRaw, src) {
			t.Fatalf("case %d POSIX round-trip mismatch: err=%v", i, err)
		}

		// PowerShell UTF-16LE round-trip law
		psCmd, err := Command(PowerShell, src)
		if err != nil {
			t.Fatalf("case %d PowerShell Command: %v", i, err)
		}
		psRaw, err := base64.StdEncoding.DecodeString(extractQuotedBase64(t, psCmd))
		if err != nil {
			t.Fatalf("case %d PowerShell base64 decode: %v", i, err)
		}
		wantPS := psPrologue + string(bytes.TrimPrefix(src, []byte{0xEF, 0xBB, 0xBF}))
		if gotPS := decodeUTF16LE(psRaw); gotPS != wantPS {
			t.Fatalf("case %d PowerShell UTF-16LE round-trip mismatch:\ngot:  %q\nwant: %q", i, gotPS, wantPS)
		}
	}
}

func FuzzScriptCommandRoundTrip(f *testing.F) {
	f.Add([]byte("echo hello"))
	f.Add([]byte("\xef\xbb\xbfGet-Process | Where-Object {$_.CPU -gt 10}"))
	f.Add([]byte("中文 'quoted' \"double\" $var `tick`"))
	f.Fuzz(func(t *testing.T, src []byte) {
		if len(src) > 4096 {
			return
		}
		if shCmd, err := Command(POSIX, src); err == nil {
			raw, err := base64.StdEncoding.DecodeString(extractQuotedBase64(t, shCmd))
			if err != nil || !bytes.Equal(raw, src) {
				t.Fatalf("POSIX round-trip failed")
			}
		}
		if utf8.Valid(bytes.TrimPrefix(src, []byte{0xEF, 0xBB, 0xBF})) {
			if psCmd, err := Command(PowerShell, src); err == nil {
				raw, err := base64.StdEncoding.DecodeString(extractQuotedBase64(t, psCmd))
				if err != nil {
					t.Fatalf("PowerShell base64 decode failed: %v", err)
				}
				want := psPrologue + string(bytes.TrimPrefix(src, []byte{0xEF, 0xBB, 0xBF}))
				if got := decodeUTF16LE(raw); got != want {
					t.Fatalf("PowerShell round-trip failed")
				}
			}
		}
	})
}
