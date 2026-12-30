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
	if s, err := Native(); s != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatal("capture stub must fail closed")
	}
}
