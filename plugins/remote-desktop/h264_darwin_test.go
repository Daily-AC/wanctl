//go:build darwin && cgo

package main

import (
	"bytes"
	"os/exec"
	"testing"

	"github.com/pion/rtcp"
	"wanctl/plugins/remote-desktop/capture"
)

func TestVideoToolboxLoopback(t *testing.T) {
	enc, err := capture.NewVideoToolbox(640, 400)
	must(t, err)
	pixels := make([]byte, 640*400*4)
	var n byte
	source := &capture.Video{Cleanup: enc.Close, Encode: func(force bool) ([]byte, error) {
		n++
		for i := 0; i < len(pixels); i += 4 {
			pixels[i] = byte(i / 4)
			pixels[i+1] = n * 19
			pixels[i+2] = byte(i / 2560)
			pixels[i+3] = 255
		}
		return enc.EncodeBGRA(pixels, force)
	}}
	v := connectSource(t, ViewOnly, source)
	decodeH264(t, v)
}

func idr(data []byte) bool {
	var sps, pps bool
	for _, n := range bytes.Split(data, []byte{0, 0, 1}) {
		if len(n) == 0 {
			continue
		}
		switch n[0] & 31 {
		case 7:
			sps = true
		case 8:
			pps = true
		case 5:
			return sps && pps
		}
	}
	return false
}

func decodeH264(t *testing.T, v *viewer) {
	t.Helper()
	first := take(t, v.frames)
	if !idr(first) {
		t.Fatal("initial IDR missing SPS/PPS")
	}
	data := append(first, take(t, v.frames)...)
	data = append(data, take(t, v.frames)...)
	must(t, v.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: v.ssrc.Load()}}))
	var recovery []byte
	for range 12 {
		frame := take(t, v.frames)
		if idr(frame) {
			recovery = frame
			break
		}
	}
	if recovery == nil {
		t.Fatal("PLI did not force a fresh IDR")
	}
	for _, stream := range [][]byte{data, append(append(recovery, take(t, v.frames)...), take(t, v.frames)...)} {
		cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-xerror", "-f", "h264", "-i", "pipe:0", "-frames:v", "3", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
		cmd.Stdin = bytes.NewReader(stream)
		pixels, err := cmd.Output()
		must(t, err)
		const size = 640 * 400
		if len(pixels) != 3*size || bytes.Equal(pixels[:size], pixels[size:2*size]) || bytes.Equal(pixels[size:2*size], pixels[2*size:]) || bytes.Equal(pixels[:size], pixels[2*size:]) {
			t.Fatal("expected three distinct decoded frames", len(pixels))
		}
	}
	t.Log("decoded 3 distinct 640x400 frames each from the initial IDR and a new PLI-forced IDR")
}
