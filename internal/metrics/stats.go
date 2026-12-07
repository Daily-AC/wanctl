package metrics

import (
	"slices"
	"time"
)

// LatencySummary summarizes millisecond latency samples.
type LatencySummary struct {
	Count int   `json:"count"`
	P50MS int64 `json:"p50_ms"`
	P95MS int64 `json:"p95_ms"`
	MaxMS int64 `json:"max_ms"`
}

// StatsSummary holds aggregated local or fleet telemetry metrics over a window.
type StatsSummary struct {
	Since              time.Time `json:"since"`
	Until              time.Time `json:"until"`
	TotalEvents        int       `json:"total_events"`
	SessionCount       int       `json:"session_count"`
	SessionOK          int       `json:"session_ok"`
	SessionErr         int       `json:"session_err"`
	TransferCount      int       `json:"transfer_count"`
	BytesRaw           int64     `json:"bytes_raw"`
	BytesWire          int64     `json:"bytes_wire"`
	TransferDurationMS int64     `json:"transfer_duration_ms"`
	// ThroughputMBps is raw bytes transferred per second in decimal MB/s (1e6 bytes/s).
	ThroughputMBps        float64 `json:"throughput_mbps"`
	CompressionSavingsPct float64 `json:"compression_savings_pct"`

	DialMS      LatencySummary `json:"dial_ms"`
	TLSMS       LatencySummary `json:"tls_ms"`
	FirstByteMS LatencySummary `json:"first_byte_ms"`
	P50ChunkMS  LatencySummary `json:"p50_chunk_ms"`
	P95ChunkMS  LatencySummary `json:"p95_chunk_ms"`

	HedgeSent       int     `json:"hedge_sent"`
	HedgeWon        int     `json:"hedge_won"`
	HedgeWinRatePct float64 `json:"hedge_win_rate_pct"`
	RetryCount      int     `json:"retry_count"`
	LaneResets      int     `json:"lane_resets"`

	LANAttempted      int     `json:"lan_attempted"`
	LANOK             int     `json:"lan_ok"`
	LANSuccessRatePct float64 `json:"lan_success_rate_pct"`

	ErrorBreakdown  map[string]int `json:"error_breakdown,omitempty"`
	ReconnectCounts map[string]int `json:"reconnect_counts,omitempty"`
	TotalReconnects int            `json:"total_reconnects"`
	PathCounts      map[string]int `json:"path_counts,omitempty"`
}

// StatsComparison compares a current StatsSummary against a baseline StatsSummary.
type StatsComparison struct {
	Baseline                StatsSummary `json:"baseline"`
	Current                 StatsSummary `json:"current"`
	ThroughputDeltaMBps     float64      `json:"throughput_delta_mbps"`
	ThroughputSpeedupPct    float64      `json:"throughput_speedup_pct"`
	BytesWireDelta          int64        `json:"bytes_wire_delta"`
	CompressionSavingsDelta float64      `json:"compression_savings_delta_pct"`
	DialP50DeltaMS          int64        `json:"dial_p50_delta_ms"`
	DialP95DeltaMS          int64        `json:"dial_p95_delta_ms"`
	TLSP50DeltaMS           int64        `json:"tls_p50_delta_ms"`
	TLSP95DeltaMS           int64        `json:"tls_p95_delta_ms"`
	FirstByteP50DeltaMS     int64        `json:"first_byte_p50_delta_ms"`
	FirstByteP95DeltaMS     int64        `json:"first_byte_p95_delta_ms"`
	ChunkP50DeltaMS         int64        `json:"chunk_p50_delta_ms"`
	ChunkP95DeltaMS         int64        `json:"chunk_p95_delta_ms"`
	HedgeWinRateDeltaPct    float64      `json:"hedge_win_rate_delta_pct"`
	SessionErrDelta         int          `json:"session_err_delta"`
	ReconnectDelta          int          `json:"reconnect_delta"`
}

// ComputeStats aggregates events in [since, now] into a StatsSummary.
func ComputeStats(events []Event, since time.Time, now time.Time) StatsSummary {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if !since.IsZero() {
		since = since.UTC()
	}

	s := StatsSummary{
		Since:           since,
		Until:           now,
		ErrorBreakdown:  map[string]int{},
		ReconnectCounts: map[string]int{},
		PathCounts:      map[string]int{},
	}

	var dialSamples, tlsSamples, fbSamples, p50ChunkSamples, p95ChunkSamples []int64

	for _, ev := range events {
		ts := ev.TS.UTC()
		if !since.IsZero() && ts.Before(since) {
			continue
		}
		if ts.After(now) {
			continue
		}
		s.TotalEvents++

		switch ev.Group {
		case GroupSession:
			if ev.Session == nil {
				continue
			}
			s.SessionCount++
			if ev.Session.Path != "" {
				s.PathCounts[ev.Session.Path]++
			}
			if ev.Session.ErrStage == "" && ev.Session.ErrCode == "" {
				s.SessionOK++
			} else {
				s.SessionErr++
				code := ev.Session.ErrCode
				if code == "" {
					code = "unknown"
				}
				s.ErrorBreakdown[code]++
			}
			if !ev.Session.PoolHit {
				if ev.Session.ErrStage == "" || ev.Session.ErrStage == ErrStageDial || ev.Session.ErrStage == ErrStageTLS || ev.Session.ErrStage == ErrStageHello || ev.Session.ErrStage == ErrStageRPC {
					dialSamples = append(dialSamples, ev.Session.DialMS)
				}
				if ev.Session.ErrStage == "" || ev.Session.ErrStage == ErrStageTLS || ev.Session.ErrStage == ErrStageHello || ev.Session.ErrStage == ErrStageRPC {
					tlsSamples = append(tlsSamples, ev.Session.TLSMS)
				}
			}
			if ev.Session.ErrStage == "" || ev.Session.FirstByteMS > 0 {
				fbSamples = append(fbSamples, ev.Session.FirstByteMS)
			}

		case GroupTransfer:
			if ev.Transfer == nil {
				continue
			}
			s.TransferCount++
			if ev.Transfer.Path != "" {
				s.PathCounts[ev.Transfer.Path]++
			}
			s.BytesRaw += ev.Transfer.BytesRaw
			s.BytesWire += ev.Transfer.BytesWire
			s.TransferDurationMS += ev.Transfer.DurationMS
			s.RetryCount += ev.Transfer.RetryCount
			s.HedgeSent += ev.Transfer.HedgeSent
			s.HedgeWon += ev.Transfer.HedgeWon
			s.LaneResets += ev.Transfer.LaneResets
			if ev.Transfer.ChunkCount > 0 || ev.Transfer.P50ChunkMS > 0 || ev.Transfer.P95ChunkMS > 0 {
				p50ChunkSamples = append(p50ChunkSamples, ev.Transfer.P50ChunkMS)
				p95ChunkSamples = append(p95ChunkSamples, ev.Transfer.P95ChunkMS)
			}

		case GroupLifecycle:
			if ev.Lifecycle == nil {
				continue
			}
			if ev.Lifecycle.ReconnectReason != "" {
				s.ReconnectCounts[ev.Lifecycle.ReconnectReason]++
				s.TotalReconnects++
			}

		case GroupRouting:
			if ev.Routing == nil {
				continue
			}
			if ev.Routing.LANAttempted {
				s.LANAttempted++
				if ev.Routing.LANOK {
					s.LANOK++
				}
			}
		}
	}

	if s.TransferDurationMS > 0 && s.BytesRaw > 0 {
		s.ThroughputMBps = float64(s.BytesRaw) / (1000.0 * float64(s.TransferDurationMS))
	}
	if s.BytesRaw > 0 {
		s.CompressionSavingsPct = float64(s.BytesRaw-s.BytesWire) / float64(s.BytesRaw) * 100.0
	}
	if s.HedgeSent > 0 {
		s.HedgeWinRatePct = float64(s.HedgeWon) / float64(s.HedgeSent) * 100.0
	}
	if s.LANAttempted > 0 {
		s.LANSuccessRatePct = float64(s.LANOK) / float64(s.LANAttempted) * 100.0
	}

	s.DialMS = summarizeLatencies(dialSamples)
	s.TLSMS = summarizeLatencies(tlsSamples)
	s.FirstByteMS = summarizeLatencies(fbSamples)
	s.P50ChunkMS = summarizeLatencies(p50ChunkSamples)
	s.P95ChunkMS = summarizeLatencies(p95ChunkSamples)

	if len(s.ErrorBreakdown) == 0 {
		s.ErrorBreakdown = nil
	}
	if len(s.ReconnectCounts) == 0 {
		s.ReconnectCounts = nil
	}
	if len(s.PathCounts) == 0 {
		s.PathCounts = nil
	}

	return s
}

func summarizeLatencies(samples []int64) LatencySummary {
	n := len(samples)
	if n == 0 {
		return LatencySummary{}
	}
	cp := slices.Clone(samples)
	slices.Sort(cp)
	return LatencySummary{
		Count: n,
		P50MS: percentileNearestRank(cp, 50),
		P95MS: percentileNearestRank(cp, 95),
		MaxMS: cp[n-1],
	}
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

// CompareStats computes deltas between a baseline summary and a current summary.
func CompareStats(baseline, current StatsSummary) StatsComparison {
	c := StatsComparison{
		Baseline:                baseline,
		Current:                 current,
		ThroughputDeltaMBps:     current.ThroughputMBps - baseline.ThroughputMBps,
		BytesWireDelta:          current.BytesWire - baseline.BytesWire,
		CompressionSavingsDelta: current.CompressionSavingsPct - baseline.CompressionSavingsPct,
		DialP50DeltaMS:          current.DialMS.P50MS - baseline.DialMS.P50MS,
		DialP95DeltaMS:          current.DialMS.P95MS - baseline.DialMS.P95MS,
		TLSP50DeltaMS:           current.TLSMS.P50MS - baseline.TLSMS.P50MS,
		TLSP95DeltaMS:           current.TLSMS.P95MS - baseline.TLSMS.P95MS,
		FirstByteP50DeltaMS:     current.FirstByteMS.P50MS - baseline.FirstByteMS.P50MS,
		FirstByteP95DeltaMS:     current.FirstByteMS.P95MS - baseline.FirstByteMS.P95MS,
		ChunkP50DeltaMS:         current.P50ChunkMS.P50MS - baseline.P50ChunkMS.P50MS,
		ChunkP95DeltaMS:         current.P95ChunkMS.P95MS - baseline.P95ChunkMS.P95MS,
		HedgeWinRateDeltaPct:    current.HedgeWinRatePct - baseline.HedgeWinRatePct,
		SessionErrDelta:         current.SessionErr - baseline.SessionErr,
		ReconnectDelta:          current.TotalReconnects - baseline.TotalReconnects,
	}
	if baseline.ThroughputMBps > 0 {
		c.ThroughputSpeedupPct = (current.ThroughputMBps - baseline.ThroughputMBps) / baseline.ThroughputMBps * 100.0
	}
	return c
}
