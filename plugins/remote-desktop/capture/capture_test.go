package capture

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestSyntheticLoopsAndCancels(t *testing.T) {
	s := &Synthetic{}
	first, err := s.Next(t.Context())
	if err != nil || len(first.Data) < 10 || first.Data[0]&1 != 0 || !bytes.Equal(first.Data[3:6], []byte{0x9d, 0x01, 0x2a}) {
		t.Fatal("missing VP8 keyframe")
	}
	for i := 1; i <= 32; i++ {
		s.due = s.due.Add(-first.Duration)
		next, err := s.Next(t.Context())
		if err != nil || bytes.Equal(next.Data, first.Data) != (i == 32) {
			t.Fatal("invalid synthetic loop", i)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("source continued after cancel")
	}
}

func TestPaddedDesktopAndParameterSets(t *testing.T) {
	if w, h := fit(3840, 2160); w != 1280 || h != 720 {
		t.Fatal(w, h)
	}
	raw := []byte{0, 0, 0, 0, 255, 255, 255, 255, 8, 9, 0, 0, 0, 0, 255, 255, 255, 255, 8, 9}
	if !bytes.Equal(nv12(raw, 10, 2, 2, 2, 2), []byte{16, 235, 16, 235, 128, 128}) {
		t.Fatal("row padding or range")
	}
	var p parameterSets
	if p.update([]byte{0, 0, 1, 5}).idr {
		t.Fatal("allowed IDR before parameter sets")
	}
	p.update([]byte{0, 0, 0, 1, 7, 42, 0, 0, 1, 8, 23})
	for range 2 {
		f := p.update([]byte{0, 0, 1, 5, 99})
		if !f.idr || !bytes.Equal(f.data, []byte{0, 0, 1, 7, 42, 0, 0, 1, 8, 23, 0, 0, 1, 5, 99}) {
			t.Fatal("missing Annex B headers")
		}
	}
}
