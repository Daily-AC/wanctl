package clientd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/protocol"
)

func desktopStart() Start {
	return Start{ID: "0123456789abcdef0123456789abcdef", Op: "remote-desktop", Target: "demo/studio", BudgetMS: 55000, ConfigEpoch: 3, Args: json.RawMessage(`{"intent":"view"}`)}
}

func TestDesktopRPCClosedSchemaAndNoFallback(t *testing.T) {
	for _, intent := range []string{"human", "view", "ai"} {
		s := desktopStart()
		s.Args, _ = json.Marshal(desktopArgs{intent})
		if !s.valid() {
			t.Fatal(intent)
		}
		r, err := s.desktopRequest()
		if err != nil || r.RequestID != s.ID {
			t.Fatal("nonce lost")
		}
		r.Deadline = time.Now().Add(50 * time.Second)
		if got, ok := r.DesktopIntent(); !ok || got != intent {
			t.Fatal("wire intent changed")
		}
		f := &fallbackCounter{}
		if _, err := (Local{Disabled: true, Fallback: f}).Open(t.Context(), s); !errors.Is(err, ErrUnavailable) || f.count != 0 {
			t.Fatal("desktop silently fell back")
		}
	}
	for _, args := range []string{"", "null", "{}", "[]", `{"intent":"VIEW"}`, `{"Intent":"view"}`, `{"intent":"view","intent":"ai"}`, `{"intent":"ai","epoch":2}`, `{"intent":"human","resource":"display"}`, `{"intent":"control"}`, `{"intent":"view","path":"example"}`} {
		s := desktopStart()
		s.Args = json.RawMessage(args)
		if s.valid() {
			t.Fatalf("accepted %q", args)
		}
	}
	for _, change := range []func(*Start){
		func(s *Start) { s.BudgetMS = 0 }, func(s *Start) { s.BudgetMS++ },
		func(s *Start) { s.Target = "studio" }, func(s *Start) { s.Target = "demo/" }, func(s *Start) { s.Target = "/studio" },
		func(s *Start) { s.Target = "demo/other/studio" }, func(s *Start) { s.ID = strings.ToUpper(s.ID) },
		func(s *Start) { s.ID = "" }, func(s *Start) { s.ID = s.ID[1:] }, func(s *Start) { s.ID = strings.Repeat("x", 32) },
	} {
		s := desktopStart()
		change(&s)
		if s.valid() {
			t.Fatal("accepted invalid desktop start")
		}
	}
}

func signalPacket(t *testing.T, s desktopSignal) []byte {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := protocol.WriteBoundedFrame(&buf, protocol.FrameJSON, b); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSignalFramesPreserveEverySplitAndCoalescing(t *testing.T) {
	id := desktopStart().ID
	for _, direction := range []bool{true, false} {
		first := "answer"
		if direction {
			first = "offer"
		}
		data := signalPacket(t, desktopSignal{Session: id, Generation: 1, Op: first, SDP: "v=0\r\n"})
		data = append(data, signalPacket(t, desktopSignal{Session: id, Generation: 1, Op: "trickle-ice", Candidate: "candidate:test"})...)
		data = append(data, signalPacket(t, desktopSignal{Session: id, Generation: 1, Op: "end"})...)
		if direction {
			data = append(data, signalPacket(t, desktopSignal{Session: id, Generation: 1, Op: "stop"})...)
		}
		for i := 1; i <= len(data); i++ {
			var out bytes.Buffer
			f := signalFrames{id: id, toDevice: direction}
			for _, part := range [][]byte{data[:i], data[i:]} {
				if len(part) > 0 && f.feed(part, func(b []byte) error { _, err := out.Write(b); return err }) != nil {
					t.Fatalf("split %d", i)
				}
			}
			if !bytes.Equal(data, out.Bytes()) || f.stopped != direction || f.pending.Len() != 0 || !f.ended {
				t.Fatal("signal bytes changed")
			}
		}
	}
}

func TestSignalFramesRejectNonSignalingAndStaleInput(t *testing.T) {
	id := desktopStart().ID
	stop := signalPacket(t, desktopSignal{Session: id, Generation: 1, Op: "stop"})
	for _, packet := range [][]byte{
		signalPacket(t, desktopSignal{Session: id, Generation: 1, Op: "keydown"}),
		signalPacket(t, desktopSignal{Session: id, Generation: 1, Op: "answer", SDP: "v=0"}),
		signalPacket(t, desktopSignal{Session: id, Generation: 2, Op: "stop"}),
		signalPacket(t, desktopSignal{Session: "other", Generation: 1, Op: "stop"}),
		{1, 0, 1, 0, 1}, {1, 0, 0, 0, 0}, {5, 0, 0, 0, 2, 1, 2}, append(bytes.Clone(stop), 1),
	} {
		f := signalFrames{id: id, toDevice: true}
		if err := f.feed(packet, func([]byte) error { t.Fatal("non-signal forwarded"); return nil }); !errors.Is(err, ErrProtocol) {
			t.Fatal("expected protocol failure")
		}
	}
	f := signalFrames{id: id, toDevice: true}
	if err := f.feed(stop, func([]byte) error { return nil }); err != nil || !f.stopped {
		t.Fatal("early stop not accepted")
	}
	if f.feed(stop, func([]byte) error { return nil }) == nil {
		t.Fatal("stop replayed")
	}
}

func TestGalleryBoundedWithNoPrivateFields(t *testing.T) {
	for _, name := range []string{"test", strings.Repeat("<&>", 80)} {
		var devices []client.DesktopDevice
		for i := range 500 {
			devices = append(devices, client.DesktopDevice{Target: fmt.Sprintf("demo/%d", i), Name: name, Platform: "Linux"})
		}
		id := strings.Repeat("<", 128)
		result, err := galleryResult(id, testKey, devices)
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		if err := writeJSON(&body, control{ID: id, Kind: "result", Result: result}); err != nil {
			t.Fatal("response exceeded 64 KiB", err)
		}
		var out pingResult
		if json.Unmarshal(result, &out) != nil || !out.OK || out.Gallery == nil || out.Gallery.Scope != testKey.Profile || out.Gallery.ConfigEpoch != testKey.ConfigEpoch || len(out.Gallery.Devices) == 0 || len(out.Gallery.Devices) > 256 {
			t.Fatal("invalid gallery")
		}
		if name == "test" && len(out.Gallery.Devices) != 256 {
			t.Fatal("wrong gallery cap")
		}
		for _, key := range []string{"pending_approvals", "active_tunnels", "fingerprint", "token", "relay", "pin"} {
			if bytes.Contains(result, []byte(key)) {
				t.Fatal("invented counter or private field", key)
			}
		}
	}
}

func TestNoDesktopDispatchOnUnauthorizedSelection(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TOKEN", "")
	s := testServer(t, func(context.Context, *client.SessionPool, Start, <-chan []byte, func(Event) error) (json.RawMessage, error) {
		t.Error("untrusted desktop dispatched")
		return nil, nil
	})
	if _, _, err := openTest(t, s, desktopStart()); err == nil {
		t.Fatal("untrusted target was accepted")
	}
}

func TestDesktopCancellationCanOvertakePendingConsent(t *testing.T) {
	for _, mode := range []string{"cancel", "disconnect", "bare-fin", "stop-fin", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			s := desktopStart()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			front, back := net.Pipe()
			defer front.Close()
			defer back.Close()
			_ = front.SetDeadline(time.Now().Add(time.Second))
			in := make(chan []byte, maxDesktopCandidates+3)
			done := make(chan struct{})
			go func() { defer close(done); readInput(ctx, back, s, in) }()
			send := func(op string) {
				sig := desktopSignal{Op: op, Session: s.ID, Generation: 1}
				if op == "offer" {
					sig.SDP = "v=0"
				}
				if op == "trickle-ice" {
					sig.Candidate = "candidate:test"
				}
				f := signalPacket(t, sig)
				for _, part := range [][]byte{f[:1], f[1:4], f[4:]} {
					if err := protocol.WriteBoundedFrame(front, protocol.FrameData, part); err != nil {
						t.Fatal(err)
					}
				}
			}
			send("offer")
			for range maxDesktopCandidates {
				send("trickle-ice")
			}
			send("end")
			switch mode {
			case "cancel":
				_ = writeJSON(front, control{Kind: "cancel", ID: s.ID})
			case "disconnect":
			case "bare-fin":
				_ = writeJSON(front, control{Kind: "fin", ID: s.ID})
			case "stop-fin":
				send("stop")
				_ = writeJSON(front, control{Kind: "fin", ID: s.ID})
			case "truncated":
				_ = protocol.WriteBoundedFrame(front, protocol.FrameData, []byte{1, 0})
				_ = writeJSON(front, control{Kind: "fin", ID: s.ID})
			}
			front.Close()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("approval hid cancellation")
			}
			for len(in) > 0 {
				<-in
			}
			select {
			case _, ok := <-in:
				if ok || mode != "stop-fin" {
					t.Fatal("malformed close looked clean")
				}
			default:
				if mode == "stop-fin" {
					t.Fatal("proper stop/FIN not delivered")
				}
			}
		})
	}
}

func TestEmptyGalleryIsPresentWithoutCounters(t *testing.T) {
	raw, err := galleryResult("probe", testKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	var result pingResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Gallery == nil || result.Gallery.Devices == nil || len(result.Gallery.Devices) != 0 {
		t.Fatal("empty discovery must still return an explicit device list")
	}
	if bytes.Contains(raw, []byte("pending_approvals")) || bytes.Contains(raw, []byte("active_tunnels")) {
		t.Fatal("empty discovery fabricated a count")
	}
	noGallery, err := json.Marshal(pingResult{OK: true})
	if err != nil || bytes.Contains(noGallery, []byte("gallery")) {
		t.Fatal("unavailable discovery must omit the gallery")
	}
}

func TestDisplayIntentDoesNotChangeLegacyResource(t *testing.T) {
	for _, mode := range []string{"view", "human", "ai"} {
		s := desktopStart()
		s.Args, _ = json.Marshal(desktopArgs{"display_" + mode})
		r, err := s.desktopRequest()
		if err != nil || !r.IsDisplay() {
			t.Fatal(mode, err)
		}
		r.Deadline = time.Now().Add(time.Second)
		if got, ok := r.DesktopIntent(); !ok || got != mode {
			t.Fatal("intent lost")
		}
	}
}
