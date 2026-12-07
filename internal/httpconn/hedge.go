package httpconn

import (
	"context"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"wanctl/internal/metrics"
)

const (
	hedgeHistoryLen  = 8
	hedgeMaxAttempts = 3
)

var (
	hedgeFastFloor = 1500 * time.Millisecond
	hedgeSlowFloor = 3000 * time.Millisecond
)

type indexedPollResult struct {
	res       downResult
	fromHedge bool
}

// TransferStats summarizes chunk, retry, hedge, and lane-reset telemetry
// observed on an httpconn connection.
type TransferStats struct {
	ChunkMin   int
	ChunkMax   int
	ChunkCount int
	P50ChunkMS int64
	P95ChunkMS int64
	MaxChunkMS int64
	RetryCount int
	HedgeSent  int
	HedgeWon   int
	LaneResets int
}

// ApplyTo copies chunk, retry, hedge, and lane-reset statistics onto ev.
func (s TransferStats) ApplyTo(ev *metrics.TransferEvent) {
	if ev == nil {
		return
	}
	ev.ChunkMin = s.ChunkMin
	ev.ChunkMax = s.ChunkMax
	ev.ChunkCount = s.ChunkCount
	ev.P50ChunkMS = s.P50ChunkMS
	ev.P95ChunkMS = s.P95ChunkMS
	ev.MaxChunkMS = s.MaxChunkMS
	ev.RetryCount = s.RetryCount
	ev.HedgeSent = s.HedgeSent
	ev.HedgeWon = s.HedgeWon
	ev.LaneResets = s.LaneResets
}

const maxChunkDurSamples = 4096

type dirTransferStats struct {
	bytes      int64
	chunkMin   int
	chunkMax   int
	chunkCount int
	dursMS     []int64
	maxChunkMS int64
	retryCount int
	hedgeSent  int
	hedgeWon   int
	laneResets int
}

func (d *dirTransferStats) recordChunk(size int, took time.Duration) {
	if size <= 0 {
		return
	}
	d.bytes += int64(size)
	d.chunkCount++
	if d.chunkMin == 0 || size < d.chunkMin {
		d.chunkMin = size
	}
	if size > d.chunkMax {
		d.chunkMax = size
	}
	ms := took.Milliseconds()
	if ms > d.maxChunkMS {
		d.maxChunkMS = ms
	}
	if len(d.dursMS) < maxChunkDurSamples {
		d.dursMS = append(d.dursMS, ms)
	} else {
		// Bounded circular overwrite so long-lived pooled conns retain O(1) memory.
		d.dursMS[(d.chunkCount-1)%maxChunkDurSamples] = ms
	}
}

func (d *dirTransferStats) reset() {
	*d = dirTransferStats{}
}

func (d *dirTransferStats) snapshot() TransferStats {
	s := TransferStats{
		ChunkMin:   d.chunkMin,
		ChunkMax:   d.chunkMax,
		ChunkCount: d.chunkCount,
		MaxChunkMS: d.maxChunkMS,
		RetryCount: d.retryCount,
		HedgeSent:  d.hedgeSent,
		HedgeWon:   d.hedgeWon,
		LaneResets: d.laneResets,
	}
	if len(d.dursMS) > 0 {
		cp := slices.Clone(d.dursMS)
		slices.Sort(cp)
		s.P50ChunkMS = percentileNearestRank(cp, 50)
		s.P95ChunkMS = percentileNearestRank(cp, 95)
	}
	return s
}

func percentileNearestRank(sorted []int64, pct int) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := (n*pct+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

// SetMetricsObserver attaches obs to nc for transfer telemetry emission on Close
// when not already consumed via TakeTransferStats. It is a no-op on non-httpconn conns.
func SetMetricsObserver(nc net.Conn, obs metrics.Observer) {
	if c, ok := nc.(*conn); ok {
		c.metricsMu.Lock()
		c.obs = obs
		c.metricsMu.Unlock()
	}
}

// ResetTransferStats resets per-transfer counters on nc.
func ResetTransferStats(nc net.Conn) {
	if c, ok := nc.(*conn); ok {
		c.metricsMu.Lock()
		c.downStats.reset()
		c.upStats.reset()
		c.statsDirty = false
		c.metricsMu.Unlock()
	}
}

// SnapshotTransferStats returns a non-destructive snapshot of the dominant
// transfer direction's statistics on nc.
func SnapshotTransferStats(nc net.Conn) TransferStats {
	c, ok := nc.(*conn)
	if !ok {
		return TransferStats{}
	}
	c.metricsMu.Lock()
	defer c.metricsMu.Unlock()
	if c.dominantDirLocked() == metrics.DirUp {
		return c.upStats.snapshot()
	}
	return c.downStats.snapshot()
}

// TakeTransferStats snapshots and resets transfer statistics on nc.
func TakeTransferStats(nc net.Conn) TransferStats {
	c, ok := nc.(*conn)
	if !ok {
		return TransferStats{}
	}
	c.metricsMu.Lock()
	defer c.metricsMu.Unlock()
	var s TransferStats
	if c.dominantDirLocked() == metrics.DirUp {
		s = c.upStats.snapshot()
	} else {
		s = c.downStats.snapshot()
	}
	c.downStats.reset()
	c.upStats.reset()
	c.statsDirty = false
	return s
}

// SnapshotTransferStatsForDir returns a non-destructive snapshot for dir ("up" or "down").
func SnapshotTransferStatsForDir(nc net.Conn, dir string) TransferStats {
	c, ok := nc.(*conn)
	if !ok {
		return TransferStats{}
	}
	c.metricsMu.Lock()
	defer c.metricsMu.Unlock()
	if dir == metrics.DirUp {
		return c.upStats.snapshot()
	}
	return c.downStats.snapshot()
}

// TakeTransferStatsForDir snapshots and resets transfer statistics on nc for dir ("up" or "down").
func TakeTransferStatsForDir(nc net.Conn, dir string) TransferStats {
	c, ok := nc.(*conn)
	if !ok {
		return TransferStats{}
	}
	c.metricsMu.Lock()
	defer c.metricsMu.Unlock()
	var s TransferStats
	if dir == metrics.DirUp {
		s = c.upStats.snapshot()
	} else {
		s = c.downStats.snapshot()
	}
	c.downStats.reset()
	c.upStats.reset()
	c.statsDirty = false
	return s
}

func (c *conn) dominantDirLocked() string {
	if c.upStats.bytes > c.downStats.bytes && c.downStats.hedgeSent == 0 && c.downStats.chunkCount <= 1 {
		return metrics.DirUp
	}
	if c.downStats.chunkCount > 0 || c.downStats.hedgeSent > 0 {
		return metrics.DirDown
	}
	if c.upStats.chunkCount > 0 {
		return metrics.DirUp
	}
	return metrics.DirDown
}

func (c *conn) recordDownChunk(size int, took time.Duration) {
	if size <= 0 {
		return
	}
	c.metricsMu.Lock()
	c.downStats.recordChunk(size, took)
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) recordUpChunk(size int, took time.Duration) {
	if size <= 0 {
		return
	}
	c.metricsMu.Lock()
	c.upStats.recordChunk(size, took)
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) recordDownRetry() {
	c.metricsMu.Lock()
	c.downStats.retryCount++
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) recordUpRetry() {
	c.metricsMu.Lock()
	c.upStats.retryCount++
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) recordDownLaneReset() {
	c.metricsMu.Lock()
	c.downStats.laneResets++
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) recordUpLaneReset() {
	c.metricsMu.Lock()
	c.upStats.laneResets++
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) recordHedgeSent() {
	c.metricsMu.Lock()
	c.downStats.hedgeSent++
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) recordHedgeWon() {
	c.metricsMu.Lock()
	c.downStats.hedgeWon++
	c.statsDirty = true
	c.metricsMu.Unlock()
}

func (c *conn) emitMetricsOnClose() {
	c.metricsMu.Lock()
	obs := c.obs
	dirty := c.statsDirty
	if obs == nil || !dirty {
		c.metricsMu.Unlock()
		return
	}
	dir := c.dominantDirLocked()
	var st TransferStats
	var bytesWire int64
	if dir == metrics.DirUp {
		st = c.upStats.snapshot()
		bytesWire = c.upStats.bytes
	} else {
		st = c.downStats.snapshot()
		bytesWire = c.downStats.bytes
	}
	c.statsDirty = false
	c.metricsMu.Unlock()

	if st.ChunkCount == 0 && st.HedgeSent == 0 && st.RetryCount == 0 && st.LaneResets == 0 {
		return
	}
	ev := metrics.TransferEvent{
		Dir:       dir,
		Path:      metrics.PathRelayHTTP,
		BytesRaw:  bytesWire,
		BytesWire: bytesWire,
	}
	st.ApplyTo(&ev)
	obs.RecordTransfer(ev)
}

func (c *conn) recordChunkDuration(d time.Duration) {
	c.hedgeMu.Lock()
	c.hedgeDurs[c.hedgeIdx] = d
	c.hedgeIdx = (c.hedgeIdx + 1) % hedgeHistoryLen
	if c.hedgeCount < hedgeHistoryLen {
		c.hedgeCount++
	}
	c.hedgeMu.Unlock()
}

func (c *conn) hedgeMedian() time.Duration {
	c.hedgeMu.Lock()
	n := c.hedgeCount
	if n == 0 {
		c.hedgeMu.Unlock()
		return 0
	}
	var buf [hedgeHistoryLen]time.Duration
	copy(buf[:n], c.hedgeDurs[:n])
	c.hedgeMu.Unlock()

	slices.Sort(buf[:n])
	if n%2 == 1 {
		return buf[n/2]
	}
	return (buf[n/2-1] + buf[n/2]) / 2
}

// tryAcquireLane takes a free bulk lane (1..laneCount-1) without blocking.
// When all bulk lanes are busy, it returns a wake channel captured under
// c.laneMu so callers never miss a concurrent releaseLane wakeup. It never uses
// lane 0.
func (c *conn) tryAcquireLane(direction, start int) (int, bool, <-chan struct{}) {
	if start < 1 || start >= laneCount {
		start = 1
	}
	c.laneMu.Lock()
	defer c.laneMu.Unlock()
	for i, j := start, 0; j < laneCount-1; i, j = nextBulkLane(i), j+1 {
		if c.laneBusy[direction][i] == 0 {
			c.laneBusy[direction][i] = 1
			return i, true, nil
		}
	}
	return 0, false, c.laneWake
}

type batchSyncState struct {
	mu           sync.Mutex
	headWant     uint64
	laterArrived bool
	stateWake    chan struct{}
}

func newBatchSyncState(head uint64) batchSyncState {
	return batchSyncState{
		headWant:  head,
		stateWake: make(chan struct{}),
	}
}

func (s *batchSyncState) snapshot() (headWant uint64, laterArrived bool, wake <-chan struct{}) {
	s.mu.Lock()
	headWant = s.headWant
	laterArrived = s.laterArrived
	wake = s.stateWake
	s.mu.Unlock()
	return
}

func (s *batchSyncState) update(next uint64, pending map[uint64]downResult) {
	later := false
	for w := range pending {
		if w > next {
			later = true
			break
		}
	}
	s.mu.Lock()
	s.headWant = next
	s.laterArrived = later
	close(s.stateWake)
	s.stateWake = make(chan struct{})
	s.mu.Unlock()
}

// runPollCoordinator races the primary downPoll for want against at most one
// hedged request on an idle bulk lane when head-of-line stalls. It delivers at
// most one downResult into b.results, cancels and drains the loser, and releases
// any loser slab so zero slabs or goroutines leak.
func (c *conn) runPollCoordinator(b *downBatch, ack, want uint64, limit int) {
	origCtx, origCancel := context.WithCancel(b.ctx)
	hedgeCtx, hedgeCancel := context.WithCancel(b.ctx)
	defer origCancel()
	defer hedgeCancel()

	ch := make(chan indexedPollResult, 2)
	var origLane atomic.Int32
	var hedgeLane atomic.Int32
	inFlight := 1

	go func() {
		res := c.downPollOnLane(origCtx, ack, want, limit, true, &origLane)
		ch <- indexedPollResult{res: res, fromHedge: false}
	}()

	var (
		hedgeStarted bool
		becameHeadAt time.Time
		wasHead      bool
		fastFired    bool
		slowFired    bool
		fastTimerCh  <-chan time.Time
		slowTimerCh  <-chan time.Time
		winner       *downResult
	)

	tryStartHedge := func() <-chan struct{} {
		if hedgeStarted || b.ctx.Err() != nil {
			return nil
		}
		start := nextBulkLane(max(1, int(origLane.Load())))
		lane, ok, wake := c.tryAcquireLane(1, start)
		if !ok {
			return wake
		}
		hedgeStarted = true
		inFlight++
		c.recordHedgeSent()
		go func() {
			res := c.downPollHedge(hedgeCtx, ack, want, limit, lane, &hedgeLane)
			ch <- indexedPollResult{res: res, fromHedge: true}
		}()
		return nil
	}

	for winner == nil && b.ctx.Err() == nil {
		headWant, laterArrived, stateWake := b.sync.snapshot()
		isHead := want == headWant
		if isHead && !wasHead {
			wasHead = true
			becameHeadAt = c.clock.Now()
			med := c.hedgeMedian()
			fastDelay := max(med*3/2, hedgeFastFloor)
			slowDelay := max(med*5/2, hedgeSlowFloor)
			fastTimerCh = c.clock.After(fastDelay)
			slowTimerCh = c.clock.After(slowDelay)
		}

		var laneWakeCh <-chan struct{}
		if isHead && !hedgeStarted {
			med := c.hedgeMedian()
			fastDelay := max(med*3/2, hedgeFastFloor)
			slowDelay := max(med*5/2, hedgeSlowFloor)
			elapsed := c.clock.Now().Sub(becameHeadAt)
			fastReady := laterArrived && (fastFired || elapsed >= fastDelay)
			slowReady := slowFired || elapsed >= slowDelay
			if fastReady || slowReady {
				laneWakeCh = tryStartHedge()
			}
		}

		select {
		case item := <-ch:
			inFlight--
			if item.res.err == nil {
				res := item.res
				res.hedged = item.fromHedge
				if item.fromHedge && res.status == http.StatusOK {
					c.recordHedgeWon()
				}
				winner = &res
				if item.fromHedge {
					origCancel()
					if sl := int(origLane.Load()); sl > 0 && res.status == http.StatusOK {
						c.closeFailedLane(sl)
						c.recordDownLaneReset()
					}
				} else if hedgeStarted {
					hedgeCancel()
					if sl := int(hedgeLane.Load()); sl > 0 && res.status == http.StatusOK {
						c.closeFailedLane(sl)
						c.recordDownLaneReset()
					}
				}
			} else if inFlight == 0 {
				res := item.res
				winner = &res
			} else {
				item.res.release()
			}
		case <-fastTimerCh:
			fastTimerCh = nil
			fastFired = true
		case <-slowTimerCh:
			slowTimerCh = nil
			slowFired = true
		case <-stateWake:
		case <-laneWakeCh:
		case <-b.ctx.Done():
		}
	}

	if winner != nil {
		if winner.err == nil && winner.status == http.StatusOK && len(winner.data) > 0 {
			c.recordChunkDuration(winner.took)
		}
		select {
		case b.results <- *winner:
		case <-b.ctx.Done():
			winner.release()
		}
	}

	origCancel()
	hedgeCancel()
	for inFlight > 0 {
		item := <-ch
		inFlight--
		item.res.release()
	}
}

// downPollHedge executes a hedged /h/down poll starting on the pre-acquired
// idle bulk lane. Any retries also use tryAcquireLane so it never blocks normal
// window progress.
func (c *conn) downPollHedge(ctx context.Context, ack, want uint64, limit int, initialLane int, activeLane *atomic.Int32) downResult {
	hadBodyFailure := false
	rawURL := c.downURL(ack, want, limit)
	lane := initialLane
	for attempt := 1; attempt <= hedgeMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if attempt == 1 {
				c.releaseLane(1, lane)
			}
			return downResult{want: want, err: err}
		}
		if attempt > 1 {
			c.recordDownRetry()
			select {
			case <-c.clock.After(downRetryDelay):
			case <-ctx.Done():
				return downResult{want: want, err: ctx.Err()}
			}
			var ok bool
			lane, ok, _ = c.tryAcquireLane(1, nextBulkLane(lane))
			if !ok {
				return downResult{want: want, err: context.Canceled}
			}
		}
		result, err := c.doDownAttempt(ctx, rawURL, want, limit, lane, activeLane)
		c.releaseLane(1, lane)
		if err == nil {
			result.retried = hadBodyFailure
			return result
		}
		if result.status == http.StatusOK {
			hadBodyFailure = true
		}
		c.closeFailedLane(lane)
		if ctx.Err() != nil {
			return downResult{want: want, err: ctx.Err()}
		}
		c.recordDownLaneReset()
		if attempt == hedgeMaxAttempts {
			return downResult{want: want, err: err}
		}
	}
	return downResult{want: want, err: context.Canceled}
}
