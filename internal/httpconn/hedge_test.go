package httpconn

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/httpstream"
	"wanctl/internal/metrics"
)

func TestLaneZeroDownMaxAppliesToBothClientAndAgent(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"client", "agent"} {
		for _, windowed := range []bool{true, false} {
			name := role + "_window=" + strconv.FormatBool(windowed)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var gotMax atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/h/down" {
						w.WriteHeader(http.StatusOK)
						return
					}
					m, _ := strconv.Atoi(r.URL.Query().Get(DownMaxParam))
					gotMax.CompareAndSwap(0, int64(m))
					w.Header().Set(DownAckCapabilityHeader, "1")
					if windowed {
						w.Header().Set(DownWindowCapabilityHeader, "4")
					}
					w.Header().Set(DownSeqHeader, "1")
					w.Header().Set("Content-Length", "4")
					_, _ = w.Write([]byte("pong"))
				}))
				defer srv.Close()

				nc, err := Dial(t.Context(), srv.URL, "s-"+name, role, "tok")
				if err != nil {
					t.Fatal(err)
				}
				defer nc.Close()
				if windowed {
					MarkWindow(nc)
				}
				buf := make([]byte, 4)
				if _, err := io.ReadFull(nc, buf); err != nil {
					t.Fatal(err)
				}
				want := int64(downMaxFloor)
				if windowed {
					want = int64(laneZeroDownMax)
				}
				if got := gotMax.Load(); got != want {
					t.Fatalf("role=%s windowed=%v initial down max = %d, want %d", role, windowed, got, want)
				}
			})
		}
	}
}

func TestWindowedDynamicChunkingAntiSpikeGrowthAndShrink(t *testing.T) {
	t.Parallel()
	nc, err := DialWithClock(t.Context(), "http://127.0.0.1", "s-dyn", "client", "tok", nil, httpstream.NewSimClock(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	c := nc.(*conn)

	// Before MarkWindow: legacy floor and 30s shrink threshold apply.
	if c.downMax != downMaxFloor {
		t.Fatalf("initial non-windowed downMax = %d, want %d", c.downMax, downMaxFloor)
	}

	MarkWindow(nc)
	if c.downMax != windowDownInitial {
		t.Fatalf("initial windowed downMax = %d, want %d", c.downMax, windowDownInitial)
	}

	// 1st fast full chunk: fastStreak=1, must NOT grow yet.
	c.adjustDownMax(c.downMax, c.downMax, 100*time.Millisecond, nil, false)
	if c.downMax != windowDownInitial {
		t.Fatalf("after 1 fast chunk downMax = %d, want %d", c.downMax, windowDownInitial)
	}

	// 2nd consecutive fast full chunk (<4s, 3-chunk median <2s): grows to 1 MiB.
	c.adjustDownMax(c.downMax, c.downMax, 150*time.Millisecond, nil, false)
	if c.downMax != 1<<20 {
		t.Fatalf("after 2 fast chunks downMax = %d, want %d", c.downMax, 1<<20)
	}

	// 2 more fast full chunks: grows to 2 MiB, then 4 MiB ceiling.
	c.adjustDownMax(1<<20, 1<<20, 200*time.Millisecond, nil, false)
	if c.downMax != 1<<20 {
		t.Fatalf("after 1 chunk at 1MiB downMax = %d, want %d", c.downMax, 1<<20)
	}
	c.adjustDownMax(1<<20, 1<<20, 200*time.Millisecond, nil, false)
	if c.downMax != 2<<20 {
		t.Fatalf("after 2 chunks at 1MiB downMax = %d, want %d", c.downMax, 2<<20)
	}
	c.adjustDownMax(2<<20, 2<<20, 300*time.Millisecond, nil, false)
	c.adjustDownMax(2<<20, 2<<20, 300*time.Millisecond, nil, false)
	if c.downMax != 4<<20 {
		t.Fatalf("after 2 chunks at 2MiB downMax = %d, want %d", c.downMax, 4<<20)
	}
	// Never exceeds 4 MiB in windowed mode.
	c.adjustDownMax(4<<20, 4<<20, 300*time.Millisecond, nil, false)
	c.adjustDownMax(4<<20, 4<<20, 300*time.Millisecond, nil, false)
	if c.downMax != 4<<20 {
		t.Fatalf("windowed ceiling exceeded: got %d, want %d", c.downMax, 4<<20)
	}

	// Immediate shrink on slow (> 6s) and fastStreak reset.
	c.adjustDownMax(4<<20, 4<<20, windowDownShrinkPast+time.Millisecond, nil, false)
	if c.downMax != 2<<20 || c.fastStreak != 0 {
		t.Fatalf("after slow chunk: downMax=%d fastStreak=%d, want (%d, 0)", c.downMax, c.fastStreak, 2<<20)
	}

	// Anti-spike: two 2500ms chunks (<4s each, recent 3-chunk window = [6s+, 2.5s, 2.5s] -> median 2.5s >= 2s) MUST NOT grow!
	c.adjustDownMax(2<<20, 2<<20, 2500*time.Millisecond, nil, false)
	c.adjustDownMax(2<<20, 2<<20, 2500*time.Millisecond, nil, false)
	if c.downMax != 2<<20 {
		t.Fatalf("anti-spike failed: grew to %d despite 3-chunk median >= 2s", c.downMax)
	}

	// Immediate shrink on hedged=true.
	c.adjustDownMax(2<<20, 2<<20, 100*time.Millisecond, nil, true)
	if c.downMax != 1<<20 {
		t.Fatalf("after hedged chunk downMax = %d, want %d", c.downMax, 1<<20)
	}

	// Immediate shrink on readErr != nil down to floor (256 KiB), never below floor.
	c.adjustDownMax(1<<20, 1<<20, 100*time.Millisecond, io.ErrUnexpectedEOF, false)
	if c.downMax != 512<<10 {
		t.Fatalf("after readErr downMax = %d, want %d", c.downMax, 512<<10)
	}
	c.adjustDownMax(512<<10, 512<<10, 100*time.Millisecond, io.ErrUnexpectedEOF, false)
	if c.downMax != windowDownMaxFloor {
		t.Fatalf("after second readErr downMax = %d, want floor %d", c.downMax, windowDownMaxFloor)
	}
	c.adjustDownMax(256<<10, 256<<10, 100*time.Millisecond, io.ErrUnexpectedEOF, false)
	if c.downMax != windowDownMaxFloor {
		t.Fatalf("shrunk below floor: got %d, want %d", c.downMax, windowDownMaxFloor)
	}
}

func TestHedgeTriggerThresholdsAndMedian(t *testing.T) {
	t.Run("laterArrived triggers at 1500ms floor and cancels stalled orig", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
		var (
			mu          sync.Mutex
			want2Calls  int
			origAborted atomic.Bool
			want2First  = make(chan struct{})
			want3Done   = make(chan struct{})
		)
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/h/close" {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
			}
			want := req.URL.Query().Get(DownWantParam)
			h := http.Header{}
			h.Set(DownAckCapabilityHeader, "1")
			h.Set(DownWindowCapabilityHeader, "4")
			if want == "" {
				h.Set(DownSeqHeader, "1")
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), laneZeroDownMax))), Request: req}, nil
			}
			if want == "2" {
				mu.Lock()
				want2Calls++
				call := want2Calls
				mu.Unlock()
				if call == 1 {
					close(want2First)
					<-req.Context().Done()
					origAborted.Store(true)
					return nil, req.Context().Err()
				}
				h.Set(DownSeqHeader, "2")
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("b"), 512<<10))), Request: req}, nil
			}
			if want == "3" {
				defer func() {
					select {
					case <-want3Done:
					default:
						close(want3Done)
					}
				}()
				h.Set(DownSeqHeader, "3")
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("c"), 100))), Request: req}, nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})

		nc, err := DialWithClock(t.Context(), "http://relay.sim", "s-hedge1", "client", "tok", &http.Client{Transport: tr}, clk)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		MarkWindow(nc)

		// Read chunk 1 -> starts batch want=2..5.
		if _, err := io.ReadFull(nc, make([]byte, laneZeroDownMax)); err != nil {
			t.Fatal(err)
		}
		<-want2First
		<-want3Done

		// Read chunk 2 asynchronously so nextBatchResult moves want=3 into b.pending.
		chunk2Done := make(chan error, 1)
		go func() {
			_, err := io.ReadFull(nc, make([]byte, 512<<10))
			chunk2Done <- err
		}()

		c := nc.(*conn)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_, later, _ := c.batch.sync.snapshot()
			if later && clk.Waiters() >= 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if _, later, _ := c.batch.sync.snapshot(); !later {
			t.Fatal("want=3 did not enter b.pending as laterArrived")
		}

		// At 1400ms, hedge must NOT have fired yet.
		clk.Advance(1400 * time.Millisecond)
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
		if st := SnapshotTransferStats(nc); st.HedgeSent != 0 {
			t.Fatalf("hedge fired early at 1400ms: sent=%d", st.HedgeSent)
		}

		// Advancing past 1500ms must trigger hedge and complete chunk 2.
		clk.Advance(150 * time.Millisecond)
		select {
		case err := <-chunk2Done:
			if err != nil {
				t.Fatalf("chunk 2 read failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("chunk 2 did not complete after hedge fired at 1500ms")
		}

		// Wait for stalled orig to observe cancellation.
		deadline = time.Now().Add(2 * time.Second)
		for !origAborted.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if !origAborted.Load() {
			t.Fatal("stalled original request was not cancelled after hedge won")
		}

		st := SnapshotTransferStats(nc)
		if st.HedgeSent != 1 || st.HedgeWon != 1 {
			t.Fatalf("hedge stats = (sent=%d, won=%d), want (1, 1)", st.HedgeSent, st.HedgeWon)
		}
	})

	t.Run("no later chunk waits until 3000ms and respects rolling median", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
		var (
			calls     atomic.Int32
			origStart = make(chan struct{})
		)
		tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/h/close" {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
			}
			if calls.Add(1) == 1 {
				close(origStart)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			h := http.Header{}
			h.Set(DownAckCapabilityHeader, "1")
			h.Set(DownWindowCapabilityHeader, "4")
			h.Set(DownSeqHeader, "2")
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader([]byte("hedged-ok"))), Request: req}, nil
		})

		nc, err := DialWithClock(t.Context(), "http://relay.sim", "s-hedge2", "client", "tok", &http.Client{Transport: tr}, clk)
		if err != nil {
			t.Fatal(err)
		}
		defer nc.Close()
		c := nc.(*conn)
		MarkWindow(nc)
		c.ackSeq = 1

		// Seed rolling 8-chunk median = 2000ms -> fast=3000ms, slow=5000ms.
		for range 8 {
			c.recordChunkDuration(2000 * time.Millisecond)
		}
		if got := c.hedgeMedian(); got != 2000*time.Millisecond {
			t.Fatalf("hedgeMedian = %v, want 2s", got)
		}

		ctx, cancel := context.WithCancel(c.closeCtx)
		b := &downBatch{
			ctx:     ctx,
			cancel:  cancel,
			results: make(chan downResult, DownWindowSize),
			pending: make(map[uint64]downResult),
			next:    2,
			end:     2,
			sync:    newBatchSyncState(2),
		}
		c.readM.Lock()
		c.batch = b
		c.launchPoll(b, 1, 2)
		c.readM.Unlock()

		<-origStart
		deadline := time.Now().Add(2 * time.Second)
		for clk.Waiters() < 2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}

		// At 4900ms (< 2.5 * 2000ms = 5000ms), no later chunk -> no hedge yet.
		clk.Advance(4900 * time.Millisecond)
		time.Sleep(15 * time.Millisecond)
		if st := SnapshotTransferStats(nc); st.HedgeSent != 0 {
			t.Fatalf("hedge fired before 5000ms slow threshold: sent=%d", st.HedgeSent)
		}

		// Advance past 5000ms -> hedge fires!
		clk.Advance(200 * time.Millisecond)
		c.readM.Lock()
		res := c.nextBatchResult()
		c.stopBatch()
		c.readM.Unlock()
		if res.err != nil || string(res.data) != "hedged-ok" || !res.hedged {
			t.Fatalf("got res=(err=%v, data=%q, hedged=%v), want hedged-ok", res.err, res.data, res.hedged)
		}
		res.release()
	})
}

func TestHedgeNeverBlocksWhenAllBulkLanesBusyAndNeverUsesLaneZero(t *testing.T) {
	clk := httpstream.NewSimClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	var (
		lane0Wants atomic.Int32
		calls      atomic.Int32
		origStart  = make(chan struct{})
	)
	nc, err := DialWithClock(t.Context(), "http://relay.sim", "s-lanes", "client", "tok", nil, clk)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	c := nc.(*conn)

	for i := range laneCount {
		laneID := i
		c.laneClients[i] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/h/close" {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
			}
			if laneID == 0 && req.URL.Query().Has(DownWantParam) {
				lane0Wants.Add(1)
			}
			if calls.Add(1) == 1 {
				close(origStart)
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			h := http.Header{}
			h.Set(DownAckCapabilityHeader, "1")
			h.Set(DownWindowCapabilityHeader, "4")
			h.Set(DownSeqHeader, "2")
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader([]byte("lane-freed"))), Request: req}, nil
		})}
	}

	MarkWindow(nc)
	c.ackSeq = 1
	// Occupy bulk lanes 2, 3, 4 externally so when want=2 takes lane 1, ALL bulk lanes 1..4 are busy.
	c.laneMu.Lock()
	c.laneBusy[1][2] = 1
	c.laneBusy[1][3] = 1
	c.laneBusy[1][4] = 1
	c.laneMu.Unlock()

	ctx, cancel := context.WithCancel(c.closeCtx)
	b := &downBatch{
		ctx:     ctx,
		cancel:  cancel,
		results: make(chan downResult, DownWindowSize),
		pending: make(map[uint64]downResult),
		next:    2,
		end:     2,
		sync:    newBatchSyncState(2),
	}
	c.readM.Lock()
	c.batch = b
	c.launchPoll(b, 1, 2)
	c.readM.Unlock()

	<-origStart
	deadline := time.Now().Add(2 * time.Second)
	for clk.Waiters() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	// Advance past 3000ms while lanes 2..4 are busy: MUST NOT use lane 0 or block.
	clk.Advance(3500 * time.Millisecond)
	time.Sleep(15 * time.Millisecond)
	if lane0Wants.Load() != 0 {
		t.Fatalf("lane 0 received %d windowed/hedge polls, want 0", lane0Wants.Load())
	}
	if st := SnapshotTransferStats(nc); st.HedgeSent != 0 {
		t.Fatalf("hedge fired while all bulk lanes busy: sent=%d", st.HedgeSent)
	}

	// Free lane 2: hedge must now fire immediately on lane 2!
	c.releaseLane(1, 2)
	c.readM.Lock()
	res := c.nextBatchResult()
	c.stopBatch()
	c.readM.Unlock()
	c.releaseLane(1, 3)
	c.releaseLane(1, 4)

	if res.err != nil || string(res.data) != "lane-freed" || !res.hedged {
		t.Fatalf("got res=(err=%v, data=%q, hedged=%v), want lane-freed", res.err, res.data, res.hedged)
	}
	res.release()
	if lane0Wants.Load() != 0 {
		t.Fatalf("lane 0 received %d windowed/hedge polls, want 0", lane0Wants.Load())
	}
}

func TestNextBatchResultDropsStaleAndReleasesSlab(t *testing.T) {
	beforeSlabs := activeDownSlabs.Load()

	nc, err := Dial(t.Context(), "http://127.0.0.1", "s-stale", "client", "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	c := nc.(*conn)

	ctx, cancel := context.WithCancel(c.closeCtx)
	b := &downBatch{
		ctx:     ctx,
		cancel:  cancel,
		results: make(chan downResult, DownWindowSize),
		pending: make(map[uint64]downResult),
		next:    5,
		end:     8,
		sync:    newBatchSyncState(5),
	}
	staleSlab := acquireDownSlab(64 << 10)
	freshSlab := acquireDownSlab(64 << 10)
	b.results <- downResult{want: 3, seq: 3, status: http.StatusOK, data: staleSlab.buf[:10], slab: staleSlab}
	b.results <- downResult{want: 5, seq: 5, status: http.StatusOK, data: freshSlab.buf[:12], slab: freshSlab}

	c.readM.Lock()
	c.batch = b
	got := c.nextBatchResult()
	c.stopBatch()
	c.readM.Unlock()

	if got.want != 5 {
		t.Fatalf("got want=%d, want 5", got.want)
	}
	// Only freshSlab should still be outstanding until released.
	if delta := activeDownSlabs.Load() - beforeSlabs; delta != 1 {
		t.Fatalf("outstanding slabs after dropping stale = %d, want 1", delta)
	}
	got.release()
	if delta := activeDownSlabs.Load() - beforeSlabs; delta != 0 {
		t.Fatalf("outstanding slabs after release = %d, want 0", delta)
	}
}

func TestStopBatchUnderFullResultsNeverDeadlocksOrLeaks(t *testing.T) {
	beforeSlabs := activeDownSlabs.Load()
	beforeGoroutines := runtime.NumGoroutine()

	for iter := range 10 {
		nc, err := Dial(t.Context(), "http://127.0.0.1", "s-stop-"+strconv.Itoa(iter), "client", "tok")
		if err != nil {
			t.Fatal(err)
		}
		c := nc.(*conn)
		MarkWindow(nc)
		c.ackSeq = 1

		ctx, cancel := context.WithCancel(c.closeCtx)
		b := &downBatch{
			ctx:     ctx,
			cancel:  cancel,
			results: make(chan downResult, DownWindowSize),
			pending: make(map[uint64]downResult),
			next:    2,
			end:     5,
			sync:    newBatchSyncState(2),
		}

		// Fill b.results to full capacity (DownWindowSize = 4) with slab-backed results,
		// AND place a slab-backed result in b.pending, AND keep 4 coordinators trying to send.
		for range DownWindowSize {
			s := acquireDownSlab(64 << 10)
			b.results <- downResult{want: 99, seq: 99, status: http.StatusOK, data: s.buf[:16], slab: s}
		}
		ps := acquireDownSlab(64 << 10)
		b.pending[10] = downResult{want: 10, seq: 10, status: http.StatusOK, data: ps.buf[:16], slab: ps}

		// Also spawn 4 coordinators backed by an instant server whose results will try to write
		// to the ALREADY-FULL b.results channel!
		for i := range c.laneClients {
			c.laneClients[i] = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/h/close" {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
				}
				s := []byte("instant-winner")
				h := http.Header{}
				h.Set(DownAckCapabilityHeader, "1")
				h.Set(DownWindowCapabilityHeader, "4")
				h.Set(DownSeqHeader, req.URL.Query().Get(DownWantParam))
				h.Set("Content-Length", strconv.Itoa(len(s)))
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(bytes.NewReader(s)), Request: req}, nil
			})}
		}

		c.readM.Lock()
		c.batch = b
		for want := uint64(2); want <= 5; want++ {
			c.launchPoll(b, 1, want)
		}
		c.readM.Unlock()

		// Give coordinators a moment to block on the full b.results channel.
		time.Sleep(5 * time.Millisecond)

		done := make(chan struct{})
		go func() {
			c.readM.Lock()
			c.stopBatch()
			c.readM.Unlock()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("iter=%d stopBatch deadlocked with full b.results", iter)
		}
		if err := nc.Close(); err != nil {
			t.Fatalf("iter=%d Close: %v", iter, err)
		}
	}

	if leaked := activeDownSlabs.Load() - beforeSlabs; leaked != 0 {
		t.Fatalf("leaked %d downSlabs after stopBatch under full results", leaked)
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > beforeGoroutines+2 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	if diff := runtime.NumGoroutine() - beforeGoroutines; diff > 2 {
		t.Fatalf("goroutines grew by %d after stopBatch tests", diff)
	}
}

func TestMetricsObserverAndTransferStats(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		recorded []metrics.TransferEvent
	)
	obs := metrics.ObserverFuncs{
		OnTransfer: func(ev metrics.TransferEvent) {
			mu.Lock()
			recorded = append(recorded, ev)
			mu.Unlock()
		},
	}

	var want2Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/h/down":
			w.Header().Set(DownAckCapabilityHeader, "1")
			w.Header().Set(DownWindowCapabilityHeader, "4")
			want, _ := strconv.Atoi(r.URL.Query().Get(DownWantParam))
			if want == 2 && want2Calls.Add(1) == 1 {
				w.Header().Set(DownSeqHeader, "2")
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(make([]byte, 20)) // truncated! triggers retry + lane reset on head chunk
				return
			}
			if want == 0 {
				w.Header().Set(DownSeqHeader, "1")
				w.Header().Set("Content-Length", strconv.Itoa(laneZeroDownMax))
				_, _ = w.Write(make([]byte, laneZeroDownMax))
				return
			}
			if want <= 3 {
				w.Header().Set(DownSeqHeader, strconv.Itoa(want))
				w.Header().Set("Content-Length", strconv.Itoa(windowDownInitial))
				_, _ = w.Write(make([]byte, windowDownInitial))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	nc, err := Dial(t.Context(), srv.URL, "s-metrics", "client", "tok")
	if err != nil {
		t.Fatal(err)
	}
	SetMetricsObserver(nc, obs)
	MarkWindow(nc)

	wantBytes := laneZeroDownMax + 2*windowDownInitial
	if _, err := io.ReadFull(nc, make([]byte, wantBytes)); err != nil {
		t.Fatal(err)
	}

	snap := SnapshotTransferStats(nc)
	if snap.ChunkCount != 3 || snap.ChunkMin != laneZeroDownMax || snap.ChunkMax != windowDownInitial {
		t.Fatalf("unexpected chunk stats: %+v", snap)
	}
	if snap.RetryCount == 0 || snap.LaneResets == 0 {
		t.Fatalf("expected RetryCount>0 and LaneResets>0, got %+v", snap)
	}

	// Close without TakeTransferStats should emit once to obs.
	if err := nc.Close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	count := len(recorded)
	mu.Unlock()
	if count != 1 {
		t.Fatalf("recorded transfer events on Close = %d, want 1", count)
	}
	if recorded[0].Dir != metrics.DirDown || recorded[0].Path != metrics.PathRelayHTTP || recorded[0].ChunkCount != 3 {
		t.Fatalf("unexpected recorded event: %+v", recorded[0])
	}

	// Verify TakeTransferStats resets counters and prevents duplicate emission on Close.
	want2Calls.Store(0)
	nc2, err := Dial(t.Context(), srv.URL, "s-metrics-2", "client", "tok")
	if err != nil {
		t.Fatal(err)
	}
	SetMetricsObserver(nc2, obs)
	MarkWindow(nc2)
	if _, err := io.ReadFull(nc2, make([]byte, wantBytes)); err != nil {
		t.Fatal(err)
	}
	taken := TakeTransferStats(nc2)
	if taken.ChunkCount != 3 {
		t.Fatalf("taken ChunkCount = %d, want 3", taken.ChunkCount)
	}
	if err := nc2.Close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	count2 := len(recorded)
	mu.Unlock()
	if count2 != 1 {
		t.Fatalf("expected no duplicate emission after TakeTransferStats, got total=%d", count2)
	}

	// Verify ApplyTo copies all fields cleanly.
	var ev metrics.TransferEvent
	taken.ApplyTo(&ev)
	if ev.ChunkMin != taken.ChunkMin || ev.ChunkMax != taken.ChunkMax || ev.ChunkCount != taken.ChunkCount ||
		ev.RetryCount != taken.RetryCount || ev.LaneResets != taken.LaneResets {
		t.Fatalf("ApplyTo mismatch: ev=%+v taken=%+v", ev, taken)
	}
}

func TestTryAcquireLaneWakeChanNoLostWakeup(t *testing.T) {
	c := &conn{
		laneWake: make(chan struct{}),
	}

	// Saturate all bulk lanes (1..laneCount-1).
	for lane := 1; lane < laneCount; lane++ {
		got, ok, wake := c.tryAcquireLane(1, lane)
		if !ok || got != lane || wake != nil {
			t.Fatalf("initial tryAcquireLane(%d) = (%d, %v, %v), want (%d, true, nil)", lane, got, ok, wake, lane)
		}
	}

	// When saturated, tryAcquireLane must return a non-nil wake channel.
	if lane, ok, wake := c.tryAcquireLane(1, 1); ok || lane != 0 || wake == nil {
		t.Fatalf("saturated tryAcquireLane = (%d, %v, %v), want (0, false, non-nil)", lane, ok, wake)
	}

	// Hammer concurrent releaseLane + tryAcquireLane/wake under -race: waiting on
	// the wake channel returned atomically by tryAcquireLane must never miss a wakeup.
	const iterations = 200
	for i := 0; i < iterations; i++ {
		_, ok, wake := c.tryAcquireLane(1, 1)
		if ok {
			t.Fatalf("iter %d: unexpected free lane", i)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.releaseLane(1, 1)
		}()
		select {
		case <-wake:
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d: lost wakeup waiting on wake channel", i)
		}
		<-done
		got, ok2, wake2 := c.tryAcquireLane(1, 1)
		if !ok2 || got != 1 || wake2 != nil {
			t.Fatalf("iter %d: re-acquire after wake = (%d, %v, %v), want (1, true, nil)", i, got, ok2, wake2)
		}
	}
}
