package slabpool

import (
	"bytes"
	"testing"
)

func TestPoolTiersAndRefcount(t *testing.T) {
	p := NewPool(16, 64)
	if p.Get(0) != nil {
		t.Fatal("Get(0) must return nil")
	}
	s := p.Get(10)
	if len(s.Buf) != 16 {
		t.Fatalf("tier len = %d, want 16", len(s.Buf))
	}
	s.Retain()
	s.Release()
	s.Release()

	big := p.Get(100)
	if len(big.Buf) != 100 || big.pool != nil {
		t.Fatalf("oversized slab = len %d pool=%v", len(big.Buf), big.pool)
	}
	big.Release()

	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on double release")
		}
	}()
	big.Release()
}

func TestSlabRetainAfterReleasePanics(t *testing.T) {
	s := NewPool(8).Get(10) // unpooled so pool reuse cannot mask refs==0
	s.Release()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on retain after release")
		}
	}()
	s.Retain()
}

func TestBatchInlineOverflowWriteAndFlatten(t *testing.T) {
	p := NewPool(16)
	var b Batch
	empty := p.Get(4)
	b.Add(Chunk{Data: empty.Buf[:0], Slab: empty}) // immediately released
	for i := range 6 {
		s := p.Get(4)
		copy(s.Buf, []byte{byte('a' + i), byte('A' + i)})
		b.Add(Chunk{Data: s.Buf[:2], Slab: s})
	}
	if b.Count() != 6 || b.Total != 12 || string(b.FirstData()) != "aA" || string(b.At(5).Data) != "fF" {
		t.Fatalf("unexpected batch state: count=%d total=%d first=%q last=%q", b.Count(), b.Total, b.FirstData(), b.At(5).Data)
	}
	clone := b
	clone.RetainAll()
	var buf bytes.Buffer
	clone.WriteTo(&buf)
	if buf.String() != "aAbBcCdDeEfF" {
		t.Fatalf("WriteTo = %q", buf.String())
	}
	clone.ReleaseAll()
	flat := b.Flatten()
	if string(flat) != "aAbBcCdDeEfF" || b.Total != 0 {
		t.Fatalf("Flatten = %q total=%d", flat, b.Total)
	}

	raw := make([]byte, 3, 10)
	copy(raw, "xyz")
	b.Add(Chunk{Data: raw})
	out := b.Flatten()
	if string(out) != "xyz" || cap(out) != 3 {
		t.Fatalf("unpooled single Flatten = %q cap=%d", out, cap(out))
	}
}
