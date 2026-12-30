//go:build desktop_offscreen && darwin && cgo

package main

import (
	"time"

	"wanctl/plugins/remote-desktop/capture"
	"wanctl/plugins/remote-desktop/input"
)

// Only the separately built and signed L3 fixture has this backend.
// No runtime switch can select a real display or an OS event source.
var failMonitor string

func platformBackend() backend {
	return backend{func() error { return nil }, offscreen, func(m *input.Monitor) (input.Injector, func(), error) {
		if failMonitor == "1" {
			return nil, nil, input.ErrMonitor
		}
		m.Armed()
		return &mockOS{monitor: m}, func() {}, nil
	}}
}

type mockOS struct{ monitor *input.Monitor }

func (o *mockOS) Post(e input.Event, tag uint64) error {
	o.monitor.Observe(input.Press, tag, 0, 0)
	if e.Type == "keydown" && e.Code == "KeyB" {
		time.AfterFunc(30*time.Millisecond, func() { o.monitor.Observe(input.Motion, 0, 12, 0) })
	}
	return nil
}

func offscreen() (capture.Source, error) {
	enc, err := capture.NewVideoToolbox(640, 400)
	if err != nil {
		return nil, err
	}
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
	return source, nil
}
