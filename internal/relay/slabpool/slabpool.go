// Package slabpool implements a reference-counted tiered byte-buffer pool and
// inline scatter-gather batch for zero-allocation HTTP tunnel forwarding.
package slabpool

import (
	"io"
	"sync"
	"sync/atomic"
)

// Slab is a reference-counted pooled byte buffer backing uploaded tunnel
// payloads. It stays alive across scatter-gather splits, unacknowledged replay
// windows, and concurrent HTTP response writes until the last owner releases it.
type Slab struct {
	Buf  []byte
	pool *sync.Pool
	refs atomic.Int32
}

type tier struct {
	size int
	pool sync.Pool
}

// Pool selects the smallest tier >= n so small interactive frames do not pin
// full upload slabs while bulk transfers reuse pooled buffers without heap churn.
type Pool struct {
	tiers []tier
}

// NewPool constructs a tiered slab pool with ascending buffer sizes.
func NewPool(sizes ...int) *Pool {
	tiers := make([]tier, len(sizes))
	for i, sz := range sizes {
		tiers[i].size = sz
	}
	return &Pool{tiers: tiers}
}

// Get returns a Slab with len(Buf) >= n and refs == 1, or nil when n <= 0.
func (p *Pool) Get(n int) *Slab {
	if n <= 0 {
		return nil
	}
	for i := range p.tiers {
		t := &p.tiers[i]
		if n <= t.size {
			if v := t.pool.Get(); v != nil {
				s := v.(*Slab)
				s.refs.Store(1)
				return s
			}
			s := &Slab{
				Buf:  make([]byte, t.size),
				pool: &t.pool,
			}
			s.refs.Store(1)
			return s
		}
	}
	s := &Slab{Buf: make([]byte, n)}
	s.refs.Store(1)
	return s
}

// Retain increments the reference count of s (no-op on nil).
func (s *Slab) Retain() {
	if s == nil {
		return
	}
	if s.refs.Add(1) <= 1 {
		panic("relay: bufSlab retained after release")
	}
}

// Release decrements the reference count of s and returns it to its pool at zero.
func (s *Slab) Release() {
	if s == nil {
		return
	}
	rem := s.refs.Add(-1)
	if rem < 0 {
		panic("relay: bufSlab double release")
	}
	if rem == 0 && s.pool != nil {
		s.pool.Put(s)
	}
}

// Chunk pairs a read-only byte slice with the optional pooled Slab backing it.
// Slab is nil for unpooled slices (chunked uploads or in-process pushes).
type Chunk struct {
	Data []byte
	Slab *Slab
}

// Release drops the chunk's slab reference and clears Data.
func (c *Chunk) Release() {
	if c.Slab != nil {
		c.Slab.Release()
		c.Slab = nil
	}
	c.Data = nil
}

// Batch is an immutable scatter-gather list of chunks drained in one turn.
// Up to 4 chunks live inline with zero heap allocation; extra holds overflow.
// Once constructed, elements of extra must never be mutated so shallow copies
// can safely retain and release their own slab references concurrently.
type Batch struct {
	inline [4]Chunk
	n      int
	extra  []Chunk
	Total  int
}

// Count returns the number of chunks in b.
func (b *Batch) Count() int { return b.n + len(b.extra) }

// At returns the i-th chunk in b.
func (b *Batch) At(i int) Chunk {
	if i < b.n {
		return b.inline[i]
	}
	return b.extra[i-b.n]
}

// FirstData returns the byte slice of the first chunk, or nil when empty.
func (b *Batch) FirstData() []byte {
	if b.n == 0 {
		return nil
	}
	return b.inline[0].Data
}

// Add appends c to b (releasing empty chunks immediately).
func (b *Batch) Add(c Chunk) {
	if len(c.Data) == 0 {
		c.Release()
		return
	}
	if b.n < len(b.inline) {
		b.inline[b.n] = c
		b.n++
	} else {
		b.extra = append(b.extra, c)
	}
	b.Total += len(c.Data)
}

// RetainAll increments the reference count of every slab in b.
func (b *Batch) RetainAll() {
	for i := 0; i < b.n; i++ {
		b.inline[i].Slab.Retain()
	}
	for i := range b.extra {
		b.extra[i].Slab.Retain()
	}
}

// ReleaseAll drops this batch handle's reference to every slab without mutating
// the shared extra backing array.
func (b *Batch) ReleaseAll() {
	if b.Total == 0 {
		return
	}
	for i := 0; i < b.n; i++ {
		b.inline[i].Slab.Release()
		b.inline[i] = Chunk{}
	}
	for i := range b.extra {
		b.extra[i].Slab.Release()
	}
	b.n = 0
	b.extra = nil
	b.Total = 0
}

// WriteTo implements io.WriterTo, writing every chunk sequentially to w.
func (b *Batch) WriteTo(w io.Writer) (int64, error) {
	var written int64
	for i := 0; i < b.n; i++ {
		n, err := w.Write(b.inline[i].Data)
		written += int64(n)
		if err != nil {
			return written, err
		}
	}
	for i := range b.extra {
		n, err := w.Write(b.extra[i].Data)
		written += int64(n)
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// Flatten materializes b into a standalone []byte with cap <= Total and
// releases all slab references held by b.
func (b *Batch) Flatten() []byte {
	if b.Total == 0 {
		return nil
	}
	if b.n == 1 && len(b.extra) == 0 && b.inline[0].Slab == nil {
		out := b.inline[0].Data
		if cap(out) > len(out) {
			out = out[:len(out):len(out)]
		}
		b.inline[0] = Chunk{}
		b.n = 0
		b.Total = 0
		return out
	}
	out := make([]byte, b.Total)
	off := 0
	for i := 0; i < b.n; i++ {
		off += copy(out[off:], b.inline[i].Data)
	}
	for i := range b.extra {
		off += copy(out[off:], b.extra[i].Data)
	}
	b.ReleaseAll()
	return out
}
