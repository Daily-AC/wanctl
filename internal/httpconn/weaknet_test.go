package httpconn

import (
	"crypto/sha256"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/metrics"
)

type weakNetTransport struct {
	base            http.RoundTripper
	laneID          int
	rtt             time.Duration
	dropRate        float64
	truncRate       float64
	stallMu         *sync.Mutex
	stallWants      map[uint64]bool
	stalledOnce     map[uint64]bool
	dropOnceWants   map[uint64]bool
	droppedOnce     map[uint64]bool
	rng             *rand.Rand
	mu              sync.Mutex
	consecFail      int
	maxConsecFail   int
	closedIdleCount atomic.Int64
}

func (w *weakNetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Simulate half-RTT uplink latency.
	if w.rtt > 0 {
		t := time.NewTimer(w.rtt / 2)
		select {
		case <-t.C:
		case <-req.Context().Done():
			t.Stop()
			return nil, req.Context().Err()
		}
	}

	if req.URL.Path == "/h/up" || req.URL.Path == "/h/down" {
		var forceDrop bool
		if req.URL.Path == "/h/down" && w.stallMu != nil && len(w.dropOnceWants) > 0 {
			want, _ := strconv.ParseUint(req.URL.Query().Get(DownWantParam), 10, 64)
			if w.dropOnceWants[want] {
				w.stallMu.Lock()
				if !w.droppedOnce[want] {
					w.droppedOnce[want] = true
					forceDrop = true
				}
				w.stallMu.Unlock()
			}
		}
		w.mu.Lock()
		drop := forceDrop || (w.consecFail < w.maxConsecFail && w.rng.Float64() < w.dropRate)
		if drop {
			w.consecFail++
		}
		w.mu.Unlock()
		if drop {
			return nil, errors.New("weaknet: simulated packet loss")
		}
	}

	resp, err := w.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	if req.URL.Path == "/h/down" {
		want, _ := strconv.ParseUint(req.URL.Query().Get(DownWantParam), 10, 64)
		var shouldStall bool
		if w.stallMu != nil {
			w.stallMu.Lock()
			shouldStall = want != 0 && w.stallWants[want] && !w.stalledOnce[want]
			if shouldStall {
				w.stalledOnce[want] = true
			}
			w.stallMu.Unlock()
		}
		if shouldStall {
			// Simulate a 30s stalled downlink / body stream after relay assignment
			// until cancelled by the hedge coordinator or request timeout.
			resp.Body.Close()
			t := time.NewTimer(30 * time.Second)
			defer t.Stop()
			select {
			case <-t.C:
				return nil, errors.New("weaknet: stalled lane timeout")
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
	}

	// Simulate half-RTT downlink latency.
	if w.rtt > 0 {
		t := time.NewTimer(w.rtt / 2)
		select {
		case <-t.C:
		case <-req.Context().Done():
			t.Stop()
			resp.Body.Close()
			return nil, req.Context().Err()
		}
	}

	if req.URL.Path == "/h/down" && resp.StatusCode == http.StatusOK && resp.ContentLength > 2048 {
		w.mu.Lock()
		trunc := w.consecFail < w.maxConsecFail && w.rng.Float64() < w.truncRate
		if trunc {
			w.consecFail++
		} else {
			w.consecFail = 0
		}
		w.mu.Unlock()
		if trunc {
			resp.Body = &cutBody{inner: resp.Body, left: 1024}
			return resp, nil
		}
	} else {
		w.mu.Lock()
		w.consecFail = 0
		w.mu.Unlock()
	}
	return resp, nil
}

func (w *weakNetTransport) CloseIdleConnections() {
	w.closedIdleCount.Add(1)
	if tr, ok := w.base.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

func TestWeakNet8MiBDownloadWithLossRTTAndStalledLane(t *testing.T) {
	beforeSlabs := activeDownSlabs.Load()
	beforeGoroutines := runtime.NumGoroutine()

	const size = 8 << 20
	payload := make([]byte, size)
	rng := rand.New(rand.NewPCG(20261207, 0x9e3779b97f4a7c15))
	for i := range payload {
		payload[i] = byte(rng.Uint32())
	}
	wantDigest := sha256.Sum256(payload)

	srv := windowRelay(payload, func(_ uint64, _ []byte) {})
	defer srv.Close()

	baseTr := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
	}
	defer baseTr.CloseIdleConnections()

	nc, err := DialWith(t.Context(), srv.URL, "weaknet-8m", "client", "tok", &http.Client{Transport: baseTr, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	c := nc.(*conn)

	var stallMu sync.Mutex
	stallWants := map[uint64]bool{2: true, 5: true}
	stalledOnce := make(map[uint64]bool)
	dropOnceWants := map[uint64]bool{3: true}
	droppedOnce := make(map[uint64]bool)
	for i := range laneCount {
		laneTr := &weakNetTransport{
			base:          baseTr,
			laneID:        i,
			rtt:           60 * time.Millisecond,
			dropRate:      0.10, // 10% drop + 10% body truncation = ~19-20% packet loss
			truncRate:     0.10,
			stallMu:       &stallMu,
			stallWants:    stallWants,
			stalledOnce:   stalledOnce,
			dropOnceWants: dropOnceWants,
			droppedOnce:   droppedOnce,
			rng:           rand.New(rand.NewPCG(uint64(100+i), uint64(200+i))),
			maxConsecFail: 2,
		}
		c.laneClients[i] = &http.Client{Transport: laneTr, Timeout: 30 * time.Second}
	}

	MarkOrdered(nc)
	MarkWindow(nc)

	started := time.Now()
	got := make([]byte, size)
	if _, err := io.ReadFull(nc, got); err != nil {
		nc.Close()
		t.Fatalf("8 MiB weaknet download failed: %v", err)
	}
	elapsed := time.Since(started)

	if sha256.Sum256(got) != wantDigest {
		nc.Close()
		t.Fatal("8 MiB weaknet download SHA-256 mismatch")
	}

	stats := TakeTransferStats(nc)
	if err := nc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	baseTr.CloseIdleConnections()
	srv.CloseClientConnections()
	srv.Close()

	// Must complete well under the 30s stalled-lane baseline (target <= 12s even under race detector).
	if elapsed >= 15*time.Second {
		t.Fatalf("8 MiB weaknet download took %v (expected major speedup over 30s stall baseline)", elapsed)
	}
	if stats.HedgeSent == 0 || stats.HedgeWon == 0 {
		t.Fatalf("expected hedge_sent>0 and hedge_won>0, got sent=%d won=%d", stats.HedgeSent, stats.HedgeWon)
	}
	if stats.ChunkCount == 0 || stats.ChunkMin <= 0 || stats.ChunkMax > windowDownMaxCeiling {
		t.Fatalf("unexpected chunk stats: %+v", stats)
	}
	if stats.RetryCount == 0 || stats.LaneResets == 0 {
		t.Fatalf("expected retry_count>0 and lane_resets>0 under 20%% loss + stalled lane, got %+v", stats)
	}

	t.Logf("8 MiB weaknet (20%% loss, 60ms RTT, 2x 30s stalled lanes) finished in %v: chunks=%d min=%d max=%d p50=%dms p95=%dms max=%dms retries=%d hedge_sent=%d hedge_won=%d resets=%d",
		elapsed, stats.ChunkCount, stats.ChunkMin, stats.ChunkMax, stats.P50ChunkMS, stats.P95ChunkMS, stats.MaxChunkMS, stats.RetryCount, stats.HedgeSent, stats.HedgeWon, stats.LaneResets)

	if leaked := activeDownSlabs.Load() - beforeSlabs; leaked != 0 {
		t.Fatalf("leaked %d downSlabs after 8 MiB weaknet transfer", leaked)
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > beforeGoroutines+2 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
	}
	if diff := runtime.NumGoroutine() - beforeGoroutines; diff > 2 {
		t.Fatalf("goroutines grew by %d (before=%d, after=%d)", diff, beforeGoroutines, runtime.NumGoroutine())
	}
}

func TestWeakNetHighLossBidirectional4MiB(t *testing.T) {
	beforeSlabs := activeDownSlabs.Load()
	beforeGoroutines := runtime.NumGoroutine()

	const size = 4 << 20
	upPayload := make([]byte, size)
	downPayload := make([]byte, size)
	rng := rand.New(rand.NewPCG(998877, 112233))
	for i := range size {
		upPayload[i] = byte(rng.Uint32())
		downPayload[i] = byte(rng.Uint32())
	}

	var (
		mu       sync.Mutex
		uploaded = make(map[uint64][]byte)
	)
	srv := windowRelay(downPayload, func(seq uint64, body []byte) {
		mu.Lock()
		uploaded[seq] = body
		mu.Unlock()
	})
	defer srv.Close()

	baseTr := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
	}
	defer baseTr.CloseIdleConnections()

	nc, err := DialWith(t.Context(), srv.URL, "weaknet-bidir", "client", "tok", &http.Client{Transport: baseTr, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	c := nc.(*conn)
	var stallMu sync.Mutex
	stallWants := map[uint64]bool{3: true}
	stalledOnce := make(map[uint64]bool)
	for i := range laneCount {
		laneTr := &weakNetTransport{
			base:          baseTr,
			laneID:        i,
			rtt:           30 * time.Millisecond,
			dropRate:      0.12,
			truncRate:     0.12,
			stallMu:       &stallMu,
			stallWants:    stallWants,
			stalledOnce:   stalledOnce,
			rng:           rand.New(rand.NewPCG(uint64(500+i), uint64(600+i))),
			maxConsecFail: 2,
		}
		c.laneClients[i] = &http.Client{Transport: laneTr, Timeout: 30 * time.Second}
	}

	MarkOrdered(nc)
	MarkWindow(nc)

	if _, err := nc.Write(upPayload); err != nil {
		nc.Close()
		t.Fatalf("Write: %v", err)
	}
	gotDown := make([]byte, size)
	if _, err := io.ReadFull(nc, gotDown); err != nil {
		nc.Close()
		t.Fatalf("ReadFull: %v", err)
	}
	if sha256.Sum256(gotDown) != sha256.Sum256(downPayload) {
		nc.Close()
		t.Fatal("download SHA-256 mismatch")
	}

	downStats := SnapshotTransferStatsForDir(nc, metrics.DirDown)
	upStats := SnapshotTransferStatsForDir(nc, metrics.DirUp)
	if err := nc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	baseTr.CloseIdleConnections()
	srv.CloseClientConnections()
	srv.Close()

	mu.Lock()
	var gotUp []byte
	for seq := uint64(1); seq <= uint64(len(uploaded)); seq++ {
		gotUp = append(gotUp, uploaded[seq]...)
	}
	mu.Unlock()
	if sha256.Sum256(gotUp) != sha256.Sum256(upPayload) {
		t.Fatalf("upload SHA-256 mismatch: got %d bytes, want %d", len(gotUp), len(upPayload))
	}
	if downStats.ChunkCount == 0 || upStats.ChunkCount == 0 {
		t.Fatalf("expected non-zero chunks both ways: down=%+v up=%+v", downStats, upStats)
	}
	if leaked := activeDownSlabs.Load() - beforeSlabs; leaked != 0 {
		t.Fatalf("leaked %d downSlabs", leaked)
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > beforeGoroutines+2 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
	}
	if diff := runtime.NumGoroutine() - beforeGoroutines; diff > 2 {
		t.Fatalf("goroutines grew by %d (before=%d, after=%d)", diff, beforeGoroutines, runtime.NumGoroutine())
	}
}
