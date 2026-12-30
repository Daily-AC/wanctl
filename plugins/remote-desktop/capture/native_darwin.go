//go:build darwin && cgo

package capture

/*
#cgo LDFLAGS: -framework Foundation -framework ScreenCaptureKit -framework CoreGraphics -framework VideoToolbox -framework CoreMedia -framework CoreVideo -framework CoreFoundation
#include "video_darwin.h"
*/
import "C"
import "unsafe"

func Preflight() error {
	switch C.screen_status() {
	case 1:
		return nil
	case 0:
		return ErrScreen
	default:
		return ErrUnsupported
	}
}

type VideoToolbox struct {
	enc  *C.Encoder
	size int
}

// NewVideoToolbox allocates only an encoder. Offscreen callers never
// enumerate, request access to, or read a display.
func NewVideoToolbox(width, height int) (*VideoToolbox, error) {
	if width < 2 || height < 2 || width > 1280 || height > 720 || width%2 != 0 || height%2 != 0 {
		return nil, ErrEncoder
	}
	enc := C.encoder_create(C.int(width), C.int(height))
	if enc == nil {
		return nil, ErrEncoder
	}
	return &VideoToolbox{enc, width * height * 4}, nil
}
func (v *VideoToolbox) Hardware() bool { return v.enc != nil && bool(C.encoder_hardware(v.enc)) }

func (v *VideoToolbox) Close() {
	if v.enc != nil {
		C.encoder_close(v.enc)
		v.enc = nil
	}
}
func (v *VideoToolbox) EncodeBGRA(pixels []byte, force bool) ([]byte, error) {
	if len(pixels) != v.size || v.enc == nil {
		return nil, ErrEncoder
	}
	return v.result(C.encode_bgra(v.enc, unsafe.Pointer(&pixels[0]), C.bool(force)))
}
func (v *VideoToolbox) result(ok C.bool) ([]byte, error) {
	if !ok {
		return nil, ErrEncoder
	}
	return C.GoBytes(C.output_bytes(v.enc), C.output_length(v.enc)), nil
}

func Native() (Source, error) {
	if err := Preflight(); err != nil {
		return nil, err
	}
	var w, h C.int
	screen := C.screen_open(&w, &h)
	if screen == nil {
		return nil, ErrUnavailable
	}
	enc, err := NewVideoToolbox(fit(int(w), int(h)))
	if err != nil {
		C.screen_close(screen)
		return nil, err
	}
	return &Video{Cleanup: func() { C.screen_close(screen); enc.Close() }, Encode: func(force bool) ([]byte, error) {
		if err := Preflight(); err != nil {
			return nil, err
		}
		return enc.result(C.screen_frame(screen, enc.enc, C.bool(force)))
	}}, nil
}
