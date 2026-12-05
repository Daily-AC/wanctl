// Package termsafe escapes untrusted terminal control characters (C0, DEL,
// C1 U+0080-U+009F) and invalid UTF-8 bytes into visible \xNN/\uNNNN forms for
// interactive terminal display only (do not apply to pipes or files).
package termsafe

import (
	"io"
	"unicode/utf8"
)

// Escape makes terminal control characters visible, preserving LF, TAB, and CRLF
// (bare CR is escaped to prevent line overwriting).
func Escape(s string) string {
	b := []byte(s)
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		if b[i] == '\r' && i+1 < len(b) && b[i+1] == '\n' {
			out = append(out, '\r', '\n')
			i += 2
			continue
		}
		var n int
		out, n = appendOne(out, b[i:], false)
		i += n
	}
	return string(out)
}

// Writer streams escaped terminal output (preserving LF, CR, TAB for progress bars)
// and buffers trailing partial UTF-8 runes until Write completes or Flush runs.
type Writer struct {
	w    io.Writer
	held []byte
}

// NewWriter returns a Writer that escapes into w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Write escapes p into the underlying writer. It reports len(p) on success:
// the caller's bytes were all consumed, whatever size they became.
func (t *Writer) Write(p []byte) (int, error) {
	data := p
	if len(t.held) > 0 {
		data = append(t.held, p...)
		t.held = nil
	}
	tail := incompleteTail(data)
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data)-tail; {
		var n int
		out, n = appendOne(out, data[i:len(data)-tail], true)
		i += n
	}
	if tail > 0 {
		t.held = append([]byte(nil), data[len(data)-tail:]...)
	}
	if len(out) > 0 {
		if _, err := t.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// Flush writes anything held back waiting for the rest of a character. At the
// end of the stream that rest is not coming, so the bytes are escaped.
func (t *Writer) Flush() error {
	if len(t.held) == 0 {
		return nil
	}
	var out []byte
	for i := 0; i < len(t.held); {
		var n int
		out, n = appendOne(out, t.held[i:], true)
		i += n
	}
	t.held = nil
	_, err := t.w.Write(out)
	return err
}

// appendOne appends the escaped form of the first character of b and reports
// how many bytes of b it consumed.
func appendOne(out, b []byte, keepCR bool) ([]byte, int) {
	r, size := utf8.DecodeRune(b)
	switch {
	case r == utf8.RuneError && size <= 1:
		return appendHex(out, `\x`, uint32(b[0]), 2), 1
	case r == '\n' || r == '\t' || (r == '\r' && keepCR):
		return append(out, byte(r)), 1
	case r < 0x20 || r == 0x7f:
		return appendHex(out, `\x`, uint32(r), 2), 1
	case r >= 0x80 && r <= 0x9f:
		return appendHex(out, `\u`, uint32(r), 4), size
	}
	return append(out, b[:size]...), size
}

func appendHex(out []byte, prefix string, v uint32, digits int) []byte {
	const hex = "0123456789abcdef"
	out = append(out, prefix...)
	for shift := (digits - 1) * 4; shift >= 0; shift -= 4 {
		out = append(out, hex[(v>>uint(shift))&0xf])
	}
	return out
}

// incompleteTail is how many bytes at the end of b begin a UTF-8 character
// whose remaining bytes have not arrived yet.
func incompleteTail(b []byte) int {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return len(b) - i
			}
			return 0
		}
	}
	return 0
}
