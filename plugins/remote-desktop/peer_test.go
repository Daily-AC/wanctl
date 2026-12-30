package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"
	"wanctl/plugins/remote-desktop/capture"
)

var sessionID = strings.Repeat("a", 32)

type viewer struct {
	h264    bool
	ssrc    atomic.Uint32
	pc      *webrtc.PeerConnection
	dc      *webrtc.DataChannel
	replies chan reply
	frames  chan []byte
	in      chan Signal
	out     chan Signal
	done    chan error
	cancel  context.CancelFunc
	applied atomic.Uint32
	arbiter *Arbiter
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func take[T any](t *testing.T, from <-chan T) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for loopback")
	}
	var zero T
	return zero
}

func connect(t *testing.T, mode Mode) *viewer { return connectSource(t, mode, nil) }
func connectSource(t *testing.T, mode Mode, source capture.H264Source) *viewer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	pc, err := loopbackAPI().NewPeerConnection(webrtc.Configuration{})
	must(t, err)
	v := &viewer{pc: pc, cancel: cancel, frames: make(chan []byte, 8), replies: make(chan reply, 64),
		in: make(chan Signal, 32), out: make(chan Signal, 32), done: make(chan error, 1)}
	t.Cleanup(func() { cancel(); pc.Close() })
	method, resource := "view", "synthetic"
	if mode != ViewOnly {
		method, resource = "control", "synthetic/"+string(mode)+"/17"
	}
	s, err := openSession(ctx, openRequest{RequestID: sessionID, Method: method, Resource: resource})
	must(t, err)
	if source != nil {
		s.source = source
		v.h264 = true
	}
	v.arbiter = s.control
	apply := s.apply
	s.apply = func(ctx context.Context, l *Lease, e Input) error {
		if err := apply(ctx, l, e); err != nil {
			return err
		}
		v.applied.Add(1)
		return nil
	}
	go func() { v.done <- s.run(ctx, v.in, v.out) }()
	v.negotiate(t, ctx, sessionID, func(s Signal) { v.in <- s }, func() Signal { return take(t, v.out) })
	return v
}

// The same real Pion receiver also exercises the production Rust viewer
// commands in the opt-in multi-process suite.
func (v *viewer) negotiate(t *testing.T, ctx context.Context, id string, send func(Signal), receive func() Signal) {
	t.Helper()
	pc := v.pc
	pc.OnTrack(func(track *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		codec := webrtc.MimeTypeVP8
		builder := samplebuilder.New(32, &codecs.VP8Packet{}, 90000)
		if v.h264 {
			codec = webrtc.MimeTypeH264
			builder = samplebuilder.New(128, &codecs.H264Packet{}, 90000)
			v.ssrc.Store(uint32(track.SSRC()))
		}
		if track.Codec().MimeType != codec || r.Transport().State() != webrtc.DTLSTransportStateConnected ||
			len(r.Transport().GetRemoteCertificate()) == 0 {
			return
		}
		for {
			p, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			builder.Push(p)
			for frame := builder.Pop(); frame != nil; frame = builder.Pop() {
				select {
				case v.frames <- frame.Data:
				default:
				}
			}
		}
	})
	_, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	must(t, err)
	protocol := inputProtocol
	dc, err := pc.CreateDataChannel("input", &webrtc.DataChannelInit{Protocol: &protocol})
	must(t, err)
	v.dc = dc
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		var r reply
		if m.IsString && json.Unmarshal(m.Data, &r) == nil {
			select {
			case v.replies <- r:
			case <-ctx.Done():
			}
		}
	})
	ice := make(chan *webrtc.ICECandidate, 16)
	pc.OnICECandidate(func(c *webrtc.ICECandidate) { ice <- c })
	offer, err := pc.CreateOffer(nil)
	must(t, err)
	must(t, pc.SetLocalDescription(offer))
	send(Signal{Session: id, Generation: 1, Op: "offer", SDP: offer.SDP})
	answer := receive()
	if !answer.valid(id) || answer.Op != "answer" {
		t.Fatal("answer missing")
	}
	must(t, pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP}))
	var sent, received int
	for {
		c := take(t, ice)
		if c == nil {
			break
		}
		send(Signal{Session: id, Generation: 1, Op: "trickle-ice", Candidate: c.ToJSON().Candidate})
		sent++
	}
	send(Signal{Session: id, Generation: 1, Op: "end"})
	for {
		s := receive()
		if !s.valid(id) {
			t.Fatal("unbound ICE")
		}
		if s.Op == "end" {
			break
		}
		if s.Op != "trickle-ice" {
			t.Fatal("unexpected signal")
		}
		must(t, pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: s.Candidate, SDPMid: &s.Mid, SDPMLineIndex: &s.Line}))
		received++
	}
	must(t, pc.AddICECandidate(webrtc.ICECandidateInit{}))
	if sent == 0 || received == 0 {
		t.Fatal("no trickled candidates")
	}
}

func (v *viewer) wait(t *testing.T, kind string) reply {
	t.Helper()
	for {
		select {
		case r := <-v.replies:
			if r.Type == kind {
				return r
			}
		case err := <-v.done:
			t.Fatal("early disconnect", err)
		case <-time.After(4 * time.Second):
			t.Fatal("missing data channel response", kind)
		}
	}
}

func (v *viewer) state(t *testing.T, mode Mode) reply {
	t.Helper()
	for {
		r := v.wait(t, "state")
		if r.Mode == mode && (mode == ViewOnly || r.Ready) {
			return r
		}
	}
}

func (v *viewer) send(t *testing.T, in Input, kind string) reply {
	t.Helper()
	b, err := json.Marshal(in)
	must(t, err)
	must(t, v.dc.SendText(string(b)))
	r := v.wait(t, kind)
	if kind != "state" && r.Seq != in.Seq {
		t.Fatal("wrong acknowledgement")
	}
	return r
}

func TestWebRTCLoopback(t *testing.T) {
	v := connect(t, Human)
	active := v.state(t, Human)
	if active.Epoch != 17 {
		t.Fatal("host epoch was not retained")
	}
	if !reliable(v.dc) || v.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
		t.Fatal("unreliable or disconnected channel")
	}
	pair, err := v.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	must(t, err)
	if pair == nil || !net.ParseIP(pair.Local.Address).IsLoopback() || !net.ParseIP(pair.Remote.Address).IsLoopback() {
		t.Fatal("ICE selected a non-loopback address")
	}
	// Depacketize decrypted RTP and compare complete VP8 access units,
	// including the key frame, against our independent source.
	source := &capture.Synthetic{}
	for i := 0; i < 3; i++ {
		frame := take(t, v.frames)
		expected, err := source.Next(t.Context())
		must(t, err)
		if !bytes.Equal(frame, expected.Data) {
			t.Fatalf("frame %d mismatch", i)
		}
	}
	t.Log("ICE loopback, DTLS certificate, three intact VP8 frames over SRTP, reliable ordered SCTP")
	event := Input{Type: "keydown", Code: "KeyK", Epoch: active.Epoch, Seq: 1}
	v.send(t, event, "ack")
	v.send(t, event, "rejected")
	event.Seq = 2
	event.Epoch--
	v.send(t, event, "rejected")
	event.Epoch++
	event.Seq = 3
	v.send(t, event, "rejected")
	event.Seq = 2
	v.send(t, event, "ack")
	// Escape is effective even with a stale sequence and epoch.
	v.send(t, Input{Type: "keydown", Code: "Escape"}, "state")
	event.Seq = 3
	v.send(t, event, "rejected")
	if v.applied.Load() != 2 || v.arbiter.status().Cause != Escape || v.arbiter.status().Epoch <= active.Epoch {
		t.Fatal("old input survived Escape")
	}
	v.in <- Signal{Op: "stop", Session: sessionID, Generation: 1}
	must(t, take(t, v.done))
}

func TestPhysicalInputAndDisconnect(t *testing.T) {
	v := connect(t, Human)
	r := v.state(t, Human)
	// Missing button used to act as a primary click. Keep the same
	// sequence number for the valid event that follows.
	v.send(t, Input{Type: "pointerdown", X: new(0.0), Y: new(0.0), Epoch: r.Epoch, Seq: 1}, "rejected")
	if v.applied.Load() != 0 {
		t.Fatal("incomplete pointer event reached the sink")
	}
	p := Input{Type: "pointerdown", X: new(0.5), Y: new(0.8), Button: new(0), Epoch: r.Epoch, Seq: 1}
	v.send(t, p, "ack")
	v.arbiter.Revoke(PhysicalInput)
	p.Seq++
	v.send(t, p, "rejected")
	if v.applied.Load() != 1 || v.arbiter.status().Cause != PhysicalInput {
		t.Fatal("physical input lost")
	}
	must(t, v.pc.Close())
	_ = take(t, v.done)
	if v.arbiter.status().Mode != ViewOnly {
		t.Fatal("disconnect restored control")
	}
}

func TestActiveHumanLossRequiresFreshConsent(t *testing.T) {
	for _, path := range []string{"signal", "peer", "channel", "grant"} {
		t.Run(path, func(t *testing.T) {
			v := connect(t, Human)
			current := v.state(t, Human)
			e := Input{Type: "keydown", Code: "KeyZ", Epoch: current.Epoch, Seq: 1}
			v.send(t, e, "ack")
			late := grant(t, v.arbiter, AI)
			switch path {
			case "signal":
				close(v.in)
			case "peer":
				must(t, v.pc.Close())
			case "channel":
				must(t, v.dc.Close())
			case "grant":
				v.cancel()
			}
			_ = take(t, v.done)
			state := v.arbiter.status()
			if state.Mode != ViewOnly || state.Ready || state.Epoch <= current.Epoch || v.applied.Load() != 1 {
				t.Fatal("writer survived disconnect")
			}
			if _, err := v.arbiter.TryAcquire(t.Context(), late); err == nil {
				t.Fatal("late AI grant resumed after disconnect")
			}
		})
	}
}

func TestInputOnlyOfferIsRejectedBeforeGrant(t *testing.T) {
	pc, err := loopbackAPI().NewPeerConnection(webrtc.Configuration{})
	must(t, err)
	defer pc.Close()
	protocol := inputProtocol
	_, err = pc.CreateDataChannel("input", &webrtc.DataChannelInit{Protocol: &protocol})
	must(t, err)
	offer, err := pc.CreateOffer(nil)
	must(t, err)
	if viewerOffer(offer, false) {
		t.Fatal("unobserved input-only session")
	}
}

func TestRequiredInputFields(t *testing.T) {
	for _, kind := range []string{"pointerdown", "pointermove", "pointerup", "keydown", "keyup"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			s, err := openSession(ctx, openRequest{RequestID: sessionID, Method: "control", Resource: "synthetic/human/17"})
			must(t, err)
			lease, err := s.control.TryAcquire(ctx, s.approved)
			must(t, err)
			s.control.observedFrame(lease)
			applied := 0
			s.apply = func(context.Context, *Lease, Input) error { applied++; return nil }
			fields := map[string]any{"type": kind, "epoch": lease.Epoch, "seq": 1}
			if strings.HasPrefix(kind, "pointer") {
				fields["x"], fields["y"], fields["button"] = 0, 0, 0
			} else {
				fields["code"] = "KeyA"
			}
			feed := func() string {
				raw, err := json.Marshal(fields)
				must(t, err)
				return s.input(lease, webrtc.DataChannelMessage{IsString: true, Data: raw}).Type
			}
			for name, v := range fields {
				delete(fields, name)
				if feed() != "rejected" || applied != 0 {
					t.Fatalf("accepted missing %s", name)
				}
				fields[name] = nil
				if feed() != "rejected" || applied != 0 {
					t.Fatalf("accepted null %s", name)
				}
				fields[name] = v
			}
			// Invalid messages must not consume sequence 1. Explicit zero is
			// a valid coordinate and a valid primary button.
			if feed() != "ack" || applied != 1 {
				t.Fatal("rejected complete event")
			}
		})
	}
}

func TestViewAndAIGrantsDoNotAuthorizeChannelInput(t *testing.T) {
	for _, mode := range []Mode{ViewOnly, AI} {
		t.Run(string(mode), func(t *testing.T) {
			v := connect(t, mode)
			s := v.state(t, mode)
			v.send(t, Input{Type: "pointermove", X: new(0.2), Y: new(0.3), Button: new(0), Epoch: s.Epoch, Seq: 1}, "rejected")
			must(t, v.dc.SendText(`{"type":"takeover","mode":"human","approved":true}`))
			v.wait(t, "rejected")
			if v.applied.Load() != 0 || v.arbiter.status().Mode != mode {
				t.Fatal("viewer elevated through channel")
			}
			close(v.in)
			_ = take(t, v.done)
			if v.arbiter.status().Mode != ViewOnly || v.arbiter.status().Ready {
				t.Fatal("orphaned writer")
			}
			if _, err := v.arbiter.TryAcquire(t.Context(), nil); err == nil {
				t.Fatal("implicit resume")
			}
		})
	}
}

func TestRejectUnreliableInputChannels(t *testing.T) {
	pc, err := loopbackAPI().NewPeerConnection(webrtc.Configuration{})
	must(t, err)
	defer pc.Close()
	no, proto, zero := false, inputProtocol, uint16(0)
	for _, init := range []*webrtc.DataChannelInit{{Protocol: &proto, Ordered: &no}, {Protocol: &proto, MaxRetransmits: &zero}, {Protocol: &proto, MaxPacketLifeTime: &zero}, {}} {
		dc, err := pc.CreateDataChannel("input", init)
		must(t, err)
		if reliable(dc) {
			t.Fatal("bad channel accepted")
		}
	}
}
