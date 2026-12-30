package capture

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4/pkg/media"
)

var (
	ErrUnsupported = errors.New("display_capture_unsupported")
	ErrScreen      = errors.New("screen_recording_permission_required")
	ErrEncoder     = errors.New("h264_encoder_unavailable")
)

type H264Source interface {
	Source
	RequestKeyFrame()
}

// Video is paced at the point of capture. Never queue stale frames behind
// the encoder. A PLI during encoding is retained for the following frame.
type Video struct {
	Encode  func(force bool) ([]byte, error)
	Cleanup func()
	due     time.Time
	force   atomic.Bool
}

func (v *Video) RequestKeyFrame() { v.force.Store(true) }
func (v *Video) Close() error     { v.Cleanup(); return nil }
func (v *Video) Next(ctx context.Context) (media.Sample, error) {
	const interval = time.Second / 20
	if wait := time.Until(v.due); wait > 0 {
		select {
		case <-ctx.Done():
			return media.Sample{}, ctx.Err()
		case <-time.After(wait):
		}
	}
	if err := ctx.Err(); err != nil {
		return media.Sample{}, err
	}
	force := v.force.Swap(false) || v.due.IsZero()
	v.due = time.Now().Add(interval)
	b, err := v.Encode(force)
	if err != nil {
		return media.Sample{}, err
	}
	return media.Sample{Data: b, Duration: interval}, ctx.Err()
}

// Keep even chroma dimensions within the negotiated level 3.1 limit.
func fit(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	scale := math.Min(1, math.Min(1280/float64(w), 720/float64(h)))
	return int(float64(w)*scale) &^ 1, int(float64(h)*scale) &^ 1
}
