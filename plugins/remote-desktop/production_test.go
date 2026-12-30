//go:build desktop_e2e && (darwin || linux) && !android

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// Rust is the real controller. This pipe replaces only WebView invocation.
// The peer negotiates through Sessions over clientd; all media and input
// use the independent loopback DTLS-SRTP/SCTP connection.
type rustShell struct {
	display bool
	in      io.WriteCloser
	out     *bufio.Scanner
}

func openShell(t *testing.T) *rustShell {
	t.Helper()
	bin := os.Getenv("WANCTL_E2E_BRIDGE")
	if bin == "" || os.Getenv("WANCTL_CONFIG_DIR") == "" || os.Getenv("WANCTL_CONFIG_DIR") != os.Getenv("WANCTL_E2E_DESKTOP_DIR") {
		t.Fatal("missing isolated desktop fixture")
	}
	cmd := exec.CommandContext(t.Context(), bin, "--exact", "clientd::acceptance::production_bridge", "--nocapture")
	input, err := cmd.StdinPipe()
	must(t, err)
	output, err := cmd.StdoutPipe()
	must(t, err)
	cmd.Stderr = os.Stderr
	must(t, cmd.Start())
	t.Cleanup(func() { input.Close(); _ = cmd.Wait() })
	s := bufio.NewScanner(output)
	s.Buffer(nil, 512<<10)
	return &rustShell{in: input, out: s, display: os.Getenv("WANCTL_E2E_DISPLAY") != ""}
}

type command map[string]any

func (s *rustShell) call(t *testing.T, c command, reply any) string {
	t.Helper()
	must(t, json.NewEncoder(s.in).Encode(c))
	for s.out.Scan() {
		line, ok := strings.CutPrefix(s.out.Text(), "IPC ")
		if !ok {
			continue
		}
		var response struct {
			Value json.RawMessage `json:"value"`
			Error string          `json:"error"`
		}
		must(t, json.Unmarshal([]byte(line), &response))
		if response.Error == "" && reply != nil {
			must(t, json.Unmarshal(response.Value, reply))
		}
		return response.Error
	}
	t.Fatal("Rust bridge terminated during", c["op"])
	return ""
}

func (s *rustShell) invoke(t *testing.T, c command, reply any) {
	t.Helper()
	if code := s.call(t, c, reply); code != "" {
		t.Fatalf("%s failed: %s", c["op"], code)
	}
}

func (s *rustShell) gallery(t *testing.T) string {
	t.Helper()
	var result struct {
		Devices []struct {
			DisplayHandle                             string `json:"display_handle"`
			ID, Handle, Name, Platform                string
			Online, View, Control, Synthetic, Display bool
		}
	}
	s.invoke(t, command{"op": "gallery"}, &result)
	if len(result.Devices) != 1 {
		t.Fatal("missing authorized gallery device")
	}
	d := result.Devices[0]
	if d.Display != s.display || d.Name != "studio" || !strings.HasPrefix(d.ID, "lab/") || d.Platform == "" || !d.Online || !d.View || !d.Control || !d.Synthetic || !noncePattern.MatchString(d.Handle) {
		t.Fatal("invalid gallery metadata")
	}
	if s.display {
		if !noncePattern.MatchString(d.DisplayHandle) || d.DisplayHandle == d.Handle {
			t.Fatal("non-distinct source handles")
		}
		return d.DisplayHandle
	}
	return d.Handle
}

type liveViewer struct {
	*viewer
	id    string
	shell *rustShell
	epoch uint64
}

func (s *rustShell) live(t *testing.T, mode Mode) *liveViewer {
	t.Helper()
	intent := string(mode)
	if mode == ViewOnly {
		intent = "view"
	}
	if s.display {
		intent = "display_" + intent
	}
	var id string
	handle := s.gallery(t)
	s.invoke(t, command{"op": "open", "handle": handle, "intent": intent}, &id)
	if !noncePattern.MatchString(id) || id == handle {
		t.Fatal("invalid session binding")
	}
	if s.call(t, command{"op": "open", "handle": handle, "intent": "human"}, nil) != "busy" {
		t.Fatal("second writer admitted in one shell")
	}
	ctx, cancel := context.WithCancel(t.Context())
	pc, err := loopbackAPI().NewPeerConnection(webrtc.Configuration{})
	must(t, err)
	t.Cleanup(func() { cancel(); pc.Close() })
	v := &viewer{h264: s.display, pc: pc, frames: make(chan []byte, 8), replies: make(chan reply, 64), cancel: cancel}
	v.negotiate(t, ctx, id, func(sig Signal) {
		s.invoke(t, command{"op": "send", "signal": sig}, nil)
	}, func() Signal {
		var sig Signal
		s.invoke(t, command{"op": "receive", "id": id}, &sig)
		return sig
	})
	state := v.state(t, mode)
	if mode != ViewOnly && state.Epoch == 0 || !reliable(v.dc) || pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
		t.Fatal("invalid negotiated writer")
	}
	pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	must(t, err)
	if pair == nil || !net.ParseIP(pair.Local.Address).IsLoopback() || !net.ParseIP(pair.Remote.Address).IsLoopback() {
		t.Fatal("non-loopback ICE route")
	}
	if s.display {
		decodeH264(t, v)
	} else {
		decodeVP8(t, v)
		t.Logf("%s epoch %d: 3 decrypted, decoded VP8 frames and ordered reliable input", mode, state.Epoch)
	}
	return &liveViewer{v, id, s, state.Epoch}
}

// Build a tiny IVF stream from decrypted, depacketized RTP only. Decode in
// memory with an independent decoder and verify three full, moving frames.
func decodeVP8(t *testing.T, v *viewer) {
	t.Helper()
	var ivf bytes.Buffer
	ivf.WriteString("DKIF")
	put := func(value any) { must(t, binary.Write(&ivf, binary.LittleEndian, value)) }
	put(uint16(0))
	put(uint16(32))
	ivf.WriteString("VP80")
	put(uint16(640))
	put(uint16(400))
	put(uint32(16))
	put(uint32(1))
	put(uint32(3))
	put(uint32(0))
	for i := range 3 {
		frame := take(t, v.frames)
		put(uint32(len(frame)))
		put(uint64(i))
		ivf.Write(frame)
	}
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-f", "ivf", "-i", "pipe:0", "-frames:v", "3", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
	cmd.Stdin = &ivf
	pixels, err := cmd.Output()
	must(t, err)
	const size = 640 * 400
	if len(pixels) != 3*size || bytes.Equal(pixels[:size], pixels[2*size:]) {
		t.Fatal("VP8 decoder did not produce moving video")
	}
}

func (v *liveViewer) close(t *testing.T, confirmed bool) {
	t.Helper()
	if confirmed {
		// Mirror viewer.js exactly: disarm over SCTP without waiting for
		// its reply, then send the independently authenticated stop/FIN.
		must(t, v.dc.SendText(`{"type":"stop"}`))
	}
	code := v.shell.call(t, command{"op": "close", "id": v.id}, nil)
	if (code == "") != confirmed {
		t.Fatalf("teardown confirmed=%t, Rust error=%q", confirmed, code)
	}
	v.cancel()
	v.pc.Close()
}

func (v *liveViewer) input(t *testing.T, holder bool) {
	t.Helper()
	first := Input{Type: "keydown", Code: "KeyA", Epoch: max(v.epoch, 1), Seq: 1}
	x, y, button := 0.0, 0.5, 0
	second := Input{Type: "pointermove", X: &x, Y: &y, Button: &button, Epoch: first.Epoch, Seq: 2}
	if !holder {
		v.send(t, first, "rejected")
		v.send(t, second, "rejected")
		return
	}
	stale := first
	stale.Epoch++
	v.send(t, stale, "rejected")
	v.send(t, first, "ack")
	v.send(t, first, "rejected")
	v.send(t, second, "ack")
}

func (v *liveViewer) interrupted(t *testing.T, at time.Time) {
	t.Helper()
	// Observe loss without closing the viewer or reading a cached status.
	// A surviving child would acknowledge the next correctly sequenced key.
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for v.dc.ReadyState() == webrtc.DataChannelStateOpen && v.pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		select {
		case <-deadline.C:
			t.Fatal("WebRTC survived loss of its controlling process")
		case <-poll.C:
		}
	}
	t.Logf("transport loss closed peer within %s", time.Since(at).Round(time.Millisecond))
	event, _ := json.Marshal(Input{Type: "keyup", Code: "KeyA", Epoch: v.epoch, Seq: 3})
	_ = v.dc.SendText(string(event))
	quiet := time.NewTimer(150 * time.Millisecond)
	defer quiet.Stop()
	for {
		select {
		case r := <-v.replies:
			if r.Type == "ack" {
				t.Fatal("input acknowledged after disconnect")
			}
		case <-quiet.C:
			v.close(t, false)
			return
		}
	}
}

// TestProductionViewer is invoked by TestL3DesktopLoopback in the parent
// module. Its test commands control only the local fixture lifecycle.
func TestProductionViewer(t *testing.T) {
	parent := bufio.NewScanner(os.Stdin)
	request := func(what string) {
		t.Helper()
		fmt.Println("E2E " + what)
		if !parent.Scan() || parent.Text() != "ok" {
			t.Fatal("fixture failed", what)
		}
	}
	s := openShell(t)
	if s.display {
		view := s.live(t, ViewOnly)
		view.input(t, false)
		view.close(t, true)
		request("quiescent")
		refused := func(want string) {
			var id string
			s.invoke(t, command{"op": "open", "handle": s.gallery(t), "intent": "display_human"}, &id)
			if code := s.call(t, command{"op": "receive", "id": id}, nil); code != want {
				t.Fatalf("display admission got %s want %s", code, want)
			}
			if code := s.call(t, command{"op": "close", "id": id}, nil); code != want {
				t.Fatalf("display close got %s want %s", code, want)
			}
		}
		if os.Getenv("WANCTL_E2E_DISPLAY") == "unarmed" {
			refused("untrusted")
			request("quiescent")
			return
		}
		request("start-opencu")
		human := s.live(t, Human)
		human.input(t, true)
		request("native")
		human.send(t, Input{Type: "keydown", Code: "KeyB", Epoch: human.epoch, Seq: 3}, "ack")
		stopped := human.state(t, ViewOnly)
		if stopped.Cause != PhysicalInput || stopped.Epoch <= human.epoch || stopped.Ready {
			t.Fatal("physical stop missing")
		}
		human.close(t, true)
		request("quiescent")
		refused("physical_cooldown")
		time.Sleep(2100 * time.Millisecond)
		ai := s.live(t, AI)
		if ai.epoch <= human.epoch {
			t.Fatal("stale display epoch")
		}
		ai.input(t, false)
		ai.close(t, true)
		request("quiescent")
		return
	}
	for _, pair := range [][2]string{{"switch", "restore"}, {"repin", "unpin"}} {
		handle := s.gallery(t)
		open := command{"op": "open", "handle": handle, "intent": "human"}
		request(pair[0])
		if code := s.call(t, open, nil); code != "stale" {
			t.Fatal("stale selection accepted", code)
		}
		request(pair[1])
		if code := s.call(t, open, nil); code != "stale" {
			t.Fatal("rejected handle resurrected", code)
		}
	}
	request("stale-rejected")

	request("deny-next")
	var denied string
	s.invoke(t, command{"op": "open", "handle": s.gallery(t), "intent": "human"}, &denied)
	if s.call(t, command{"op": "receive", "id": denied}, nil) != "untrusted" {
		t.Fatal("negative local decision ignored")
	}
	if s.call(t, command{"op": "close", "id": denied}, nil) != "untrusted" {
		t.Fatal("denied open returned successful cleanup")
	}

	view := s.live(t, ViewOnly)
	view.input(t, false)
	view.close(t, true)
	request("quiescent")

	human := s.live(t, Human)
	human.input(t, true)
	request("native")
	human.close(t, true)
	request("quiescent")

	ai := s.live(t, AI)
	if ai.epoch <= human.epoch {
		t.Fatal("old input epoch reused")
	}
	ai.input(t, false)
	state := ai.send(t, Input{Type: "keydown", Code: "Escape"}, "state")
	if state.Cause != Escape || state.Epoch <= ai.epoch || state.Ready {
		t.Fatal("Esc failed to revoke AI")
	}
	ai.input(t, false)
	ai.close(t, true)
	request("quiescent")

	old := s.live(t, AI)
	other := openShell(t)
	takeover := other.live(t, Human)
	if takeover.epoch <= old.epoch {
		t.Fatal("takeover did not advance epoch")
	}
	if old.dc.ReadyState() == webrtc.DataChannelStateOpen && old.pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		t.Fatal("AI peer remained live after human takeover")
	}
	old.close(t, false)
	takeover.send(t, Input{Type: "keydown", Code: "KeyZ", Seq: 1, Epoch: old.epoch}, "rejected")
	takeover.input(t, true)
	takeover.close(t, true)
	request("quiescent")

	// A DataChannel stop alone must disarm the host and end an abandoned
	// session even when the viewer withholds the signaling FIN.
	abandoned := s.live(t, Human)
	abandoned.input(t, true)
	state = abandoned.send(t, Input{Type: "keydown", Code: "Escape"}, "state")
	if state.Cause != Escape || state.Epoch <= abandoned.epoch {
		t.Fatal("abandoned writer ignored Esc")
	}
	abandoned.send(t, Input{Type: "keyup", Code: "KeyA", Epoch: abandoned.epoch, Seq: 3}, "rejected")
	at := time.Now()
	for abandoned.dc.ReadyState() == webrtc.DataChannelStateOpen && abandoned.pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		if time.Since(at) > 2*time.Second {
			t.Fatal("host kept an abandoned writer after Esc")
		}
		time.Sleep(10 * time.Millisecond)
	}
	abandoned.close(t, false)
	request("await-reap")

	for _, change := range [][2]string{{"repin", "unpin"}, {"unpair", "pair"}} {
		v := s.live(t, Human)
		v.input(t, true)
		at := time.Now()
		request(change[0])
		v.interrupted(t, at)
		request("await-reap")
		request(change[1])
	}

	// Exercise a real, unmodified 55-second budget. A live peer and valid
	// controller input near the end may not extend or renew the grant.
	started := time.Now()
	expiring := s.live(t, Human)
	expiring.input(t, true)
	time.Sleep(time.Until(started.Add(50 * time.Second)))
	expiring.send(t, Input{Type: "keyup", Code: "KeyA", Epoch: expiring.epoch, Seq: 3}, "ack")
	for expiring.dc.ReadyState() == webrtc.DataChannelStateOpen && expiring.pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
		if time.Since(started) > 57*time.Second {
			t.Fatal("live input extended the grant")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if time.Since(started) < 54*time.Second {
		t.Fatal("desktop stopped before the configured budget")
	}
	t.Logf("real 55-second grant expired at %s without renewal", time.Since(started).Round(time.Millisecond))
	expiring.close(t, false)
	request("await-reap")

	for _, kill := range []string{"kill-clientd", "kill-agent"} {
		v := s.live(t, Human)
		v.input(t, true)
		at := time.Now()
		request(kill)
		v.interrupted(t, at)
		if kill == "kill-clientd" {
			request("await-reap")
			request("restart-clientd")
		}
	}
}
