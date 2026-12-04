package httpstream

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
)

// ChaosConfig controls deterministic fault probabilities for in-memory HTTP
// carrier simulation. Every probability is in [0, 1].
type ChaosConfig struct {
	Seed               uint64
	UpDropBeforeRelay  float64 // /h/up fails before hitting relay handler
	UpDropAfterRelay   float64 // /h/up reaches relay, then returns 503/EOF to caller (forces dedup retry)
	DownDropBefore     float64 // /h/down fails before hitting relay handler
	DownTruncateBody   float64 // /h/down 200 body truncated mid-stream (reproduces issue #57)
	UpReorderChance    float64 // yields/staggers /h/up so concurrent writes arrive out of order
	MaxConsecutiveFail int     // caps consecutive injected failures per path to preserve liveness
}

// ChaosStats records how many faults were actually injected during a simulation
// run, preventing vacuous "green with zero faults" tests.
type ChaosStats struct {
	Requests          int64
	UpDroppedBefore   int64
	UpDroppedAfter    int64
	DownDroppedBefore int64
	DownTruncated     int64
	UpReordered       int64
}

// ChaosTransport is an in-memory http.RoundTripper that invokes handler
// directly (no TCP sockets) while injecting deterministic seeded faults.
type ChaosTransport struct {
	handler http.Handler
	cfg     ChaosConfig

	mu         sync.Mutex
	rng        *rand.Rand
	consecUp   int
	consecDown int
	closed     atomic.Bool
	stats      ChaosStats
	onInject   func() // optional hook (e.g. to nudge SimClock)
}

// NewChaosTransport creates a seeded deterministic fault-injecting transport
// driving handler directly in memory.
func NewChaosTransport(handler http.Handler, cfg ChaosConfig, onInject func()) *ChaosTransport {
	if cfg.MaxConsecutiveFail <= 0 {
		cfg.MaxConsecutiveFail = 2
	}
	return &ChaosTransport{
		handler:  handler,
		cfg:      cfg,
		rng:      rand.New(rand.NewPCG(cfg.Seed, cfg.Seed^0x9e3779b97f4a7c15)),
		onInject: onInject,
	}
}

// Stats returns a snapshot of injected fault counters.
func (t *ChaosTransport) Stats() ChaosStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stats
}

func (t *ChaosTransport) roll(p float64) bool {
	if p <= 0 {
		return false
	}
	t.mu.Lock()
	v := t.rng.Float64()
	t.mu.Unlock()
	return v < p
}

// CloseIdleConnections implements the optional interface httpconn checks on failed lanes.
func (t *ChaosTransport) CloseIdleConnections() {}

func (t *ChaosTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.stats.Requests++
	t.mu.Unlock()

	path := req.URL.Path
	var bodyBytes []byte
	if req.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}

	if path == "/h/up" {
		if t.shouldFailUp(&t.stats.UpDroppedBefore, t.cfg.UpDropBeforeRelay) {
			if t.onInject != nil {
				t.onInject()
			}
			return nil, errors.New("chaos: upload connection reset before relay")
		}
		if t.roll(t.cfg.UpReorderChance) {
			t.mu.Lock()
			t.stats.UpReordered++
			t.mu.Unlock()
			// Yield scheduling so sibling upload lanes overtake this seq.
			if t.onInject != nil {
				t.onInject()
			}
		}
	}
	if path == "/h/down" {
		if t.shouldFailDown(&t.stats.DownDroppedBefore, t.cfg.DownDropBefore) {
			if t.onInject != nil {
				t.onInject()
			}
			return nil, errors.New("chaos: down-poll connection reset before relay")
		}
	}

	// Execute against the real HTTP handler in memory.
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	cloned.ContentLength = int64(len(bodyBytes))
	cloned.RequestURI = req.URL.RequestURI()
	rec := httptest.NewRecorder()
	t.handler.ServeHTTP(rec, cloned)
	resp := rec.Result()
	resp.Request = req

	if path == "/h/up" && resp.StatusCode == http.StatusOK {
		if t.shouldFailUp(&t.stats.UpDroppedAfter, t.cfg.UpDropAfterRelay) {
			_ = resp.Body.Close()
			if t.onInject != nil {
				t.onInject()
			}
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Status:     "503 Service Unavailable",
				Header:     resp.Header.Clone(),
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Request:    req,
			}, nil
		}
		t.resetConsecUp()
	}

	if path == "/h/down" && resp.StatusCode == http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if len(payload) > 1 && t.shouldFailDown(&t.stats.DownTruncated, t.cfg.DownTruncateBody) {
			cut := len(payload) / 2
			if cut == 0 {
				cut = 1
			}
			resp.Body = &truncatedReader{prefix: payload[:cut]}
			if t.onInject != nil {
				t.onInject()
			}
			return resp, nil
		}
		t.resetConsecDown()
		resp.Body = io.NopCloser(bytes.NewReader(payload))
	}

	return resp, nil
}

func (t *ChaosTransport) shouldFailUp(counter *int64, p float64) bool {
	if p <= 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.consecUp >= t.cfg.MaxConsecutiveFail {
		t.consecUp = 0
		return false
	}
	if t.rng.Float64() < p {
		t.consecUp++
		*counter++
		return true
	}
	t.consecUp = 0
	return false
}

func (t *ChaosTransport) resetConsecUp() {
	t.mu.Lock()
	t.consecUp = 0
	t.mu.Unlock()
}

func (t *ChaosTransport) shouldFailDown(counter *int64, p float64) bool {
	if p <= 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.consecDown >= t.cfg.MaxConsecutiveFail {
		t.consecDown = 0
		return false
	}
	if t.rng.Float64() < p {
		t.consecDown++
		*counter++
		return true
	}
	t.consecDown = 0
	return false
}

func (t *ChaosTransport) resetConsecDown() {
	t.mu.Lock()
	t.consecDown = 0
	t.mu.Unlock()
}

type truncatedReader struct {
	prefix []byte
	offset int
}

func (r *truncatedReader) Read(p []byte) (int, error) {
	if r.offset < len(r.prefix) {
		n := copy(p, r.prefix[r.offset:])
		r.offset += n
		return n, nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (r *truncatedReader) Close() error { return nil }
