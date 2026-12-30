package main

import (
	"bytes"
	"os/exec"
	"testing"

	"github.com/pion/rtcp"
)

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
		cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-loglevel", "error", "-xerror", "-f", "h264", "-i", "pipe:0", "-frames:v", "3", "-pix_fmt", "gray", "-c:v", "pgm", "-f", "image2pipe", "pipe:1")
		cmd.Stdin = bytes.NewReader(stream)
		pixels, err := cmd.Output()
		must(t, err)
		const size = 640 * 400
		var frames [3][]byte
		for i := range frames {
			body, ok := bytes.CutPrefix(pixels, []byte("P5\n640 400\n255\n"))
			if !ok || len(body) < size {
				t.Fatal("unexpected decoded frame geometry")
			}
			frames[i], pixels = body[:size], body[size:]
		}
		if len(pixels) != 0 || bytes.Equal(frames[0], frames[1]) || bytes.Equal(frames[1], frames[2]) || bytes.Equal(frames[0], frames[2]) {
			t.Fatal("expected three distinct frames")
		}
	}
	t.Log("decoded 3 distinct 640x400 frames each from the initial IDR and a new PLI-forced IDR")
}
