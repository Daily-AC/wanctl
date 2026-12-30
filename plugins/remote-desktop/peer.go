package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"wanctl/plugins/remote-desktop/capture"
	"wanctl/plugins/remote-desktop/input"
)

const (
	inputProtocol = "wanctl.input.v1"
	maxCandidates = 64
	maxSignal     = 64 << 10
)

var errProtocol = errors.New("invalid_desktop_frame")

// Signaling is bound to one accepted request, one nonce and one generation.
// ICE restart or a change of writer requires a new approved open.
type Signal struct {
	Op         string `json:"op"`
	Session    string `json:"session"`
	Generation uint32 `json:"generation"`
	SDP        string `json:"sdp,omitempty"`
	Candidate  string `json:"candidate,omitempty"`
	Mid        string `json:"sdpMid,omitempty"`
	Line       uint16 `json:"sdpMLineIndex,omitempty"`
}

func (s Signal) valid(id string) bool {
	if s.Session != id || s.Generation != 1 {
		return false
	}
	if s.Op == "trickle-ice" {
		return s.SDP == "" && len(s.Mid) <= 64 && len(s.Candidate) <= 4096 &&
			strings.HasPrefix(s.Candidate, "candidate:") && !strings.ContainsAny(s.Candidate+s.Mid, "\x00\r\n")
	}
	if s.Candidate != "" || s.Mid != "" || s.Line != 0 {
		return false
	}
	switch s.Op {
	case "offer", "answer":
		return len(s.SDP) > 0 && len(s.SDP) < maxSignal
	case "end", "stop":
		return s.SDP == ""
	}
	return false
}

// The synthetic device has no reason to send a single ICE check off host.
// Explicitly disable mDNS, STUN and TURN, and filter *both* directions.
func loopbackAPI() *webrtc.API {
	var settings webrtc.SettingEngine
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(net.IP.IsLoopback)
	settings.SetRemoteIPFilter(net.IP.IsLoopback)
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetICETimeouts(3*time.Second, 6*time.Second, time.Second)
	settings.LoggerFactory = &logging.DefaultLoggerFactory{Writer: io.Discard}
	return webrtc.NewAPI(webrtc.WithSettingEngine(settings))
}

type session struct {
	id           string
	control      *Arbiter
	approved     *Approval // nil on a view grant
	source       capture.Source
	apply        Apply
	api          *webrtc.API
	monitor      *input.Monitor
	display      *display
	inputStopped func(Cause, error) // local stdio only, never part of signaling
}

// An input-only offer or an inactive video section cannot provide the
// required post-grant observation. Limit a session to one receive-only
// video stream and the negotiated SCTP transport.
const h264FMTP = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"

func viewerOffer(offer webrtc.SessionDescription, h264 bool) bool {
	description, err := offer.Unmarshal()
	if err != nil || len(description.MediaDescriptions) != 2 {
		return false
	}
	var video, channel bool
	for _, m := range description.MediaDescriptions {
		switch m.MediaName.Media {
		case "video":
			if _, recv := m.Attribute("recvonly"); !recv || m.MediaName.Port.Value == 0 {
				return false
			}
			for _, pt := range m.MediaName.Formats {
				var codec, profile, packet bool
				for _, a := range m.Attributes {
					value, ok := strings.CutPrefix(strings.ToLower(a.Value), pt+" ")
					if !ok {
						continue
					}
					switch a.Key {
					case "rtpmap":
						codec = value == "vp8/90000" && !h264 || value == "h264/90000" && h264
					case "fmtp":
						for _, param := range strings.Split(value, ";") {
							switch strings.TrimSpace(param) {
							case "profile-level-id=42e01f":
								profile = true
							case "packetization-mode=1":
								packet = true
							}
						}
					}
				}
				if codec && (!h264 || profile && packet) {
					video = true
				}
			}
		case "application":
			_, channel = m.Attribute("sctp-port")
		}
	}
	return video && channel
}

type reply struct {
	Type string `json:"type"`
	Seq  uint64 `json:"seq,omitempty"`
	Status
}

func (e Input) valid() bool {
	if e.Epoch == 0 || e.Seq == 0 {
		return false
	}
	switch e.Type {
	case "keydown", "keyup":
		return e.Button == nil && e.X == nil && e.Y == nil && input.Allowed(e.Code)
	case "pointermove", "pointerdown", "pointerup":
		return e.Code == "" && e.X != nil && e.Y != nil && e.Button != nil &&
			*e.X >= 0 && *e.X <= 1 && *e.Y >= 0 && *e.Y <= 1 && *e.Button >= 0 && *e.Button <= 2
	}
	return false
}

func reliable(dc *webrtc.DataChannel) bool {
	return dc.Label() == "input" && dc.Protocol() == inputProtocol && dc.Ordered() &&
		dc.MaxPacketLifeTime() == nil && dc.MaxRetransmits() == nil
}

// One peer never impersonates OpenCU. Its only possible writer is the
// particular human lease issued for this open, even when an AI lease exists.
func (s *session) stopInput(reason Cause) {
	if s.monitor != nil && !s.monitor.Active() {
		reason = PhysicalInput
	}
	s.control.Revoke(reason)
	if s.inputStopped != nil {
		s.inputStopped(reason, s.control.join())
	}
}

func (s *session) input(l *Lease, msg webrtc.DataChannelMessage) reply {
	var e Input
	if !msg.IsString || len(msg.Data) > 1024 || strict(msg.Data, &e) != nil {
		return reply{Type: "rejected", Status: s.control.status()}
	}
	if e.Type == "stop" || e.Type == "keydown" && e.Code == "Escape" {
		s.stopInput(Escape)
		return reply{Type: "state", Status: s.control.status()}
	}
	kind := "rejected"
	if e.valid() && l != nil && l.binding == s.id && l.Mode == Human && s.apply != nil {
		if err := s.control.Dispatch(l, e, s.apply); err == nil {
			kind = "ack"
		} else if errors.Is(err, input.ErrDenied) {
			if !s.monitor.Active() {
				s.stopInput(PhysicalInput)
			} else {
				s.stopInput(Stopped)
			}
		}
	}
	return reply{Type: kind, Seq: e.Seq, Status: s.control.status()}
}

func (s *session) run(parent context.Context, in <-chan Signal, out chan<- Signal) (result error) {
	ctx, cancel := context.WithCancel(parent)
	defer s.source.Close()
	defer cancel()
	pc, err := s.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		s.control.Revoke(Disconnected)
		return err
	}
	var workers sync.WaitGroup
	defer func() { cancel(); pc.Close(); workers.Wait() }()
	defer func() {
		s.control.Revoke(Disconnected)
		if err := s.control.join(); err != nil {
			result = errors.Join(errCleanup, result, err)
		}
	}()
	if s.monitor != nil {
		workers.Go(func() {
			select {
			case <-s.monitor.Stopped():
				s.stopInput(PhysicalInput)
			case <-ctx.Done():
			}
		})
	}

	source, h264 := s.source.(capture.H264Source)
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
	if h264 {
		codec.MimeType = webrtc.MimeTypeH264
		codec.SDPFmtpLine = h264FMTP
	}
	track, err := webrtc.NewTrackLocalStaticSample(codec, "desktop", "wanctl")
	if err != nil {
		return err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		return err
	}
	if h264 {
		codec.RTCPFeedback = []webrtc.RTCPFeedback{{Type: "nack", Parameter: "pli"}, {Type: "nack"}}
		if err := pc.GetTransceivers()[0].SetCodecPreferences([]webrtc.RTPCodecParameters{{RTPCodecCapability: codec, PayloadType: 106}}); err != nil {
			return err
		}
	}
	// The sender's interceptor chain needs an active RTCP reader.
	workers.Go(func() {
		for {
			packets, _, err := sender.ReadRTCP()
			if err != nil {
				return
			}
			if h264 {
				for _, p := range packets {
					switch p.(type) {
					case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
						source.RequestKeyFrame()
					}
				}
			}
		}
	})

	candidates := make(chan Signal, maxCandidates+1)
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		signal := Signal{Op: "end", Session: s.id, Generation: 1}
		if c != nil {
			candidate := c.ToJSON()
			signal.Op, signal.Candidate = "trickle-ice", candidate.Candidate
			if candidate.SDPMid != nil {
				signal.Mid = *candidate.SDPMid
			}
			if candidate.SDPMLineIndex != nil {
				signal.Line = *candidate.SDPMLineIndex
			}
		}
		select {
		case candidates <- signal:
		default:
			cancel()
		}
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected:
			cancel()
		}
	})
	opened := make(chan *webrtc.DataChannel, 1)
	var attached atomic.Bool
	var lease atomic.Pointer[Lease]
	var sendMu sync.Mutex
	send := func(dc *webrtc.DataChannel, r reply) {
		data, err := json.Marshal(r)
		sendMu.Lock()
		defer sendMu.Unlock()
		if err != nil || dc.BufferedAmount() > 32<<10 || dc.SendText(string(data)) != nil {
			cancel()
		}
	}
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if !reliable(dc) || !attached.CompareAndSwap(false, true) {
			_ = dc.Close()
			return
		}
		dc.OnClose(cancel)
		dc.OnError(func(error) { cancel() })
		dc.OnMessage(func(m webrtc.DataChannelMessage) {
			if ctx.Err() == nil {
				send(dc, s.input(lease.Load(), m))
			}
		})
		dc.OnOpen(func() {
			select {
			case opened <- dc:
			case <-ctx.Done():
			}
		})
	})

	// Do not let ICE callbacks overtake the answer on the signaling stream.
	var first Signal
	select {
	case first = <-in:
	case <-ctx.Done():
		return ctx.Err()
	}
	if first.valid(s.id) && first.Op == "stop" {
		return nil
	}
	if !first.valid(s.id) || first.Op != "offer" {
		return errProtocol
	}
	offer := webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: first.SDP}
	if !viewerOffer(offer, h264) || pc.SetRemoteDescription(offer) != nil {
		return errProtocol
	}
	ans, err := pc.CreateAnswer(nil)
	if err != nil || pc.SetLocalDescription(ans) != nil {
		return errProtocol
	}
	select {
	case out <- Signal{Op: "answer", Session: s.id, Generation: 1, SDP: ans.SDP}:
	case <-ctx.Done():
		return ctx.Err()
	}

	var dc *webrtc.DataChannel
	var iceEnded bool
	count := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case signal, ok := <-in:
			if !ok {
				return io.EOF
			}
			if !signal.valid(s.id) {
				return errProtocol
			}
			switch signal.Op {
			case "stop":
				s.control.Revoke(Stopped)
				return nil
			case "trickle-ice", "end":
				if signal.Op == "trickle-ice" {
					count++
				}
				if iceEnded || count > maxCandidates {
					return errProtocol
				}
				iceEnded = signal.Op == "end"
				c := webrtc.ICECandidateInit{Candidate: signal.Candidate, SDPMid: &signal.Mid, SDPMLineIndex: &signal.Line}
				if err := pc.AddICECandidate(c); err != nil {
					return errProtocol
				}
			default:
				return errProtocol
			}
		case c := <-candidates:
			select {
			case out <- c:
			case <-ctx.Done():
				return ctx.Err()
			}
		case dc = <-opened:
			if s.approved != nil {
				if s.monitor != nil && !s.monitor.Active() {
					s.stopInput(PhysicalInput)
					return errStopped
				}
				l, err := s.control.TryAcquire(ctx, s.approved)
				if err != nil {
					return err
				}
				lease.Store(l)
			}
			send(dc, reply{Type: "state", Status: s.control.status()})
			workers.Go(func() {
				for ctx.Err() == nil {
					l := lease.Load()
					frame, err := s.source.Next(ctx)
					if err != nil || ctx.Err() != nil || track.WriteSample(frame) != nil {
						cancel()
						return
					}
					s.control.observedFrame(l)
				}
			})
		case <-s.control.changed:
			if dc != nil {
				send(dc, reply{Type: "state", Status: s.control.status()})
			}
		}
	}
}
