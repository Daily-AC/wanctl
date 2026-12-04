package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"
)

func TestPBT_FrameRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 1))
	types := []FrameType{FrameJSON, FrameStdout, FrameStderr, FrameData}
	for i := 0; i < 300; i++ {
		ft := types[rng.IntN(len(types))]
		n := rng.IntN(4096)
		if i == 0 {
			n = 0
		}
		payload := make([]byte, n)
		for j := range payload {
			payload[j] = byte(rng.Uint32())
		}
		var buf bytes.Buffer
		if err := WriteFrame(&buf, ft, payload); err != nil {
			t.Fatalf("case %d WriteFrame(ft=%d len=%d): %v", i, ft, n, err)
		}
		gotType, gotPayload, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("case %d ReadFrame: %v", i, err)
		}
		if gotType != ft || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("case %d round-trip mismatch: got (type=%d len=%d), want (type=%d len=%d)", i, gotType, len(gotPayload), ft, len(payload))
		}
		if buf.Len() != 0 {
			t.Fatalf("case %d trailing bytes: %d", i, buf.Len())
		}
	}
}

func TestPBT_FrameRejectsOversizedAndTruncatedWithoutPanic(t *testing.T) {
	var hdr [5]byte
	hdr[0] = byte(FrameData)
	binary.BigEndian.PutUint32(hdr[1:], uint32(MaxFrame+1))
	if _, _, err := ReadFrame(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("expected error for oversized frame header")
	}

	rng := rand.New(rand.NewPCG(20261205, 2))
	for i := 0; i < 200; i++ {
		raw := make([]byte, rng.IntN(64))
		for j := range raw {
			raw[j] = byte(rng.Uint32())
		}
		_, _, _ = ReadFrame(bytes.NewReader(raw))
	}
}

func TestPBT_MessageRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 3))
	kinds := []string{KindHello, KindExec, KindExit, KindError, KindReject, KindOK, KindStatus, KindDesktop}
	for i := 0; i < 200; i++ {
		m := Message{
			Kind:      kinds[rng.IntN(len(kinds))],
			Action:    "act",
			RequestID: DesktopNewID(),
			Command:   randPrintable(rng, 80),
			Reason:    randPrintable(rng, 40),
			Code:      rng.IntN(256),
			OneShot:   rng.IntN(2) == 1,
		}
		var buf bytes.Buffer
		if err := WriteMessage(&buf, m); err != nil {
			t.Fatalf("case %d WriteMessage: %v", i, err)
		}
		got, err := ReadMessage(&buf)
		if err != nil {
			t.Fatalf("case %d ReadMessage: %v", i, err)
		}
		if got.Kind != m.Kind || got.Action != m.Action || got.RequestID != m.RequestID || got.Command != m.Command || got.Reason != m.Reason || got.Code != m.Code || got.OneShot != m.OneShot {
			t.Fatalf("case %d mismatch: got %+v want %+v", i, got, m)
		}
	}
}

func TestPBT_DesktopSummarySanitization(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 4))
	for i := 0; i < 200; i++ {
		secret := "SECRET_TYPED_PAYLOAD_" + DesktopNewID()
		req := &DesktopRequest{
			ScreenshotID: "snap-1",
			Actions: []DesktopAction{
				{Type: "type", Text: secret},
				{Type: "focus", Title: secret},
				{Type: "launch", Program: secret},
				{Type: "click", X: rng.IntN(2000), Y: rng.IntN(2000)},
				{Type: "bogus\x00\x1b\n" + secret},
			},
		}
		for _, coords := range []bool{false, true} {
			s := DesktopSummary("act", req, coords)
			if strings.Contains(s, secret) {
				t.Fatalf("case %d leaked secret payload into DesktopSummary: %q", i, s)
			}
			if strings.IndexFunc(s, unicode.IsControl) >= 0 {
				t.Fatalf("case %d control character survived in DesktopSummary: %q", i, s)
			}
		}

		ocReq := &DesktopRequest{
			Tool:      "click\x00\x1b[31m\n\t" + strings.Repeat("x", 400),
			Arguments: json.RawMessage(`{"app":"notes\r\n\x07","secret":"` + secret + `"}`),
		}
		ocSum := DesktopSummary("act", ocReq, true)
		if strings.Contains(ocSum, secret) {
			t.Fatalf("case %d leaked non-app OpenCU argument into DesktopSummary: %q", i, ocSum)
		}
		if strings.IndexFunc(ocSum, unicode.IsControl) >= 0 {
			t.Fatalf("case %d control character survived in OpenCU DesktopSummary: %q", i, ocSum)
		}
	}
}

func FuzzFrameRoundTrip(f *testing.F) {
	f.Add(byte(FrameJSON), []byte(`{"kind":"ok"}`))
	f.Add(byte(FrameStdout), []byte("hello world\n"))
	f.Add(byte(FrameStderr), []byte{})
	f.Add(byte(FrameData), []byte{0x00, 0xff, 0xd8, 0xff, 0xe0})
	f.Fuzz(func(t *testing.T, ft byte, payload []byte) {
		if len(payload) > MaxFrame {
			return
		}
		var buf bytes.Buffer
		if err := WriteFrame(&buf, FrameType(ft), payload); err != nil {
			t.Fatalf("WriteFrame: %v", err)
		}
		gotType, gotPayload, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if gotType != FrameType(ft) || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("round-trip mismatch")
		}
	})
}

func FuzzReadFrameArbitraryBytes(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 0, 0, 0})
	f.Add([]byte{1, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{5, 0, 0, 0, 4, 'a', 'b'})
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _, _ = ReadFrame(bytes.NewReader(raw))
	})
}

func FuzzDesktopSummaryAndValidate(f *testing.F) {
	f.Add("act", "click", "hello\x00world", "ctrl+c")
	f.Add("screenshot", "", "", "")
	f.Add("act", "type", "normal text", "enter")
	f.Fuzz(func(t *testing.T, action, actType, text, key string) {
		req := &DesktopRequest{
			ScreenshotID: "s1",
			Actions:      []DesktopAction{{Type: actType, Text: text, Key: key}},
		}
		_ = DesktopValidate(action, req)
		s := DesktopSummary(action, req, true)
		if strings.IndexFunc(s, unicode.IsControl) >= 0 {
			t.Fatalf("control character leaked in DesktopSummary: %q", s)
		}
	})
}

func randPrintable(rng *rand.Rand, maxLen int) string {
	n := rng.IntN(maxLen + 1)
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(32 + rng.IntN(95))
	}
	return string(b)
}
