// Package capture supplies encoded video samples, paced by their source.
// A host must explicitly request the synthetic resource.
package capture

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"io"
	"time"

	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
)

var ErrUnavailable = errors.New("capture_unavailable")

// Source.Next must return when ctx is cancelled. Native implementations
// must stop on lock, secure desktop, permission loss or session switch.
type Source interface {
	Next(ctx context.Context) (media.Sample, error)
	Close() error
}

//go:embed testdata/loop.ivf
var loop []byte

type Synthetic struct {
	reader   *ivfreader.IVFReader
	interval time.Duration
	due      time.Time
}

func (s *Synthetic) Next(ctx context.Context) (media.Sample, error) {
	if wait := time.Until(s.due); wait > 0 {
		select {
		case <-ctx.Done():
			return media.Sample{}, ctx.Err()
		case <-time.After(wait):
		}
	}
	if err := ctx.Err(); err != nil {
		return media.Sample{}, err
	}
	for {
		if s.reader == nil {
			r, h, err := ivfreader.NewWith(bytes.NewReader(loop))
			if err != nil || h.FourCC != "VP80" || h.NumFrames == 0 {
				return media.Sample{}, ErrUnavailable
			}
			s.reader = r
			s.interval = time.Second * time.Duration(h.TimebaseNumerator) / time.Duration(h.TimebaseDenominator)
		}
		frame, _, err := s.reader.ParseNextFrame()
		if err == io.EOF {
			s.reader = nil
			continue
		}
		if err != nil {
			return media.Sample{}, err
		}
		s.due = time.Now().Add(s.interval)
		return media.Sample{Data: frame, Duration: s.interval}, nil
	}
}

func (*Synthetic) Close() error { return nil }
