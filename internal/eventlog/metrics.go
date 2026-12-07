package eventlog

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"wanctl/internal/apppaths"
	"wanctl/internal/metrics"
)

const (
	metricsFileName    = "metrics.jsonl"
	metricsLockName    = "metrics.lock"
	metricsCursorName  = "metrics.cursor"
	maxCursorRecentIDs = 2048
)

// MetricsCursor tracks the high-water timestamp and bounded recent event IDs
// already uploaded to the relay, enabling idempotent backlog uploads.
type MetricsCursor struct {
	LastUploadedTS time.Time `json:"last_uploaded_ts"`
	RecentIDs      []string  `json:"recent_ids,omitempty"`
}

// MetricsStore persists privacy-safe telemetry events in rotating JSONL segments
// (<config>/logs/metrics.jsonl{,.1,.2,.3}) under a cross-process file lock.
type MetricsStore struct {
	mu          sync.Mutex
	path        string
	lockPath    string
	cursorPath  string
	maxBytes    int64
	backupCount int
	lastAutoTS  time.Time
}

// OpenMetrics opens the metrics store under <config>/logs/.
func OpenMetrics() (*MetricsStore, error) {
	dir, err := apppaths.ConfigDir()
	if err != nil {
		return nil, err
	}
	return OpenMetricsAt(filepath.Join(dir, "logs"))
}

// OpenMetricsAt opens a metrics store in the specified directory (created 0o700).
func OpenMetricsAt(logDir string) (*MetricsStore, error) {
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return nil, err
	}
	return &MetricsStore{
		path:        filepath.Join(logDir, metricsFileName),
		lockPath:    filepath.Join(logDir, metricsLockName),
		cursorPath:  filepath.Join(logDir, metricsCursorName),
		maxBytes:    defaultMaxBytes,
		backupCount: defaultBackupCount,
	}, nil
}

// Path returns the active metrics.jsonl path.
func (s *MetricsStore) Path() string { return s.path }

// CursorPath returns the metrics.cursor path.
func (s *MetricsStore) CursorPath() string { return s.cursorPath }

// LockPath returns the metrics.lock path.
func (s *MetricsStore) LockPath() string { return s.lockPath }

func (s *MetricsStore) withLock(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	f, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := lockMetricsFile(f); err != nil {
		return err
	}
	defer unlockMetricsFile(f)

	return fn()
}

// AppendMetric sanitizes/validates ev and appends it to metrics.jsonl, rotating
// segments before exceeding maxBytes (1 MiB x 4 files <= 4 MiB total).
func (s *MetricsStore) AppendMetric(ev metrics.Event) error {
	tsZero := ev.TS.IsZero()
	if tsZero {
		ev.TS = time.Now().UTC()
	}
	clean, err := metrics.SanitizeEvent(ev)
	if err != nil {
		return err
	}

	return s.withLock(func() error {
		cur, err := s.readCursorLocked()
		if err != nil {
			return err
		}
		if tsZero {
			ts := time.Now().UTC()
			if !cur.LastUploadedTS.IsZero() && ts.Before(cur.LastUploadedTS) {
				ts = cur.LastUploadedTS
			}
			if !s.lastAutoTS.IsZero() && ts.Before(s.lastAutoTS) {
				ts = s.lastAutoTS
			}
			s.lastAutoTS = ts
			clean.TS = ts
		} else if !cur.LastUploadedTS.IsZero() && clean.TS.Before(cur.LastUploadedTS) {
			// Out-of-order caller timestamp older than the cursor high-water mark:
			// roll back LastUploadedTS while keeping RecentIDs so the new event is
			// not silently skipped and already-uploaded events stay deduplicated.
			cur.LastUploadedTS = clean.TS
			if err := s.writeCursorLocked(cur); err != nil {
				return err
			}
		}

		b, err := json.Marshal(clean)
		if err != nil {
			return err
		}
		line := append(b, '\n')

		if err := s.rotateIfNeededLocked(int64(len(line))); err != nil {
			return err
		}
		f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := f.Chmod(0o600); err != nil {
			return err
		}
		_, err = f.Write(line)
		return err
	})
}

func (s *MetricsStore) rotateIfNeededLocked(incoming int64) error {
	if s.maxBytes <= 0 {
		return nil
	}
	info, err := os.Stat(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Size() == 0 || info.Size()+incoming <= s.maxBytes {
		return nil
	}
	if s.backupCount <= 0 {
		return os.Remove(s.path)
	}
	if err := os.Remove(s.path + "." + strconv.Itoa(s.backupCount)); err != nil && !os.IsNotExist(err) {
		return err
	}
	for i := s.backupCount - 1; i >= 1; i-- {
		src := s.path + "." + strconv.Itoa(i)
		dst := s.path + "." + strconv.Itoa(i+1)
		if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(src, dst); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Rename(s.path, s.path+".1")
}

func (s *MetricsStore) segmentPaths() []string {
	paths := make([]string, 0, s.backupCount+1)
	for i := s.backupCount; i >= 1; i-- {
		paths = append(paths, s.path+"."+strconv.Itoa(i))
	}
	paths = append(paths, s.path)
	return paths
}

func (s *MetricsStore) readAllLocked(since time.Time) ([]metrics.Event, error) {
	var out []metrics.Event
	for _, path := range s.segmentPaths() {
		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return out, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev metrics.Event
			if json.Unmarshal(sc.Bytes(), &ev) != nil {
				continue
			}
			ev.TS = ev.TS.UTC()
			if !since.IsZero() && ev.TS.Before(since) {
				continue
			}
			out = append(out, ev)
		}
		scanErr := sc.Err()
		closeErr := f.Close()
		if scanErr != nil {
			return out, scanErr
		}
		if closeErr != nil {
			return out, closeErr
		}
	}
	return out, nil
}

// ReadMetrics returns all recorded metrics at or after since across rotated
// segments (.3..1) and active metrics.jsonl, ordered oldest-first.
func (s *MetricsStore) ReadMetrics(since time.Time) ([]metrics.Event, error) {
	if !since.IsZero() {
		since = since.UTC()
	}
	var out []metrics.Event
	err := s.withLock(func() error {
		var readErr error
		out, readErr = s.readAllLocked(since)
		return readErr
	})
	return out, err
}

// Stats reads metrics since `since` and computes a StatsSummary at `now`.
func (s *MetricsStore) Stats(since time.Time, now time.Time) (metrics.StatsSummary, error) {
	events, err := s.ReadMetrics(since)
	if err != nil {
		return metrics.StatsSummary{}, err
	}
	return metrics.ComputeStats(events, since, now), nil
}

func (s *MetricsStore) readCursorLocked() (MetricsCursor, error) {
	data, err := os.ReadFile(s.cursorPath)
	if err != nil {
		if os.IsNotExist(err) {
			return MetricsCursor{}, nil
		}
		return MetricsCursor{}, err
	}
	if len(data) == 0 {
		return MetricsCursor{}, nil
	}
	var cur MetricsCursor
	if err := json.Unmarshal(data, &cur); err != nil {
		return MetricsCursor{}, err
	}
	if !cur.LastUploadedTS.IsZero() {
		cur.LastUploadedTS = cur.LastUploadedTS.UTC()
	}
	return cur, nil
}

func (s *MetricsStore) writeCursorLocked(cur MetricsCursor) error {
	data, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(s.cursorPath), "metrics.cursor.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.cursorPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ReadCursor returns the persisted upload cursor (zero value if none exists yet).
func (s *MetricsStore) ReadCursor() (MetricsCursor, error) {
	var cur MetricsCursor
	err := s.withLock(func() error {
		var readErr error
		cur, readErr = s.readCursorLocked()
		return readErr
	})
	return cur, err
}

// ReadPendingMetrics returns up to limit oldest events not yet marked uploaded
// in metrics.cursor. When limit <= 0, all pending events are returned.
func (s *MetricsStore) ReadPendingMetrics(limit int) ([]metrics.Event, error) {
	var pending []metrics.Event
	err := s.withLock(func() error {
		cur, err := s.readCursorLocked()
		if err != nil {
			return err
		}
		seen := make(map[string]struct{}, len(cur.RecentIDs))
		for _, id := range cur.RecentIDs {
			seen[id] = struct{}{}
		}
		events, err := s.readAllLocked(cur.LastUploadedTS)
		if err != nil {
			return err
		}
		for _, ev := range events {
			if _, ok := seen[ev.ID]; ok {
				continue
			}
			pending = append(pending, ev)
			if limit > 0 && len(pending) >= limit {
				break
			}
		}
		return nil
	})
	return pending, err
}

// MarkMetricsUploaded atomically updates metrics.cursor under metrics.lock with
// the newly uploaded event IDs and advances LastUploadedTS without skipping any
// remaining pending events.
func (s *MetricsStore) MarkMetricsUploaded(ids []string, lastTS time.Time) error {
	return s.withLock(func() error {
		cur, err := s.readCursorLocked()
		if err != nil {
			return err
		}
		seen := make(map[string]struct{}, len(cur.RecentIDs)+len(ids))
		merged := make([]string, 0, len(cur.RecentIDs)+len(ids))
		for _, id := range cur.RecentIDs {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				merged = append(merged, id)
			}
		}
		for _, id := range ids {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				merged = append(merged, id)
			}
		}

		events, err := s.readAllLocked(cur.LastUploadedTS)
		if err != nil {
			return err
		}
		var (
			hasPending    bool
			minPendingTS  time.Time
			maxUploadedTS = cur.LastUploadedTS
			eventTSByID   = make(map[string]time.Time, len(events))
		)
		for _, ev := range events {
			eventTSByID[ev.ID] = ev.TS
			if _, ok := seen[ev.ID]; ok {
				if ev.TS.After(maxUploadedTS) {
					maxUploadedTS = ev.TS
				}
			} else if !hasPending || ev.TS.Before(minPendingTS) {
				minPendingTS = ev.TS
				hasPending = true
			}
		}

		nextLastTS := cur.LastUploadedTS
		if !lastTS.IsZero() && lastTS.UTC().After(nextLastTS) {
			nextLastTS = lastTS.UTC()
		}
		if maxUploadedTS.After(nextLastTS) {
			nextLastTS = maxUploadedTS
		}
		if hasPending && nextLastTS.After(minPendingTS) {
			nextLastTS = minPendingTS
		}

		// Retain all uploaded IDs whose on-disk events have TS >= nextLastTS,
		// pruning IDs strictly older than nextLastTS, and cap at maxCursorRecentIDs.
		var keep []string
		for _, id := range merged {
			if ts, inStore := eventTSByID[id]; inStore && !nextLastTS.IsZero() && ts.Before(nextLastTS) {
				continue
			}
			keep = append(keep, id)
		}
		if len(keep) > maxCursorRecentIDs {
			mustKeep := make([]string, 0, len(keep))
			other := make([]string, 0, len(keep))
			for _, id := range keep {
				if ts, inStore := eventTSByID[id]; inStore && (nextLastTS.IsZero() || !ts.Before(nextLastTS)) {
					mustKeep = append(mustKeep, id)
				} else {
					other = append(other, id)
				}
			}
			if len(mustKeep) >= maxCursorRecentIDs {
				keep = mustKeep[len(mustKeep)-maxCursorRecentIDs:]
			} else {
				rem := maxCursorRecentIDs - len(mustKeep)
				if len(other) > rem {
					other = other[len(other)-rem:]
				}
				keep = append(other, mustKeep...)
			}
		}

		cur.LastUploadedTS = nextLastTS
		cur.RecentIDs = keep
		return s.writeCursorLocked(cur)
	})
}
