package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

// The local controller and extension protocols have smaller budgets than
// legacy RPC. Check the header before allocating any peer-sized buffer.
const (
	MaxControl = 64 << 10
	MaxChunk   = 256 << 10
)

var ErrBadFrame = errors.New("invalid or oversized frame")

func frameLimit(t FrameType) int {
	switch t {
	case FrameJSON:
		return MaxControl
	case FrameStdout, FrameStderr, FrameData:
		return MaxChunk
	}
	return 0
}

func ReadBoundedFrame(r io.Reader) (FrameType, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	t := FrameType(header[0])
	n := binary.BigEndian.Uint32(header[1:])
	if n == 0 || n > uint32(frameLimit(t)) {
		return 0, nil, ErrBadFrame
	}
	payload := make([]byte, n)
	_, err := io.ReadFull(r, payload)
	return t, payload, err
}

func WriteBoundedFrame(w io.Writer, t FrameType, payload []byte) error {
	if len(payload) == 0 || len(payload) > frameLimit(t) {
		return ErrBadFrame
	}
	return WriteFrame(checkedWriter{w}, t, payload)
}

type checkedWriter struct{ io.Writer }

func (w checkedWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

// DecodeStrict accepts a single UTF-8 object with exact, non-repeated JSON
// field names. DisallowUnknownFields alone accepts case-insensitive aliases.
// Wire types use explicit tags and no embedded fields. RawMessage leaves are
// checked for duplicate keys and decoded by the operation-specific parser.
func DecodeStrict(data []byte, dst any) error {
	t := reflect.TypeOf(dst)
	if !utf8.Valid(data) || t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Struct {
		return ErrBadFrame
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if !validJSON(dec, t.Elem(), 0) {
		return ErrBadFrame
	}
	if _, err := dec.Token(); err != io.EOF {
		return ErrBadFrame
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return ErrBadFrame
	}
	return nil
}

func validJSON(dec *json.Decoder, t reflect.Type, depth int) bool {
	if depth > 32 {
		return false
	}
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return false
	}
	if t == reflect.TypeFor[json.RawMessage]() {
		t = nil
	}
	switch tok {
	case json.Delim('{'):
		if t != nil && t.Kind() != reflect.Struct {
			return false
		}
		seen := make(map[string]bool)
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return false
			}
			seen[name] = true
			var field reflect.Type
			if t != nil {
				for i := 0; i < t.NumField(); i++ {
					f := t.Field(i)
					tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
					if name == tag && tag != "" && tag != "-" && f.IsExported() {
						field = f.Type
						break
					}
				}
				if field == nil {
					return false
				}
			}
			if !validJSON(dec, field, depth+1) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		var elem reflect.Type
		if t != nil {
			if t.Kind() != reflect.Slice || t.Elem().Kind() == reflect.Uint8 {
				return false
			}
			elem = t.Elem()
		}
		for dec.More() {
			if !validJSON(dec, elem, depth+1) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim(']')
	default:
		return t == nil || t.Kind() != reflect.Struct
	}
}
