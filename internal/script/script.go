// Package script encodes scripts as shell-inert base64 payloads (UTF-16LE for
// PowerShell -EncodedCommand) to avoid double-parse quoting bugs and PS 5.1 ANSI
// fallback on BOM-less files.
package script

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// maxCommand leaves headroom under Windows' ~32767-char command-line limit.
	maxCommand = 24000
	// psPrologue suppresses CLIXML progress spam over piped stderr without altering error handling.
	psPrologue = "$ProgressPreference='SilentlyContinue';\n"
)

// Interp is the interpreter a script is handed to on the device.
type Interp string

const (
	PowerShell Interp = "powershell"
	POSIX      Interp = "sh"
)

// ForPath picks an interpreter from the file extension. The extension is
// the whole contract: it is visible in the command the user typed, so there is
// no hidden probe of the remote OS to disagree with later.
func ForPath(path string) (Interp, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ps1":
		return PowerShell, nil
	case ".sh", ".bash", "":
		return POSIX, nil
	default:
		return "", fmt.Errorf("cannot infer interpreter from %q; name it .ps1 or .sh, or state it explicitly (powershell|sh)", filepath.Base(path))
	}
}

// ParseInterp validates an explicit -interp value.
func ParseInterp(s string) (Interp, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(PowerShell), "pwsh", "ps1":
		return PowerShell, nil
	case string(POSIX), "bash", "posix":
		return POSIX, nil
	default:
		return "", fmt.Errorf("unknown interpreter %q (want powershell or sh)", s)
	}
}

// Command renders script bytes into a command string that the device's
// shell can carry without interpreting any of the script's own syntax.
func Command(interp Interp, script []byte) (string, error) {
	var cmd string
	switch interp {
	case PowerShell:
		src, err := SessionSource(interp, script)
		if err != nil {
			return "", err
		}
		enc := base64.StdEncoding.EncodeToString(utf16LE(src))
		cmd = "powershell -NoProfile -NonInteractive -EncodedCommand '" + enc + "'"
	case POSIX:
		enc := base64.StdEncoding.EncodeToString(script)
		// Use sh from PATH (Android <11 lacks /bin/sh and uses /system/bin/sh).
		cmd = "printf %s '" + enc + "' | base64 -d | sh"
	default:
		return "", fmt.Errorf("unknown interpreter %q", interp)
	}
	if len(cmd) > maxCommand {
		return "", fmt.Errorf("script too large to inline (%d bytes of command, limit %d); push it and run it instead:\n"+
			"  wanctl push -target <dev> <local> '<remote>'\n"+
			"  wanctl exec -target <dev> '<interpreter> <remote>'", len(cmd), maxCommand)
	}
	return cmd, nil
}

// SessionSource is the exact source normally carried by Command's encoded
// transport. Workspaces submit it to their existing matching interpreter,
// preserving cwd/env without changing normalization or policy hash semantics.
func SessionSource(interp Interp, source []byte) (string, error) {
	switch interp {
	case POSIX:
		return string(source), nil
	case PowerShell:
		src := bytes.TrimPrefix(source, []byte{0xEF, 0xBB, 0xBF})
		if !utf8.Valid(src) {
			return "", fmt.Errorf("script is not valid UTF-8; convert it before sending (PowerShell needs UTF-16LE, which wanctl derives from UTF-8)")
		}
		return psPrologue + string(src), nil
	default:
		return "", fmt.Errorf("unknown interpreter %q", interp)
	}
}

// utf16LE encodes s as UTF-16 little-endian, the encoding PowerShell's
// -EncodedCommand expects.
func utf16LE(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, len(units)*2)
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

// NestedPowerShellExpansion reports whether command looks like the double-parse
// footgun: a nested `powershell -Command "..."` whose double-quoted argument
// contains a `$`. The outer shell expands those before the inner interpreter
// runs, so the inner script silently loses its variables.
//
// Deliberately narrow — it only fires on a nested invocation, so an ordinary
// one-level command using $env: or $PSVersionTable is never flagged.
var nestedPSCommand = regexp.MustCompile(`(?i)\bpowershell(\.exe)?\b[^|;]*?\s-(c|command)\b`)

func NestedPowerShellExpansion(command string) bool {
	loc := nestedPSCommand.FindStringIndex(command)
	if loc == nil {
		return false
	}
	rest := command[loc[1]:]
	open := strings.Index(rest, `"`)
	if open < 0 {
		return false
	}
	close := strings.Index(rest[open+1:], `"`)
	if close < 0 {
		// Unterminated from our position; scan what is there.
		return strings.Contains(rest[open+1:], "$")
	}
	return strings.Contains(rest[open+1:open+1+close], "$")
}

// POSIXShellQuoteLoss reports whether exec arguments look like a POSIX script
// whose local quoting protected one argv element, but whose boundaries will be
// lost when wanctl joins the command into device-shell source. In particular,
// `sh -c 'echo x; cat a'` reaches wanctl as three arguments; after joining, the
// device parses the script body as separate words and -c runs only `echo`.
func POSIXShellQuoteLoss(args []string) bool {
	if len(args) < 2 {
		return false
	}
	if len(args) >= 3 && isPOSIXShell(args[0]) && args[1] == "-c" && len(strings.Fields(strings.Join(args[2:], " "))) > 1 {
		return true
	}
	command := strings.Join(args, " ")
	return strings.Contains(command, ";") ||
		strings.Contains(command, "&&") ||
		strings.Contains(command, "||") ||
		containsShellControlWord(command)
}

func isPOSIXShell(command string) bool {
	switch command {
	case "sh", "bash", "zsh":
		return true
	default:
		return false
	}
}

func containsShellControlWord(command string) bool {
	for _, field := range strings.Fields(command) {
		switch strings.Trim(field, ";") {
		case "do", "done", "fi":
			return true
		}
	}
	return false
}

// BomlessNonASCIIPowerShell reports whether data is a PowerShell script that
// Windows PowerShell 5.1 will misread: non-ASCII bytes with no UTF-8 BOM. 5.1
// falls back to the ANSI code page for BOM-less files, so the text is mangled —
// harmless in comments, fatal inside a "double-quoted string" where the mangled
// bytes can swallow the closing quote.
func BomlessNonASCIIPowerShell(remotePath string, data []byte) bool {
	if !strings.EqualFold(filepath.Ext(remotePath), ".ps1") {
		return false
	}
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		return false
	}
	for _, b := range data {
		if b >= 0x80 {
			return true
		}
	}
	return false
}

// Canonical returns `script:<interp>:<sha256-hex>` for commands emitted by Command.
// Always retains the full 256-bit digest because policy authorizes on exact equality.
func Canonical(command string) (string, bool) {
	interp, enc, ok := transportPayload(command)
	if !ok {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(raw)
	return CanonicalPrefix + string(interp) + ":" + hex.EncodeToString(sum[:]), true
}

const shortHex = 16 // display prefix only; never used for matching

// Short abbreviates a strictly valid Canonical token (known interp + 64 lowercase
// hex chars) for display; arbitrary strings are returned untouched so trailing
// shell commands cannot be hidden behind an ellipsis (#108).
func Short(token string) string {
	rest, ok := strings.CutPrefix(token, CanonicalPrefix)
	if !ok {
		return token
	}
	interp, digest, ok := strings.Cut(rest, ":")
	if !ok {
		return token
	}
	switch Interp(interp) {
	case POSIX, PowerShell:
	default:
		return token
	}
	if len(digest) != hex.EncodedLen(sha256.Size) || !isLowerHex(digest) {
		return token
	}
	return CanonicalPrefix + interp + ":" + digest[:shortHex] + "…"
}

// isLowerHex reports whether s is what hex.EncodeToString produces, so nothing
// carrying a shell operator, a space or an upper-case byte can pass for a
// digest.
func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CanonicalPrefix marks a persisted policy rule naming a script digest.
const CanonicalPrefix = "script:"

// transportPayload extracts (interp, base64) from the exact wrappers emitted by Command.
// The length guard prevents slice panics when prefix and suffix overlap on a shared quote.
func transportPayload(command string) (Interp, string, bool) {
	c := strings.TrimSpace(command)
	const (
		posixPre  = "printf %s '"
		posixPost = "' | base64 -d | sh"
		psPre     = "powershell -NoProfile -NonInteractive -EncodedCommand '"
		psPost    = "'"
	)
	switch {
	case wrapped(c, posixPre, posixPost):
		return POSIX, c[len(posixPre) : len(c)-len(posixPost)], true
	case wrapped(c, psPre, psPost):
		return PowerShell, c[len(psPre) : len(c)-len(psPost)], true
	}
	return "", "", false
}

// wrapped reports whether c starts with pre, ends with post, and is long enough
// to hold both without them overlapping.
func wrapped(c, pre, post string) bool {
	return len(c) >= len(pre)+len(post) && strings.HasPrefix(c, pre) && strings.HasSuffix(c, post)
}
