package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"wanctl/internal/metrics"
)

var _ TelemetryStore = (*PGStore)(nil)

type telemetryHourlyKey struct {
	bucketHour time.Time
	grp        string
	path       string
	dir        string
	relayID    string
	errCode    string
}

type telemetryHourlyDelta struct {
	key          telemetryHourlyKey
	count        int64
	okCount      int64
	bytesRaw     int64
	bytesWire    int64
	durationMS   int64
	hedgeSent    int64
	hedgeWon     int64
	lanAttempted int64
	lanOK        int64
}

// IngestTelemetry stores validated telemetry events idempotently keyed by
// (namespace, event_id) and rolls up ONLY newly inserted events into telemetry_hourly.
func (p *PGStore) IngestTelemetry(ctx context.Context, namespace, deviceID string, events []metrics.Event) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	return withTxValueContext(ctx, p, func(tx *sql.Tx) (int, error) {
		evStmt, err := tx.PrepareContext(ctx,
			`INSERT INTO telemetry_events
			    (namespace, event_id, device_id, ts, grp, path, dir, os, ver, relay_id, err_stage, err_code, payload)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb)
			 ON CONFLICT (namespace, event_id) DO NOTHING
			 RETURNING 1`,
		)
		if err != nil {
			return 0, err
		}
		defer evStmt.Close()

		deltas := map[telemetryHourlyKey]*telemetryHourlyDelta{}
		inserted := 0

		for _, ev := range events {
			payload, err := json.Marshal(ev)
			if err != nil {
				return 0, err
			}
			ts := ev.TS.UTC()
			path := ev.Path()
			dir := ev.Dir()
			relayID := ev.RelayID()
			errStage := ev.ErrStage()
			errCode := ev.ErrCode()

			var one int
			err = evStmt.QueryRowContext(
				ctx,
				namespace,
				ev.ID,
				deviceID,
				ts,
				ev.Group,
				path,
				dir,
				ev.OS,
				ev.Ver,
				relayID,
				errStage,
				errCode,
				string(payload),
			).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				continue // duplicate (namespace, event_id): do not double-count hourly rollup
			}
			if err != nil {
				return 0, err
			}
			inserted++

			key := telemetryHourlyKey{
				bucketHour: ts.Truncate(time.Hour),
				grp:        ev.Group,
				path:       path,
				dir:        dir,
				relayID:    relayID,
				errCode:    errCode,
			}
			d := deltas[key]
			if d == nil {
				d = &telemetryHourlyDelta{key: key}
				deltas[key] = d
			}
			d.count++
			if ev.IsOK() {
				d.okCount++
			}
			if ev.Group == metrics.GroupTransfer && ev.Transfer != nil {
				d.bytesRaw += ev.Transfer.BytesRaw
				d.bytesWire += ev.Transfer.BytesWire
				d.durationMS += ev.Transfer.DurationMS
				d.hedgeSent += int64(ev.Transfer.HedgeSent)
				d.hedgeWon += int64(ev.Transfer.HedgeWon)
			}
			if ev.Group == metrics.GroupRouting && ev.Routing != nil && ev.Routing.LANAttempted {
				d.lanAttempted++
				if ev.Routing.LANOK {
					d.lanOK++
				}
			}
		}

		if len(deltas) == 0 {
			return inserted, nil
		}

		keys := make([]telemetryHourlyKey, 0, len(deltas))
		for k := range deltas {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			a, b := keys[i], keys[j]
			if !a.bucketHour.Equal(b.bucketHour) {
				return a.bucketHour.Before(b.bucketHour)
			}
			if a.grp != b.grp {
				return a.grp < b.grp
			}
			if a.path != b.path {
				return a.path < b.path
			}
			if a.dir != b.dir {
				return a.dir < b.dir
			}
			if a.relayID != b.relayID {
				return a.relayID < b.relayID
			}
			return a.errCode < b.errCode
		})

		hrStmt, err := tx.PrepareContext(ctx,
			`INSERT INTO telemetry_hourly
			    (bucket_hour, namespace, grp, path, dir, relay_id, err_code,
			     count, ok_count, bytes_raw, bytes_wire, duration_ms_sum,
			     hedge_sent, hedge_won, lan_attempted, lan_ok)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
			 ON CONFLICT (bucket_hour, namespace, grp, path, dir, relay_id, err_code) DO UPDATE
			    SET count = telemetry_hourly.count + EXCLUDED.count,
			        ok_count = telemetry_hourly.ok_count + EXCLUDED.ok_count,
			        bytes_raw = telemetry_hourly.bytes_raw + EXCLUDED.bytes_raw,
			        bytes_wire = telemetry_hourly.bytes_wire + EXCLUDED.bytes_wire,
			        duration_ms_sum = telemetry_hourly.duration_ms_sum + EXCLUDED.duration_ms_sum,
			        hedge_sent = telemetry_hourly.hedge_sent + EXCLUDED.hedge_sent,
			        hedge_won = telemetry_hourly.hedge_won + EXCLUDED.hedge_won,
			        lan_attempted = telemetry_hourly.lan_attempted + EXCLUDED.lan_attempted,
			        lan_ok = telemetry_hourly.lan_ok + EXCLUDED.lan_ok`,
		)
		if err != nil {
			return 0, err
		}
		defer hrStmt.Close()

		for _, k := range keys {
			d := deltas[k]
			if _, err := hrStmt.ExecContext(
				ctx,
				k.bucketHour,
				namespace,
				k.grp,
				k.path,
				k.dir,
				k.relayID,
				k.errCode,
				d.count,
				d.okCount,
				d.bytesRaw,
				d.bytesWire,
				d.durationMS,
				d.hedgeSent,
				d.hedgeWon,
				d.lanAttempted,
				d.lanOK,
			); err != nil {
				return 0, err
			}
		}

		return inserted, nil
	})
}

// GetTelemetryPref reads a namespace's cloud telemetry upload preference.
func (p *PGStore) GetTelemetryPref(ctx context.Context, namespace string) (TelemetryPref, bool, error) {
	var enabled bool
	var updatedAt sql.NullTime
	err := p.db.QueryRowContext(
		ctx,
		`SELECT telemetry_enabled, telemetry_updated_at FROM users WHERE namespace = $1`,
		namespace,
	).Scan(&enabled, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TelemetryPref{Enabled: false}, false, nil
	}
	if err != nil {
		return TelemetryPref{}, false, err
	}
	return TelemetryPref{Enabled: enabled, UpdatedAt: nullTimePtr(updatedAt)}, true, nil
}

// SetTelemetryPref updates a namespace's telemetry preference. When force is false,
// the update only takes effect if updatedAt is >= the stored telemetry_updated_at.
func (p *PGStore) SetTelemetryPref(ctx context.Context, namespace string, enabled bool, updatedAt time.Time, force bool) (TelemetryPref, error) {
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	} else {
		updatedAt = updatedAt.UTC()
	}
	var query string
	if force {
		query = `UPDATE users
		            SET telemetry_enabled = $2,
		                telemetry_updated_at = $3
		          WHERE namespace = $1
		          RETURNING telemetry_enabled, telemetry_updated_at`
	} else {
		query = `UPDATE users
		            SET telemetry_enabled = CASE
		                    WHEN telemetry_updated_at IS NULL OR $3 >= telemetry_updated_at THEN $2
		                    ELSE telemetry_enabled
		                END,
		                telemetry_updated_at = CASE
		                    WHEN telemetry_updated_at IS NULL OR $3 >= telemetry_updated_at THEN $3
		                    ELSE telemetry_updated_at
		                END
		          WHERE namespace = $1
		          RETURNING telemetry_enabled, telemetry_updated_at`
	}
	var outEnabled bool
	var outUpdated sql.NullTime
	err := p.db.QueryRowContext(ctx, query, namespace, enabled, updatedAt).Scan(&outEnabled, &outUpdated)
	if errors.Is(err, sql.ErrNoRows) {
		return TelemetryPref{}, ErrNoSuchUser
	}
	if err != nil {
		return TelemetryPref{}, err
	}
	return TelemetryPref{Enabled: outEnabled, UpdatedAt: nullTimePtr(outUpdated)}, nil
}

// QueryTelemetryMetrics aggregates telemetry_hourly (90d) and telemetry_events (7d)
// for the requested window [since, now], optionally scoped to namespace.
func (p *PGStore) QueryTelemetryMetrics(ctx context.Context, namespace string, since, now time.Time) (TelemetryMetricsReport, error) {
	since = since.UTC()
	now = now.UTC()
	hourlyStart := since.Truncate(time.Hour)

	report := TelemetryMetricsReport{
		StatsSummary: metrics.StatsSummary{
			Since:           since,
			Until:           now,
			ErrorBreakdown:  map[string]int{},
			ReconnectCounts: map[string]int{},
			PathCounts:      map[string]int{},
		},
		Namespace: namespace,
		ByGroup:   map[string]TelemetryGroupStats{},
		ByPath:    map[string]TelemetryPathStats{},
		ByRelay:   map[string]TelemetryRelayStats{},
	}

	hourlyArgs := []any{hourlyStart, now}
	nsClause := ""
	if namespace != "" {
		nsClause = " AND namespace = $3"
		hourlyArgs = append(hourlyArgs, namespace)
	}

	if err := p.db.QueryRowContext(
		ctx,
		`SELECT COUNT(DISTINCT namespace)
		   FROM telemetry_hourly
		  WHERE bucket_hour >= $1 AND bucket_hour <= $2`+nsClause,
		hourlyArgs...,
	).Scan(&report.ActiveNamespaces); err != nil {
		return TelemetryMetricsReport{}, err
	}

	type hourlyRow struct {
		bucketHour   time.Time
		grp          string
		path         string
		dir          string
		relayID      string
		errCode      string
		count        int64
		okCount      int64
		bytesRaw     int64
		bytesWire    int64
		durationMS   int64
		hedgeSent    int64
		hedgeWon     int64
		lanAttempted int64
		lanOK        int64
	}
	hourlyRows, err := scanRowsContext(ctx, p.db, func(r rowScanner) (hourlyRow, error) {
		var row hourlyRow
		err := r.Scan(
			&row.bucketHour, &row.grp, &row.path, &row.dir, &row.relayID, &row.errCode,
			&row.count, &row.okCount, &row.bytesRaw, &row.bytesWire, &row.durationMS,
			&row.hedgeSent, &row.hedgeWon, &row.lanAttempted, &row.lanOK,
		)
		return row, err
	}, `SELECT bucket_hour, grp, path, dir, relay_id, err_code,
	           SUM(count)::bigint, SUM(ok_count)::bigint,
	           SUM(bytes_raw)::bigint, SUM(bytes_wire)::bigint, SUM(duration_ms_sum)::bigint,
	           SUM(hedge_sent)::bigint, SUM(hedge_won)::bigint,
	           SUM(lan_attempted)::bigint, SUM(lan_ok)::bigint
	      FROM telemetry_hourly
	     WHERE bucket_hour >= $1 AND bucket_hour <= $2`+nsClause+`
	     GROUP BY bucket_hour, grp, path, dir, relay_id, err_code
	     ORDER BY bucket_hour ASC`, hourlyArgs...)
	if err != nil {
		return TelemetryMetricsReport{}, err
	}

	seriesByHour := map[time.Time]*TelemetryHourlyBucket{}
	var hourlySummary metrics.StatsSummary
	hourlySummary.ErrorBreakdown = map[string]int{}
	hourlySummary.PathCounts = map[string]int{}

	for _, row := range hourlyRows {
		bh := row.bucketHour.UTC()
		sb := seriesByHour[bh]
		if sb == nil {
			sb = &TelemetryHourlyBucket{BucketHour: bh}
			seriesByHour[bh] = sb
		}
		sb.Count += row.count
		sb.OKCount += row.okCount
		sb.BytesRaw += row.bytesRaw
		sb.BytesWire += row.bytesWire
		sb.DurationMS += row.durationMS

		gs := report.ByGroup[row.grp]
		gs.Count += row.count
		gs.OKCount += row.okCount
		gs.BytesRaw += row.bytesRaw
		gs.BytesWire += row.bytesWire
		gs.DurationMS += row.durationMS
		gs.HedgeSent += row.hedgeSent
		gs.HedgeWon += row.hedgeWon
		gs.LANAttempted += row.lanAttempted
		gs.LANOK += row.lanOK
		report.ByGroup[row.grp] = gs

		if row.path != "" {
			ps := report.ByPath[row.path]
			ps.Count += row.count
			ps.OKCount += row.okCount
			ps.BytesRaw += row.bytesRaw
			ps.BytesWire += row.bytesWire
			ps.DurationMS += row.durationMS
			report.ByPath[row.path] = ps
			hourlySummary.PathCounts[row.path] += int(row.count)
		}
		if row.relayID != "" {
			rs := report.ByRelay[row.relayID]
			rs.Count += row.count
			rs.OKCount += row.okCount
			rs.LANAttempted += row.lanAttempted
			rs.LANOK += row.lanOK
			report.ByRelay[row.relayID] = rs
		}

		hourlySummary.TotalEvents += int(row.count)
		switch row.grp {
		case metrics.GroupSession:
			hourlySummary.SessionCount += int(row.count)
			hourlySummary.SessionOK += int(row.okCount)
			hourlySummary.SessionErr += int(row.count - row.okCount)
			if errCount := int(row.count - row.okCount); errCount > 0 {
				code := row.errCode
				if code == "" {
					code = "unknown"
				}
				hourlySummary.ErrorBreakdown[code] += errCount
			}
		case metrics.GroupTransfer:
			hourlySummary.TransferCount += int(row.count)
			hourlySummary.BytesRaw += row.bytesRaw
			hourlySummary.BytesWire += row.bytesWire
			hourlySummary.TransferDurationMS += row.durationMS
			hourlySummary.HedgeSent += int(row.hedgeSent)
			hourlySummary.HedgeWon += int(row.hedgeWon)
		case metrics.GroupRouting:
			hourlySummary.LANAttempted += int(row.lanAttempted)
			hourlySummary.LANOK += int(row.lanOK)
		}
	}

	if len(seriesByHour) > 0 {
		hours := make([]time.Time, 0, len(seriesByHour))
		for h := range seriesByHour {
			hours = append(hours, h)
		}
		sort.Slice(hours, func(i, j int) bool { return hours[i].Before(hours[j]) })
		report.Series = make([]TelemetryHourlyBucket, 0, len(hours))
		for _, h := range hours {
			report.Series = append(report.Series, *seriesByHour[h])
		}
	}

	rawArgs := []any{since, now}
	if namespace != "" {
		rawArgs = append(rawArgs, namespace)
	}

	var (
		rawTotal, rawSessCount, rawSessOK, rawSessErr, rawTransferCount int64
		rawBytesRaw, rawBytesWire, rawTransferDur, rawRetryCount        int64
		rawHedgeSent, rawHedgeWon, rawLaneResets                        int64
		rawLANAttempted, rawLANOK                                       int64
		dialCnt, dialP50, dialP95, dialMax                              int64
		tlsCnt, tlsP50, tlsP95, tlsMax                                  int64
		fbCnt, fbP50, fbP95, fbMax                                      int64
		chunkCnt, p50ChunkP50, p50ChunkP95, p50ChunkMax                 int64
		p95ChunkP50, p95ChunkP95, p95ChunkMax                           int64
	)
	err = p.db.QueryRowContext(
		ctx,
		`SELECT
		    COUNT(*)::bigint,
		    COUNT(*) FILTER (WHERE grp = 'session')::bigint,
		    COUNT(*) FILTER (WHERE grp = 'session' AND err_stage = '' AND err_code = '')::bigint,
		    COUNT(*) FILTER (WHERE grp = 'session' AND (err_stage <> '' OR err_code <> ''))::bigint,
		    COUNT(*) FILTER (WHERE grp = 'transfer')::bigint,
		    COALESCE(SUM((payload->'transfer'->>'bytes_raw')::bigint) FILTER (WHERE grp = 'transfer'), 0)::bigint,
		    COALESCE(SUM((payload->'transfer'->>'bytes_wire')::bigint) FILTER (WHERE grp = 'transfer'), 0)::bigint,
		    COALESCE(SUM((payload->'transfer'->>'duration_ms')::bigint) FILTER (WHERE grp = 'transfer'), 0)::bigint,
		    COALESCE(SUM((payload->'transfer'->>'retry_count')::bigint) FILTER (WHERE grp = 'transfer'), 0)::bigint,
		    COALESCE(SUM((payload->'transfer'->>'hedge_sent')::bigint) FILTER (WHERE grp = 'transfer'), 0)::bigint,
		    COALESCE(SUM((payload->'transfer'->>'hedge_won')::bigint) FILTER (WHERE grp = 'transfer'), 0)::bigint,
		    COALESCE(SUM((payload->'transfer'->>'lane_resets')::bigint) FILTER (WHERE grp = 'transfer'), 0)::bigint,
		    COUNT(*) FILTER (WHERE grp = 'routing' AND COALESCE((payload->'routing'->>'lan_attempted')::boolean, false))::bigint,
		    COUNT(*) FILTER (WHERE grp = 'routing' AND COALESCE((payload->'routing'->>'lan_attempted')::boolean, false) AND COALESCE((payload->'routing'->>'lan_ok')::boolean, false))::bigint,
		    COUNT(*) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'dial', 'tls', 'hello', 'rpc'))::bigint,
		    COALESCE(percentile_disc(0.50) WITHIN GROUP (ORDER BY COALESCE((payload->'session'->>'dial_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'dial', 'tls', 'hello', 'rpc')), 0)::bigint,
		    COALESCE(percentile_disc(0.95) WITHIN GROUP (ORDER BY COALESCE((payload->'session'->>'dial_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'dial', 'tls', 'hello', 'rpc')), 0)::bigint,
		    COALESCE(MAX(COALESCE((payload->'session'->>'dial_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'dial', 'tls', 'hello', 'rpc')), 0)::bigint,
		    COUNT(*) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'tls', 'hello', 'rpc'))::bigint,
		    COALESCE(percentile_disc(0.50) WITHIN GROUP (ORDER BY COALESCE((payload->'session'->>'tls_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'tls', 'hello', 'rpc')), 0)::bigint,
		    COALESCE(percentile_disc(0.95) WITHIN GROUP (ORDER BY COALESCE((payload->'session'->>'tls_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'tls', 'hello', 'rpc')), 0)::bigint,
		    COALESCE(MAX(COALESCE((payload->'session'->>'tls_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND NOT COALESCE((payload->'session'->>'pool_hit')::boolean, false) AND err_stage IN ('', 'tls', 'hello', 'rpc')), 0)::bigint,
		    COUNT(*) FILTER (WHERE grp = 'session' AND (err_stage = '' OR COALESCE((payload->'session'->>'first_byte_ms')::bigint, 0) > 0))::bigint,
		    COALESCE(percentile_disc(0.50) WITHIN GROUP (ORDER BY COALESCE((payload->'session'->>'first_byte_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND (err_stage = '' OR COALESCE((payload->'session'->>'first_byte_ms')::bigint, 0) > 0)), 0)::bigint,
		    COALESCE(percentile_disc(0.95) WITHIN GROUP (ORDER BY COALESCE((payload->'session'->>'first_byte_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND (err_stage = '' OR COALESCE((payload->'session'->>'first_byte_ms')::bigint, 0) > 0)), 0)::bigint,
		    COALESCE(MAX(COALESCE((payload->'session'->>'first_byte_ms')::bigint, 0)) FILTER (WHERE grp = 'session' AND (err_stage = '' OR COALESCE((payload->'session'->>'first_byte_ms')::bigint, 0) > 0)), 0)::bigint,
		    COUNT(*) FILTER (WHERE grp = 'transfer' AND (COALESCE((payload->'transfer'->>'chunk_count')::int, 0) > 0 OR COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0) > 0 OR COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0) > 0))::bigint,
		    COALESCE(percentile_disc(0.50) WITHIN GROUP (ORDER BY COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0)) FILTER (WHERE grp = 'transfer' AND (COALESCE((payload->'transfer'->>'chunk_count')::int, 0) > 0 OR COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0) > 0 OR COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0) > 0)), 0)::bigint,
		    COALESCE(percentile_disc(0.95) WITHIN GROUP (ORDER BY COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0)) FILTER (WHERE grp = 'transfer' AND (COALESCE((payload->'transfer'->>'chunk_count')::int, 0) > 0 OR COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0) > 0 OR COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0) > 0)), 0)::bigint,
		    COALESCE(MAX(COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0)) FILTER (WHERE grp = 'transfer' AND (COALESCE((payload->'transfer'->>'chunk_count')::int, 0) > 0 OR COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0) > 0 OR COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0) > 0)), 0)::bigint,
		    COALESCE(percentile_disc(0.50) WITHIN GROUP (ORDER BY COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0)) FILTER (WHERE grp = 'transfer' AND (COALESCE((payload->'transfer'->>'chunk_count')::int, 0) > 0 OR COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0) > 0 OR COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0) > 0)), 0)::bigint,
		    COALESCE(percentile_disc(0.95) WITHIN GROUP (ORDER BY COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0)) FILTER (WHERE grp = 'transfer' AND (COALESCE((payload->'transfer'->>'chunk_count')::int, 0) > 0 OR COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0) > 0 OR COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0) > 0)), 0)::bigint,
		    COALESCE(MAX(COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0)) FILTER (WHERE grp = 'transfer' AND (COALESCE((payload->'transfer'->>'chunk_count')::int, 0) > 0 OR COALESCE((payload->'transfer'->>'p50_chunk_ms')::bigint, 0) > 0 OR COALESCE((payload->'transfer'->>'p95_chunk_ms')::bigint, 0) > 0)), 0)::bigint
		   FROM telemetry_events
		  WHERE ts >= $1 AND ts <= $2`+nsClause,
		rawArgs...,
	).Scan(
		&rawTotal, &rawSessCount, &rawSessOK, &rawSessErr, &rawTransferCount,
		&rawBytesRaw, &rawBytesWire, &rawTransferDur, &rawRetryCount,
		&rawHedgeSent, &rawHedgeWon, &rawLaneResets, &rawLANAttempted, &rawLANOK,
		&dialCnt, &dialP50, &dialP95, &dialMax,
		&tlsCnt, &tlsP50, &tlsP95, &tlsMax,
		&fbCnt, &fbP50, &fbP95, &fbMax,
		&chunkCnt, &p50ChunkP50, &p50ChunkP95, &p50ChunkMax,
		&p95ChunkP50, &p95ChunkP95, &p95ChunkMax,
	)
	if err != nil {
		return TelemetryMetricsReport{}, err
	}

	report.DialMS = metrics.LatencySummary{Count: int(dialCnt), P50MS: dialP50, P95MS: dialP95, MaxMS: dialMax}
	report.TLSMS = metrics.LatencySummary{Count: int(tlsCnt), P50MS: tlsP50, P95MS: tlsP95, MaxMS: tlsMax}
	report.FirstByteMS = metrics.LatencySummary{Count: int(fbCnt), P50MS: fbP50, P95MS: fbP95, MaxMS: fbMax}
	report.P50ChunkMS = metrics.LatencySummary{Count: int(chunkCnt), P50MS: p50ChunkP50, P95MS: p50ChunkP95, MaxMS: p50ChunkMax}
	report.P95ChunkMS = metrics.LatencySummary{Count: int(chunkCnt), P50MS: p95ChunkP50, P95MS: p95ChunkP95, MaxMS: p95ChunkMax}
	report.RetryCount = int(rawRetryCount)
	report.LaneResets = int(rawLaneResets)

	type keyCount struct {
		key   string
		count int64
	}
	reconnRows, err := scanRowsContext(ctx, p.db, func(r rowScanner) (keyCount, error) {
		var kc keyCount
		return kc, r.Scan(&kc.key, &kc.count)
	}, `SELECT COALESCE(payload->'lifecycle'->>'reconnect_reason', ''), COUNT(*)::bigint
	      FROM telemetry_events
	     WHERE ts >= $1 AND ts <= $2`+nsClause+`
	       AND grp = 'lifecycle'
	       AND COALESCE(payload->'lifecycle'->>'reconnect_reason', '') <> ''
	     GROUP BY 1`, rawArgs...)
	if err != nil {
		return TelemetryMetricsReport{}, err
	}
	for _, kc := range reconnRows {
		report.ReconnectCounts[kc.key] = int(kc.count)
		report.TotalReconnects += int(kc.count)
	}

	useRawTotals := !since.Before(now.Add(-telemetryRetentionEvents)) && rawTotal > 0
	if useRawTotals {
		report.TotalEvents = int(rawTotal)
		report.SessionCount = int(rawSessCount)
		report.SessionOK = int(rawSessOK)
		report.SessionErr = int(rawSessErr)
		report.TransferCount = int(rawTransferCount)
		report.BytesRaw = rawBytesRaw
		report.BytesWire = rawBytesWire
		report.TransferDurationMS = rawTransferDur
		report.HedgeSent = int(rawHedgeSent)
		report.HedgeWon = int(rawHedgeWon)
		report.LANAttempted = int(rawLANAttempted)
		report.LANOK = int(rawLANOK)

		errRows, err := scanRowsContext(ctx, p.db, func(r rowScanner) (keyCount, error) {
			var kc keyCount
			return kc, r.Scan(&kc.key, &kc.count)
		}, `SELECT CASE WHEN err_code <> '' THEN err_code ELSE 'unknown' END, COUNT(*)::bigint
		      FROM telemetry_events
		     WHERE ts >= $1 AND ts <= $2`+nsClause+`
		       AND grp = 'session' AND (err_stage <> '' OR err_code <> '')
		     GROUP BY 1`, rawArgs...)
		if err != nil {
			return TelemetryMetricsReport{}, err
		}
		for _, kc := range errRows {
			report.ErrorBreakdown[kc.key] = int(kc.count)
		}

		pathRows, err := scanRowsContext(ctx, p.db, func(r rowScanner) (keyCount, error) {
			var kc keyCount
			return kc, r.Scan(&kc.key, &kc.count)
		}, `SELECT path, COUNT(*)::bigint
		      FROM telemetry_events
		     WHERE ts >= $1 AND ts <= $2`+nsClause+`
		       AND grp IN ('session', 'transfer') AND path <> ''
		     GROUP BY 1`, rawArgs...)
		if err != nil {
			return TelemetryMetricsReport{}, err
		}
		for _, kc := range pathRows {
			report.PathCounts[kc.key] = int(kc.count)
		}
	} else {
		report.TotalEvents = hourlySummary.TotalEvents
		report.SessionCount = hourlySummary.SessionCount
		report.SessionOK = hourlySummary.SessionOK
		report.SessionErr = hourlySummary.SessionErr
		report.TransferCount = hourlySummary.TransferCount
		report.BytesRaw = hourlySummary.BytesRaw
		report.BytesWire = hourlySummary.BytesWire
		report.TransferDurationMS = hourlySummary.TransferDurationMS
		report.HedgeSent = hourlySummary.HedgeSent
		report.HedgeWon = hourlySummary.HedgeWon
		report.LANAttempted = hourlySummary.LANAttempted
		report.LANOK = hourlySummary.LANOK
		report.ErrorBreakdown = hourlySummary.ErrorBreakdown
		report.PathCounts = hourlySummary.PathCounts
	}

	if report.TransferDurationMS > 0 && report.BytesRaw > 0 {
		report.ThroughputMBps = float64(report.BytesRaw) / (1000.0 * float64(report.TransferDurationMS))
	}
	if report.BytesRaw > 0 {
		report.CompressionSavingsPct = float64(report.BytesRaw-report.BytesWire) / float64(report.BytesRaw) * 100.0
	}
	if report.HedgeSent > 0 {
		report.HedgeWinRatePct = float64(report.HedgeWon) / float64(report.HedgeSent) * 100.0
	}
	if report.LANAttempted > 0 {
		report.LANSuccessRatePct = float64(report.LANOK) / float64(report.LANAttempted) * 100.0
	}

	if len(report.ErrorBreakdown) == 0 {
		report.ErrorBreakdown = nil
	}
	if len(report.ReconnectCounts) == 0 {
		report.ReconnectCounts = nil
	}
	if len(report.PathCounts) == 0 {
		report.PathCounts = nil
	}
	if len(report.ByGroup) == 0 {
		report.ByGroup = nil
	}
	if len(report.ByPath) == 0 {
		report.ByPath = nil
	}
	if len(report.ByRelay) == 0 {
		report.ByRelay = nil
	}
	return report, nil
}

// SweepTelemetryRetention deletes raw telemetry_events older than 7 days and
// telemetry_hourly buckets older than 90 days relative to now.
func (p *PGStore) SweepTelemetryRetention(ctx context.Context, now time.Time) (int64, int64, error) {
	now = now.UTC()
	eventsCutoff := now.Add(-telemetryRetentionEvents)
	hourlyCutoff := now.Add(-telemetryRetentionHourly)

	evRes, err := p.db.ExecContext(ctx, `DELETE FROM telemetry_events WHERE ts < $1`, eventsCutoff)
	if err != nil {
		return 0, 0, err
	}
	eventsDeleted, err := evRes.RowsAffected()
	if err != nil {
		return 0, 0, err
	}

	hrRes, err := p.db.ExecContext(ctx, `DELETE FROM telemetry_hourly WHERE bucket_hour < $1`, hourlyCutoff)
	if err != nil {
		return eventsDeleted, 0, err
	}
	hourlyDeleted, err := hrRes.RowsAffected()
	if err != nil {
		return eventsDeleted, 0, err
	}
	return eventsDeleted, hourlyDeleted, nil
}
