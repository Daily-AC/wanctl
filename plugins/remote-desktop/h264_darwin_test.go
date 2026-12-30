//go:build darwin && cgo

package main

import (
	"testing"

	"wanctl/plugins/remote-desktop/capture"
)

func TestVideoToolboxLoopback(t *testing.T) {
	enc, err := capture.NewVideoToolbox(640, 400)
	must(t, err)
	t.Logf("VideoToolbox hardware acceleration: %t", enc.Hardware())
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
