package relay

import (
	"io"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

// bufSlab is a reference-counted pooled byte buffer backing uploaded tunnel
// payloads. It stays alive across scatter-gather splits (head tail vs drained
// batch), unacknowledged replay windows, and concurrent HTTP response writes
// until the last owner calls release.
type bufSlab struct {
	buf  []byte
	pool *sync.Pool
	refs atomic.Int32
}

type slabTier struct {
	size int
	pool sync.Pool
}

// uploadSlabTiers size pooled upload buffers by tier so interactive sessions
// sending small frames do not pin 1 MiB slabs while bulk transfers reuse full
// maxUploadBytes slabs without per-request heap churn.
var uploadSlabTiers = [...]slabTier{
	{size: 4 << 10},
	{size: 64 << 10},
	{size: 256 << 10},
	{size: int(maxUploadBytes)},
}

// getUploadSlab returns a slab with len(buf) >= n and refs == 1.
func getUploadSlab(n int) *bufSlab {
	if n <= 0 {
		return nil
	}
	for i := range uploadSlabTiers {
		t := &uploadSlabTiers[i]
		if n <= t.size {
			if v := t.pool.Get(); v != nil {
				s := v.(*bufSlab)
				s.refs.Store(1)
				return s
			}
			s := &bufSlab{
				buf:  make([]byte, t.size),
				pool: &t.pool,
			}
			s.refs.Store(1)
			return s
		}
	}
	s := &bufSlab{buf: make([]byte, n)}
	s.refs.Store(1)
	return s
}

func (s *bufSlab) retain() {
	if s == nil {
		return
	}
	if s.refs.Add(1) <= 1 {
		panic("relay: bufSlab retained after release")
	}
}

func (s *bufSlab) release() {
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

// dataChunk pairs a read-only byte slice with the optional pooled slab backing
// it. slab is nil for unpooled slices (chunked uploads or in-process pushes).
type dataChunk struct {
	data []byte
	slab *bufSlab
}

func (c *dataChunk) release() {
	if c.slab != nil {
		c.slab.release()
		c.slab = nil
	}
	c.data = nil
}

// chunkBatch is an immutable scatter-gather list of chunks drained in one turn.
// Up to 4 chunks live inline (matching a 4 MiB windowed drain of 1 MiB upload
// slabs) with zero heap allocation; extra holds any overflow beyond 4 chunks.
// Once constructed, elements of extra must never be mutated so shallow copies
// (assigned window entry + active HTTP response write) can safely retain and
// release their own slab references concurrently.
type chunkBatch struct {
	inline [4]dataChunk
	n      int
	extra  []dataChunk
	total  int
}

func (b *chunkBatch) count() int {
	return b.n + len(b.extra)
}

func (b *chunkBatch) at(i int) dataChunk {
	if i < b.n {
		return b.inline[i]
	}
	return b.extra[i-b.n]
}

func (b *chunkBatch) firstData() []byte {
	if b.n == 0 {
		return nil
	}
	return b.inline[0].data
}

func (b *chunkBatch) add(c dataChunk) {
	if len(c.data) == 0 {
		c.release()
		return
	}
	if b.n < len(b.inline) {
		b.inline[b.n] = c
		b.n++
	} else {
		b.extra = append(b.extra, c)
	}
	b.total += len(c.data)
}

func (b *chunkBatch) retainAll() {
	for i := 0; i < b.n; i++ {
		b.inline[i].slab.retain()
	}
	for i := range b.extra {
		b.extra[i].slab.retain()
	}
}

// releaseAll drops this batch handle's reference to every slab without mutating
// the shared extra backing array.
func (b *chunkBatch) releaseAll() {
	if b.total == 0 {
		return
	}
	for i := 0; i < b.n; i++ {
		b.inline[i].slab.release()
		b.inline[i] = dataChunk{}
	}
	for i := range b.extra {
		b.extra[i].slab.release()
	}
	b.n = 0
	b.extra = nil
	b.total = 0
}

func (b *chunkBatch) writeTo(w io.Writer) {
	for i := 0; i < b.n; i++ {
		if _, err := w.Write(b.inline[i].data); err != nil {
			return
		}
	}
	for i := range b.extra {
		if _, err := w.Write(b.extra[i].data); err != nil {
			return
		}
	}
}

// flatten materializes the batch into a standalone []byte with cap <= total
// and releases all slab references held by b. Used only by compatibility
// wrappers for callers that expect a plain []byte rather than a chunkBatch.
func (b *chunkBatch) flatten() []byte {
	if b.total == 0 {
		return nil
	}
	if b.n == 1 && len(b.extra) == 0 && b.inline[0].slab == nil {
		out := b.inline[0].data
		if cap(out) > len(out) {
			out = out[:len(out):len(out)]
		}
		b.inline[0] = dataChunk{}
		b.n = 0
		b.total = 0
		return out
	}
	out := make([]byte, b.total)
	off := 0
	for i := 0; i < b.n; i++ {
		off += copy(out[off:], b.inline[i].data)
	}
	for i := range b.extra {
		off += copy(out[off:], b.extra[i].data)
	}
	b.releaseAll()
	return out
}

func needsQueryUnescape(s string) bool {
	return strings.IndexByte(s, '%') >= 0 || strings.IndexByte(s, '+') >= 0
}

// queryParam returns the first valid value for key in rawQuery and whether key
// was present, matching url.ParseQuery / url.Values.Get + Has semantics while
// performing zero allocations on unescaped hot-path parameters.
func queryParam(rawQuery, key string) (string, bool) {
	for rawQuery != "" {
		var seg string
		if i := strings.IndexByte(rawQuery, '&'); i >= 0 {
			seg = rawQuery[:i]
			rawQuery = rawQuery[i+1:]
		} else {
			seg = rawQuery
			rawQuery = ""
		}
		if seg == "" || strings.IndexByte(seg, ';') >= 0 {
			continue
		}
		k, v := seg, ""
		if eq := strings.IndexByte(seg, '='); eq >= 0 {
			k = seg[:eq]
			v = seg[eq+1:]
		}
		if needsQueryUnescape(k) {
			uk, err := url.QueryUnescape(k)
			if err != nil || uk != key {
				continue
			}
		} else if k != key {
			continue
		}
		if needsQueryUnescape(v) {
			uv, err := url.QueryUnescape(v)
			if err != nil {
				continue
			}
			return uv, true
		}
		return v, true
	}
	return "", false
}
