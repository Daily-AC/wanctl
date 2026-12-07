package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
)

func cmdDoctor(ctx context.Context, args []string) error {
	fs := exitFlagSet("doctor")
	jsonOut := fs.Bool("json", false, "output diagnostic report as JSON")
	relayURL := fs.String("relay", "", "relay URL to probe (defaults to configured relay)")
	fs.Parse(args)

	report, err := client.RunDoctor(ctx, client.DoctorOptions{RelayURL: *relayURL})
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	printDoctorReport(os.Stdout, report)
	return nil
}

func printDoctorReport(w io.Writer, r client.DoctorReport) {
	fmt.Fprintf(w, "wanctl doctor — relay %s\n", r.Relay)
	if r.Origin != "" && r.Origin != r.Relay {
		fmt.Fprintf(w, "  origin: %s\n", r.Origin)
	}
	fmt.Fprintln(w, "----------------------------------------------------------------")

	if r.DNS.OK {
		fmt.Fprintf(w, "  %-18s OK    (%d ms, family=%s)\n", "DNS resolution", r.DNS.ResolveMS, r.DNS.Family)
	} else {
		fmt.Fprintf(w, "  %-18s FAIL  (%d ms, %s)\n", "DNS resolution", r.DNS.ResolveMS, r.DNS.Error)
	}

	if r.TCP.OK {
		fmt.Fprintf(w, "  %-18s OK    (%d ms)\n", "TCP connect", r.TCP.DialMS)
	} else {
		fmt.Fprintf(w, "  %-18s FAIL  (%d ms, %s)\n", "TCP connect", r.TCP.DialMS, r.TCP.Error)
	}

	switch {
	case r.TLS.Skipped:
		proto := ""
		if r.TLS.HTTPProto != "" {
			proto = fmt.Sprintf(", %s, first_byte=%d ms", r.TLS.HTTPProto, r.TLS.FirstByteMS)
		}
		fmt.Fprintf(w, "  %-18s SKIP  (plain HTTP%s)\n", "TLS handshake", proto)
	case r.TLS.OK:
		alpn := r.TLS.ALPN
		if alpn == "" {
			alpn = "-"
		}
		extra := ""
		if r.TLS.HTTPProto != "" {
			extra = fmt.Sprintf(", http=%s, first_byte=%d ms", r.TLS.HTTPProto, r.TLS.FirstByteMS)
		}
		fmt.Fprintf(w, "  %-18s OK    (%d ms, %s, alpn=%s%s)\n", "TLS handshake", r.TLS.TLSMS, r.TLS.Version, alpn, extra)
	default:
		fmt.Fprintf(w, "  %-18s FAIL  (%d ms, %s)\n", "TLS handshake", r.TLS.TLSMS, r.TLS.Error)
	}

	if r.Proxy.Active {
		if r.Proxy.Error != "" {
			fmt.Fprintf(w, "  %-18s WARN  (%s)\n", "Proxy", r.Proxy.Error)
		} else {
			fmt.Fprintf(w, "  %-18s ON    (%s -> %s)\n", "Proxy", r.Proxy.Source, r.Proxy.Proxy)
		}
	} else {
		fmt.Fprintf(w, "  %-18s OFF   (direct)\n", "Proxy")
	}

	printSpeedProbeLine(w, "Upload (/diag/up)", r.Upload)
	printSpeedProbeLine(w, "Down (1 stream)", r.SingleDownload)
	printSpeedProbeLine(w, "Down (4-lane)", r.MultiDownload)

	fmt.Fprintln(w, "----------------------------------------------------------------")
	fmt.Fprintln(w, "Diagnosis:")
	for _, note := range r.Diagnosis {
		fmt.Fprintf(w, "  - %s\n", note)
	}
}

func printSpeedProbeLine(w io.Writer, label string, sp client.SpeedProbeResult) {
	switch {
	case sp.Skipped:
		fmt.Fprintf(w, "  %-18s SKIP  (%s)\n", label, sp.Error)
	case sp.OK:
		fmt.Fprintf(w, "  %-18s OK    (%.2f MB/s, %s in %d ms)\n", label, sp.MBps, formatByteCount(sp.Bytes), sp.DurationMS)
	default:
		fmt.Fprintf(w, "  %-18s FAIL  (%s)\n", label, sp.Error)
	}
}

type dirTransferSummary struct {
	Count                 int     `json:"count"`
	BytesRaw              int64   `json:"bytes_raw"`
	BytesWire             int64   `json:"bytes_wire"`
	DurationMS            int64   `json:"duration_ms"`
	ThroughputMBps        float64 `json:"throughput_mbps"`
	CompressionSavingsPct float64 `json:"compression_savings_pct"`
}

type statsJSONReport struct {
	metrics.StatsSummary
	Upload   *dirTransferSummary `json:"upload,omitempty"`
	Download *dirTransferSummary `json:"download,omitempty"`
}

type statsCompareJSONReport struct {
	Mode       string `json:"compare_mode"`
	CompareRef string `json:"compare_ref"`
	metrics.StatsComparison
}

func cmdStats(args []string) error {
	fs := exitFlagSet("stats")
	sinceStr := fs.String("since", "24h", "time window to aggregate (e.g. 1h, 24h, 7d, all)")
	compareStr := fs.String("compare", "", "compare against an earlier duration (e.g. 24h) or version tag (e.g. v0.31.0)")
	jsonOut := fs.Bool("json", false, "output stats as JSON")
	fs.Parse(args)

	store, err := eventlog.OpenMetrics()
	if err != nil {
		return err
	}
	events, err := store.ReadMetrics(time.Time{})
	if err != nil {
		return err
	}
	return renderStats(os.Stdout, events, *sinceStr, *compareStr, *jsonOut, time.Now().UTC())
}

func renderStats(w io.Writer, events []metrics.Event, sinceStr, compareStr string, jsonOut bool, now time.Time) error {
	sinceDur, allTime, err := parseStatsDuration(sinceStr)
	if err != nil {
		return fmt.Errorf("invalid --since %q: %w", sinceStr, err)
	}
	var since time.Time
	if !allTime {
		since = now.Add(-sinceDur)
	}

	if strings.TrimSpace(compareStr) == "" {
		summary := metrics.ComputeStats(events, since, now)
		up, down := computeDirectionalStats(events, since, now)
		if jsonOut {
			out := statsJSONReport{StatsSummary: summary}
			if up.Count > 0 {
				out.Upload = &up
			}
			if down.Count > 0 {
				out.Download = &down
			}
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		}
		printStatsSummary(w, sinceStr, summary, up, down)
		return nil
	}

	compareRef := strings.TrimSpace(compareStr)
	var (
		mode     string
		baseline metrics.StatsSummary
		current  metrics.StatsSummary
	)
	if cmpDur, cmpAll, derr := parseStatsDuration(compareRef); derr == nil && !cmpAll && cmpDur > 0 {
		mode = "duration"
		baseEnd := since
		if baseEnd.IsZero() {
			baseEnd = now.Add(-cmpDur)
		}
		baseStart := baseEnd.Add(-cmpDur)
		baseline = metrics.ComputeStats(events, baseStart, baseEnd)
		current = metrics.ComputeStats(events, since, now)
	} else {
		mode = "version"
		var baseEvents, curEvents []metrics.Event
		for _, ev := range events {
			if ev.Ver == compareRef {
				baseEvents = append(baseEvents, ev)
			} else {
				curEvents = append(curEvents, ev)
			}
		}
		baseline = metrics.ComputeStats(baseEvents, time.Time{}, now)
		if len(curEvents) > 0 {
			current = metrics.ComputeStats(curEvents, since, now)
		} else {
			current = metrics.ComputeStats(events, since, now)
		}
	}
	cmp := metrics.CompareStats(baseline, current)
	if jsonOut {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(statsCompareJSONReport{
			Mode:            mode,
			CompareRef:      compareRef,
			StatsComparison: cmp,
		})
	}
	printStatsComparison(w, sinceStr, compareRef, mode, cmp)
	return nil
}

func parseStatsDuration(s string) (time.Duration, bool, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "all" || s == "0" {
		return 0, true, nil
	}
	if strings.HasSuffix(s, "d") {
		numStr := strings.TrimSuffix(s, "d")
		days, err := strconv.ParseFloat(numStr, 64)
		if err != nil || days < 0 {
			return 0, false, fmt.Errorf("invalid day duration %q", s)
		}
		if days == 0 {
			return 0, true, nil
		}
		return time.Duration(days * float64(24*time.Hour)), false, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, false, err
	}
	if d < 0 {
		return 0, false, fmt.Errorf("duration must be non-negative")
	}
	if d == 0 {
		return 0, true, nil
	}
	return d, false, nil
}

func computeDirectionalStats(events []metrics.Event, since, now time.Time) (up, down dirTransferSummary) {
	for _, ev := range events {
		if ev.Group != metrics.GroupTransfer || ev.Transfer == nil {
			continue
		}
		ts := ev.TS.UTC()
		if !since.IsZero() && ts.Before(since.UTC()) {
			continue
		}
		if !now.IsZero() && ts.After(now.UTC()) {
			continue
		}
		switch ev.Transfer.Dir {
		case metrics.DirUp:
			up.Count++
			up.BytesRaw += ev.Transfer.BytesRaw
			up.BytesWire += ev.Transfer.BytesWire
			up.DurationMS += ev.Transfer.DurationMS
		case metrics.DirDown:
			down.Count++
			down.BytesRaw += ev.Transfer.BytesRaw
			down.BytesWire += ev.Transfer.BytesWire
			down.DurationMS += ev.Transfer.DurationMS
		}
	}
	finalizeDirSummary(&up)
	finalizeDirSummary(&down)
	return up, down
}

func finalizeDirSummary(d *dirTransferSummary) {
	if d.DurationMS > 0 && d.BytesRaw > 0 {
		d.ThroughputMBps = float64(d.BytesRaw) / (1000.0 * float64(d.DurationMS))
	}
	if d.BytesRaw > 0 {
		d.CompressionSavingsPct = float64(d.BytesRaw-d.BytesWire) / float64(d.BytesRaw) * 100.0
	}
}

func printStatsSummary(w io.Writer, windowLabel string, s metrics.StatsSummary, up, down dirTransferSummary) {
	fmt.Fprintf(w, "wanctl stats (window: %s, events: %d)\n", windowLabel, s.TotalEvents)
	fmt.Fprintln(w, "----------------------------------------------------------------")
	if s.TotalEvents == 0 {
		fmt.Fprintln(w, "  (no telemetry events recorded in this window)")
		return
	}
	fmt.Fprintf(w, "  Sessions:   %d total (%d ok, %d err)\n", s.SessionCount, s.SessionOK, s.SessionErr)
	if len(s.PathCounts) > 0 {
		fmt.Fprintf(w, "  Paths:      %s\n", formatSortedCounts(s.PathCounts))
	}
	fmt.Fprintf(w, "  Transfers:  %d total, %.2f MB/s (raw %s, wire %s, saved %.1f%%)\n",
		s.TransferCount, s.ThroughputMBps, formatByteCount(s.BytesRaw), formatByteCount(s.BytesWire), s.CompressionSavingsPct)
	if up.Count > 0 {
		fmt.Fprintf(w, "    Upload:   %d transfers, %.2f MB/s (raw %s, wire %s, saved %.1f%%)\n",
			up.Count, up.ThroughputMBps, formatByteCount(up.BytesRaw), formatByteCount(up.BytesWire), up.CompressionSavingsPct)
	}
	if down.Count > 0 {
		fmt.Fprintf(w, "    Download: %d transfers, %.2f MB/s (raw %s, wire %s, saved %.1f%%)\n",
			down.Count, down.ThroughputMBps, formatByteCount(down.BytesRaw), formatByteCount(down.BytesWire), down.CompressionSavingsPct)
	}

	fmt.Fprintln(w, "  Latencies (ms):")
	printLatencyRow(w, "dial_ms", s.DialMS)
	printLatencyRow(w, "tls_ms", s.TLSMS)
	printLatencyRow(w, "first_byte_ms", s.FirstByteMS)
	printLatencyRow(w, "p50_chunk_ms", s.P50ChunkMS)
	printLatencyRow(w, "p95_chunk_ms", s.P95ChunkMS)

	fmt.Fprintf(w, "  Hedges:     sent=%d won=%d win_rate=%.1f%%  retries=%d lane_resets=%d\n",
		s.HedgeSent, s.HedgeWon, s.HedgeWinRatePct, s.RetryCount, s.LaneResets)
	if s.LANAttempted > 0 {
		fmt.Fprintf(w, "  LAN direct: attempted=%d ok=%d success_rate=%.1f%%\n",
			s.LANAttempted, s.LANOK, s.LANSuccessRatePct)
	}
	fmt.Fprintf(w, "  Reconnects: %d", s.TotalReconnects)
	if len(s.ReconnectCounts) > 0 {
		fmt.Fprintf(w, " (%s)", formatSortedCounts(s.ReconnectCounts))
	}
	fmt.Fprintln(w)
	if len(s.ErrorBreakdown) > 0 {
		fmt.Fprintf(w, "  Errors:     %s\n", formatSortedCounts(s.ErrorBreakdown))
	}
}

func printStatsComparison(w io.Writer, windowLabel, compareRef, mode string, c metrics.StatsComparison) {
	fmt.Fprintf(w, "wanctl stats compare (current=%s vs %s=%s)\n", windowLabel, mode, compareRef)
	fmt.Fprintln(w, "------------------------------------------------------------------------")
	fmt.Fprintf(w, "  %-22s %12s %12s %14s\n", "Metric", "Baseline", "Current", "Delta")
	fmt.Fprintf(w, "  %-22s %12d %12d %+14d\n", "Total events", c.Baseline.TotalEvents, c.Current.TotalEvents, c.Current.TotalEvents-c.Baseline.TotalEvents)
	fmt.Fprintf(w, "  %-22s %10.2f/s %10.2f/s %+10.2f (%+.1f%%)\n",
		"Throughput (MB/s)", c.Baseline.ThroughputMBps, c.Current.ThroughputMBps, c.ThroughputDeltaMBps, c.ThroughputSpeedupPct)
	fmt.Fprintf(w, "  %-22s %12s %12s %+14s\n",
		"Wire bytes", formatByteCount(c.Baseline.BytesWire), formatByteCount(c.Current.BytesWire), formatSignedBytes(c.BytesWireDelta))
	fmt.Fprintf(w, "  %-22s %11.1f%% %11.1f%% %+13.1f%%\n",
		"Compression savings", c.Baseline.CompressionSavingsPct, c.Current.CompressionSavingsPct, c.CompressionSavingsDelta)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "Dial P50", c.Baseline.DialMS.P50MS, c.Current.DialMS.P50MS, c.DialP50DeltaMS)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "Dial P95", c.Baseline.DialMS.P95MS, c.Current.DialMS.P95MS, c.DialP95DeltaMS)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "TLS P50", c.Baseline.TLSMS.P50MS, c.Current.TLSMS.P50MS, c.TLSP50DeltaMS)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "TLS P95", c.Baseline.TLSMS.P95MS, c.Current.TLSMS.P95MS, c.TLSP95DeltaMS)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "FirstByte P50", c.Baseline.FirstByteMS.P50MS, c.Current.FirstByteMS.P50MS, c.FirstByteP50DeltaMS)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "FirstByte P95", c.Baseline.FirstByteMS.P95MS, c.Current.FirstByteMS.P95MS, c.FirstByteP95DeltaMS)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "Chunk P50", c.Baseline.P50ChunkMS.P50MS, c.Current.P50ChunkMS.P50MS, c.ChunkP50DeltaMS)
	fmt.Fprintf(w, "  %-22s %10d ms %10d ms %+11d ms\n", "Chunk P95", c.Baseline.P95ChunkMS.P95MS, c.Current.P95ChunkMS.P95MS, c.ChunkP95DeltaMS)
	fmt.Fprintf(w, "  %-22s %11.1f%% %11.1f%% %+13.1f%%\n",
		"Hedge win rate", c.Baseline.HedgeWinRatePct, c.Current.HedgeWinRatePct, c.HedgeWinRateDeltaPct)
	fmt.Fprintf(w, "  %-22s %12d %12d %+14d\n", "Session errors", c.Baseline.SessionErr, c.Current.SessionErr, c.SessionErrDelta)
	fmt.Fprintf(w, "  %-22s %12d %12d %+14d\n", "Reconnects", c.Baseline.TotalReconnects, c.Current.TotalReconnects, c.ReconnectDelta)
}

func printLatencyRow(w io.Writer, name string, l metrics.LatencySummary) {
	if l.Count == 0 {
		fmt.Fprintf(w, "    %-15s (no samples)\n", name)
		return
	}
	fmt.Fprintf(w, "    %-15s p50=%d  p95=%d  max=%d  (n=%d)\n", name, l.P50MS, l.P95MS, l.MaxMS, l.Count)
}

func formatSortedCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func formatByteCount(b int64) string {
	neg := b < 0
	if neg {
		b = -b
	}
	var s string
	switch {
	case b >= 1<<30:
		s = fmt.Sprintf("%.2f GiB", float64(b)/(1<<30))
	case b >= 1<<20:
		s = fmt.Sprintf("%.2f MiB", float64(b)/(1<<20))
	case b >= 1<<10:
		s = fmt.Sprintf("%.1f KiB", float64(b)/(1<<10))
	default:
		s = fmt.Sprintf("%d B", b)
	}
	if neg {
		return "-" + s
	}
	return s
}

func formatSignedBytes(b int64) string {
	if b > 0 {
		return "+" + formatByteCount(b)
	}
	return formatByteCount(b)
}
