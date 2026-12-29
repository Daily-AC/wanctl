package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"testing"
)

func TestBoundedBeforeAllocation(t *testing.T) {
	for _, k := range []FrameType{FrameJSON, FrameData, FrameStdout, FrameStderr, 99} {
		limit := frameLimit(k)
		for _, size := range []int{0, limit + 1, MaxFrame + 1} {
			header := binary.BigEndian.AppendUint32([]byte{byte(k)}, uint32(size))
			if _, _, err := ReadBoundedFrame(bytes.NewReader(header)); !errors.Is(err, ErrBadFrame) {
				t.Fatalf("type %d size %d: %v", k, size, err)
			}
		}
		if limit > 0 {
			var b bytes.Buffer
			payload := bytes.Repeat([]byte{42}, limit)
			if err := WriteBoundedFrame(&b, k, payload); err != nil {
				t.Fatal(err)
			}
			got, p, err := ReadBoundedFrame(&b)
			if err != nil || got != k || !bytes.Equal(payload, p) {
				t.Fatal("boundary frame did not round trip")
			}
			if err := WriteBoundedFrame(io.Discard, k, append(payload, 0)); !errors.Is(err, ErrBadFrame) {
				t.Fatal(err)
			}
		}
	}
	if err := WriteBoundedFrame(shortWriter{}, FrameJSON, []byte("{}")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
}

type shortWriter struct{}

func (shortWriter) Write(b []byte) (int, error) { return len(b) - 1, nil }

func TestStrictControlJSON(t *testing.T) {
	var out struct {
		A string `json:"a"`
		B []struct {
			Value int `json:"val"`
		} `json:"b"`
		C json.RawMessage `json:"c"`
	}
	for _, raw := range []string{`{"A":"bad"}`, `{"a":"a","\u0061":"b"}`, `{"a":null}`, `{} true`, `{}!`, `{"b":[{"Val":1}]}`, `{"c":{"d":0,"d":1}}`, `{"c":[}`, `{"c":{"e":[]}`, `{"z":1}`, "{\"a\":\"\xff\"}"} {
		if DecodeStrict([]byte(raw), &out) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	if err := DecodeStrict([]byte(`{"a":"ok","b":[{"val":2}],"c":{"k":true}}`), &out); err != nil || out.B[0].Value != 2 {
		t.Fatal(err)
	}
}
