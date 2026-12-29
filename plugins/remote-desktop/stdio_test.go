package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"wanctl/plugins/remote-desktop/capture"
)

type forbiddenIO struct{}

func (forbiddenIO) Read([]byte) (int, error)  { panic("privileged process read input") }
func (forbiddenIO) Write([]byte) (int, error) { panic("privileged process wrote protocol data") }

func TestPrivilegeCheckPrecedesHandshake(t *testing.T) {
	t.Setenv("WANCTL_MODE", "bypass")
	if !errors.Is(run(t.Context(), func() bool { return false }, stdio{forbiddenIO{}, forbiddenIO{}}), errPrivileged) {
		t.Fatal("did not fail closed")
	}
}

func TestStrictWire(t *testing.T) {
	for _, raw := range []string{
		`{"op":"stop","op":"offer"}`, `{"Op":"offer"}`, `{"op":"stop"}[]`,
		`{"op":null}`, `{"op":"stop","approved":true}`, `[]`, `{"generation":-1}`,
	} {
		if strict([]byte(raw), &Signal{}) == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, n := range []struct {
		kind byte
		n    uint32
	}{{jsonFrame, 0}, {jsonFrame, 65537}, {dataFrame, 262145}, {2, 12}, {4, 2}} {
		header := binary.BigEndian.AppendUint32([]byte{n.kind}, n.n)
		if _, err := readFrame(bytes.NewReader(header)); !errors.Is(err, errProtocol) {
			t.Fatal("invalid header consumed body")
		}
	}
	for _, m := range []Signal{
		{Op: "end", Session: "other", Generation: 1},
		{Op: "offer", Session: sessionID, Generation: 2, SDP: "v=0"},
		{Op: "trickle-ice", Session: sessionID, Generation: 1, Candidate: "candidate:x\n"},
		{Op: "stop", Session: sessionID, Generation: 1, SDP: "unexpected"},
	} {
		if m.valid(sessionID) {
			t.Fatal("invalid signal binding or shape")
		}
	}
}

func TestNoGrantEscalationOrNativeFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, r := range []openRequest{
		{Method: "view", Resource: "synthetic/human/1"},
		{Method: "control", Resource: "synthetic"},
		{Method: "control", Resource: "synthetic/human"},
		{Method: "control", Resource: "synthetic/human/0"},
		{Method: "control", Resource: "synthetic/human/12/34"},
		{Method: "control", Resource: "synthetic/human/9007199254740992"},
		{Method: "control", Resource: "display"},
	} {
		r.RequestID = sessionID
		if s, err := openSession(ctx, r); s != nil || err == nil {
			t.Fatalf("invalid grant %q", r.Resource)
		}
	}
	if _, err := openSession(ctx, openRequest{Method: "view", Resource: "display"}); !errors.Is(err, capture.ErrUnavailable) {
		t.Fatal("native request silently downgraded")
	}
}

func data(seq uint64, body []byte) frame {
	b := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(nil, 1), seq)
	return frame{dataFrame, append(b, body...)}
}

func TestReassemblyAndCredit(t *testing.T) {
	var r receiver
	got := make(chan Signal, 2)
	end := Signal{Op: "end", Session: sessionID, Generation: 1}
	part := jsonPacket(end).encode()
	must(t, r.accept(t.Context(), data(1, part[:2]).data, got))
	must(t, r.accept(t.Context(), data(2, append(part[2:], part...)).data, got))
	if take(t, got) != end || take(t, got) != end {
		t.Fatal("coalesced signals")
	}
	if r.accept(t.Context(), data(2, part).data, got) == nil {
		t.Fatal("sequence replay")
	}
	r.consumed = maxChunk - 1
	if r.accept(t.Context(), data(3, part).data, got) == nil {
		t.Fatal("receive credit exceeded")
	}
}

func startChild(t *testing.T) (net.Conn, <-chan error) {
	t.Helper()
	host, child := net.Pipe()
	must(t, host.SetDeadline(time.Now().Add(5*time.Second)))
	t.Cleanup(func() { host.Close() })
	done := make(chan error, 1)
	go func() {
		defer child.Close()
		done <- run(t.Context(), func() bool { return true }, stdio{child, child})
	}()
	return host, done
}

func sendPacket(t *testing.T, c io.Writer, f frame) {
	t.Helper()
	_, err := c.Write(f.encode())
	must(t, err)
}

func expect(t *testing.T, c io.Reader, op string) {
	t.Helper()
	f, err := readFrame(c)
	must(t, err)
	var e envelope
	if f.kind != jsonFrame || strict(f.data, &e) != nil || e.Op != op || e.V != 1 || e.SID != 1 {
		t.Fatalf("expected %s", op)
	}
}

func TestStdioNegotiationAndFlowControl(t *testing.T) {
	host, done := startChild(t)
	helloMsg := hello{Op: "ext_hello", Versions: []int{1}, ID: pluginID, Version: pluginVersion, API: 1}
	sendPacket(t, host, jsonPacket(helloMsg))
	f, err := readFrame(host)
	must(t, err)
	var ack hello
	if f.kind != jsonFrame || strict(f.data, &ack) != nil || ack.ID != pluginID || ack.Version != pluginVersion || ack.ExtVersion != 1 ||
		ack.API != 1 || ack.Op != "ext_ok" {
		t.Fatal("bad plugin identity")
	}
	req := openRequest{Op: "open", V: 1, SID: 1, RequestID: sessionID, Plugin: pluginID, Method: "view", Resource: "synthetic", Credit: 3, DeadlineMS: 5000}
	sendPacket(t, host, jsonPacket(req))
	expect(t, host, "accepted")
	pc, err := loopbackAPI().NewPeerConnection(webrtc.Configuration{})
	must(t, err)
	defer pc.Close()
	_, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	must(t, err)
	proto := inputProtocol
	_, err = pc.CreateDataChannel("input", &webrtc.DataChannelInit{Protocol: &proto})
	must(t, err)
	offer, err := pc.CreateOffer(nil)
	must(t, err)
	body := jsonPacket(Signal{Op: "offer", Session: sessionID, Generation: 1, SDP: offer.SDP}).encode()
	sendPacket(t, host, data(1, body[:3]))
	sendPacket(t, host, data(2, body[3:]))
	first, err := readFrame(host)
	must(t, err)
	if first.kind != dataFrame || len(first.data) != dataHeader+3 || binary.BigEndian.Uint64(first.data[4:]) != 1 {
		t.Fatal("sender ignored credit")
	}
	sendPacket(t, host, jsonPacket(envelope{Op: "window", V: 1, SID: 1, Credit: maxChunk}))
	second, err := readFrame(host)
	must(t, err)
	if second.kind != dataFrame || binary.BigEndian.Uint64(second.data[4:]) != 2 {
		t.Fatal("lost sequence")
	}
	var answer Signal
	joined := append(first.data[dataHeader:], second.data[dataHeader:]...)
	if len(joined) < 5 || joined[0] != jsonFrame || binary.BigEndian.Uint32(joined[1:]) != uint32(len(joined)-5) ||
		json.Unmarshal(joined[5:], &answer) != nil || answer.Op != "answer" || !answer.valid(sessionID) {
		t.Fatal("missing answer")
	}
	for {
		f, err := readFrame(host)
		must(t, err)
		if f.kind != dataFrame || len(f.data) < 17 {
			t.Fatal("missing ICE")
		}
		var ice Signal
		must(t, json.Unmarshal(f.data[17:], &ice))
		if ice.Op == "end" {
			break
		}
		if ice.Op != "trickle-ice" {
			t.Fatal("unexpected signaling")
		}
	}
	sendPacket(t, host, data(3, jsonPacket(Signal{Op: "stop", Session: sessionID, Generation: 1}).encode()))
	expect(t, host, "fin")
	sendPacket(t, host, jsonPacket(envelope{Op: "fin", V: 1, SID: 1}))
	sendPacket(t, host, jsonPacket(envelope{Op: "close", V: 1, SID: 1}))
	expect(t, host, "close")
	must(t, take(t, done))
}

func TestRejectWrongHostVersion(t *testing.T) {
	host, done := startChild(t)
	sendPacket(t, host, jsonPacket(hello{Op: "ext_hello", Versions: []int{1}, ID: pluginID, Version: "0.0.1", API: 1}))
	if !errors.Is(take(t, done), errProtocol) {
		t.Fatal("incompatible version accepted")
	}
}

func TestFinishPreservesReadErrors(t *testing.T) {
	closeFrame := jsonPacket(envelope{V: 1, SID: 1, Op: "close"}).encode()
	for _, tc := range []struct {
		name  string
		input []byte
		want  error
	}{
		{"boundary", nil, nil},
		{"after fin", jsonPacket(envelope{V: 1, SID: 1, Op: "fin"}).encode(), nil},
		{"partial header", closeFrame[:4], io.ErrUnexpectedEOF},
		{"absent payload", closeFrame[:5], io.ErrUnexpectedEOF},
		{"partial payload", closeFrame[:len(closeFrame)-1], io.ErrUnexpectedEOF},
		{"bad kind", []byte{9, 0, 0, 0, 1}, errProtocol},
		{"empty", []byte{jsonFrame, 0, 0, 0, 0}, errProtocol},
		{"oversize", binary.BigEndian.AppendUint32([]byte{jsonFrame}, maxSignal+1), errProtocol},
		{"malformed JSON", frame{jsonFrame, []byte("{")}.encode(), errProtocol},
		{"bad reset", jsonPacket(envelope{V: 1, SID: 1, Op: "reset", Code: "wrong"}).encode(), errProtocol},
		{"bad cancel", jsonPacket(envelope{V: 1, SID: 1, Op: "cancel", Code: "failed"}).encode(), errProtocol},
		{"after fin truncated", append(jsonPacket(envelope{V: 1, SID: 1, Op: "fin"}).encode(), closeFrame[:1]...), io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			w := newWire(ctx, stdio{bytes.NewReader(tc.input), io.Discard})
			if got := w.finish(ctx, false); !errors.Is(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTruncatedNestedSignalIsNotACleanShutdown(t *testing.T) {
	partial := data(1, []byte{jsonFrame, 0, 0}).encode()
	for _, test := range []struct {
		name string
		tail []byte
	}{
		{"eof", nil},
		{"fin", jsonPacket(envelope{V: 1, SID: 1, Op: "fin"}).encode()},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			session, err := openSession(ctx, openRequest{RequestID: sessionID, Method: "view", Resource: "synthetic"})
			must(t, err)
			w := newWire(ctx, stdio{bytes.NewReader(append(partial, test.tail...)), io.Discard})
			if err := w.stream(ctx, session, maxChunk); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
