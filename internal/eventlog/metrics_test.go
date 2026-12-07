package eventlog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"wanctl/internal/metrics"
)

func sampleSessionEvent(id string, ts time.Time, dialMS int64) metrics.Event {
	return metrics.Event{
		ID:    id,
		TS:    ts,
		Group: metrics.GroupSession,
		Role:  metrics.RoleClient,
		OS:    runtime.GOOS,
		Arch:  runtime.GOARCH,
		Ver:   "v0.31.1",
		Session: &metrics.SessionEvent{
			Path:        metrics.PathRelayHTTP,
			DialMS:      dialMS,
			TLSMS:       20,
			FirstByteMS: 35,
		},
	}
}

func TestMetricsStoreAppendReadRotateAndPermissions(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", cfgDir)

	s, err := OpenMetrics()
	if err != nil {
		t.Fatalf("OpenMetrics: %v", err)
	}
	s.maxBytes = 1024 // small threshold to exercise .1..3 rotation

	base := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	const total = 45
	for i := 0; i < total; i++ {
		ev := sampleSessionEvent(fmt.Sprintf("ev-%03d", i), base.Add(time.Duration(i)*time.Second), int64(10+i))
		if err := s.AppendMetric(ev); err != nil {
			t.Fatalf("AppendMetric(%d): %v", i, err)
		}
	}

	if _, err := os.Stat(s.Path() + ".1"); err != nil {
		t.Fatalf("expected rotated segment .1: %v", err)
	}

	// Verify bounded segment count (active + <= 3 backups) and 0600 permissions.
	matches, err := filepath.Glob(s.Path() + "*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) > 4 {
		t.Fatalf("segment count = %d, want <= 4: %v", len(matches), matches)
	}
	for _, p := range matches {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %#o, want 0600", p, info.Mode().Perm())
		}
		if info.Size() > s.maxBytes {
			t.Fatalf("%s size = %d, exceeds %d", p, info.Size(), s.maxBytes)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if !json.Valid(sc.Bytes()) {
				f.Close()
				t.Fatalf("corrupt JSONL line in %s: %q", p, sc.Bytes())
			}
		}
		f.Close()
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(s.Path()))
		if err != nil {
			t.Fatal(err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("logs dir mode = %#o, want 0700", dirInfo.Mode().Perm())
		}
	}

	// Verify ReadMetrics returns chronological order and respects since filter.
	events, err := s.ReadMetrics(base.Add(30 * time.Second))
	if err != nil {
		t.Fatalf("ReadMetrics: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("expected events >= 30s")
	}
	for i := 1; i < len(events); i++ {
		if events[i].TS.Before(events[i-1].TS) {
			t.Fatalf("events out of chronological order at %d", i)
		}
	}
	if events[0].TS.Before(base.Add(30 * time.Second)) {
		t.Fatalf("since filter leaked older event: %v", events[0].TS)
	}
}

func TestMetricsStoreRejectsForbiddenEvent(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	s, err := OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	dirty := metrics.Event{
		ID:    "bad-1",
		TS:    time.Now().UTC(),
		Group: metrics.GroupRouting,
		Role:  metrics.RoleClient,
		Routing: &metrics.RoutingEvent{
			RelayID: "192.168.1.10",
		},
	}
	if err := s.AppendMetric(dirty); err == nil {
		t.Fatal("AppendMetric accepted IP address in relay_id")
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Fatalf("dirty event created metrics.jsonl: err=%v", err)
	}
}

func TestMetricsStoreCursorPendingAndIdempotency(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	s, err := OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	// Two events share exact timestamp t0 to verify recent_ids prevents skipping the second.
	ev1 := sampleSessionEvent("id-1", t0, 10)
	ev2 := sampleSessionEvent("id-2", t0, 20)
	ev3 := sampleSessionEvent("id-3", t1, 30)
	for _, ev := range []metrics.Event{ev1, ev2, ev3} {
		if err := s.AppendMetric(ev); err != nil {
			t.Fatal(err)
		}
	}

	batch1, err := s.ReadPendingMetrics(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch1) != 1 || batch1[0].ID != "id-1" {
		t.Fatalf("batch1 = %+v, want [id-1]", batch1)
	}

	if err := s.MarkMetricsUploaded([]string{"id-1"}, t0); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(s.CursorPath())
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("cursor mode = %#o, want 0600", info.Mode().Perm())
		}
	}

	batch2, err := s.ReadPendingMetrics(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch2) != 2 || batch2[0].ID != "id-2" || batch2[1].ID != "id-3" {
		t.Fatalf("batch2 = %+v, want [id-2, id-3]", batch2)
	}

	// Marking uploaded twice is idempotent and bounds recent_ids to maxCursorRecentIDs.
	var manyIDs []string
	for i := 0; i < maxCursorRecentIDs+50; i++ {
		manyIDs = append(manyIDs, fmt.Sprintf("bulk-%d", i))
	}
	manyIDs = append(manyIDs, "id-2", "id-3")
	if err := s.MarkMetricsUploaded(manyIDs, t1); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkMetricsUploaded([]string{"id-2", "id-3"}, t1); err != nil {
		t.Fatal(err)
	}

	cur, err := s.ReadCursor()
	if err != nil {
		t.Fatal(err)
	}
	if len(cur.RecentIDs) > maxCursorRecentIDs {
		t.Fatalf("cursor recent_ids len = %d, exceeds %d", len(cur.RecentIDs), maxCursorRecentIDs)
	}
	batch3, err := s.ReadPendingMetrics(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch3) != 0 {
		t.Fatalf("expected 0 pending after upload, got %d", len(batch3))
	}
}

func TestMetricsStoreStatsConvenience(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	s, err := OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	_ = s.AppendMetric(sampleSessionEvent("st-1", now.Add(-10*time.Minute), 15))
	_ = s.AppendMetric(sampleSessionEvent("st-2", now.Add(-5*time.Minute), 45))

	sum, err := s.Stats(now.Add(-time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if sum.SessionCount != 2 || sum.DialMS.MaxMS != 45 {
		t.Fatalf("unexpected StatsSummary: %+v", sum)
	}
}

func TestHelperMetricsSubprocess(t *testing.T) {
	if os.Getenv("WANCTL_METRICS_HELPER") != "1" {
		return
	}
	worker := os.Getenv("WANCTL_METRICS_WORKER")
	count, _ := strconv.Atoi(os.Getenv("WANCTL_METRICS_COUNT"))
	s, err := OpenMetrics()
	if err != nil {
		os.Exit(2)
	}
	s.maxBytes = 2048 // force rotations across concurrent processes
	base := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for i := 0; i < count; i++ {
		ev := sampleSessionEvent(fmt.Sprintf("p%s-%d", worker, i), base.Add(time.Duration(i)*time.Millisecond), int64(i+1))
		if err := s.AppendMetric(ev); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
	}
	os.Exit(0)
}

func TestMetricsStoreCrossProcessLock(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", cfgDir)

	const workers = 4
	const perWorker = 25

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperMetricsSubprocess$")
			cmd.Env = append(os.Environ(),
				"WANCTL_CONFIG_DIR="+cfgDir,
				"WANCTL_METRICS_HELPER=1",
				"WANCTL_METRICS_WORKER="+strconv.Itoa(workerID),
				"WANCTL_METRICS_COUNT="+strconv.Itoa(perWorker),
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("worker %d failed: %v (%s)", workerID, err, string(out))
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	s, err := OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	s.maxBytes = 2048
	events, err := s.ReadMetrics(time.Time{})
	if err != nil {
		t.Fatalf("ReadMetrics after cross-process writes: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("expected recorded events after cross-process writes")
	}
	// Verify every segment has intact JSON lines (no interleaved partial lines).
	matches, err := filepath.Glob(s.Path() + "*")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range matches {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if !json.Valid(sc.Bytes()) {
				f.Close()
				t.Fatalf("interleaved/corrupt JSON line in %s: %q", p, sc.Bytes())
			}
		}
		f.Close()
	}
}

func TestMetricsStoreConcurrentAppendAndDrainZeroTS(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	s, err := OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}

	const writers = 8
	const perWriter = 30
	const total = writers * perWriter

	var (
		mu       sync.Mutex
		uploaded = make(map[string]int, total)
		stopCh   = make(chan struct{})
	)

	drainOnce := func() error {
		for {
			batch, err := s.ReadPendingMetrics(16)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				return nil
			}
			ids := make([]string, len(batch))
			var maxTS time.Time
			for i, ev := range batch {
				ids[i] = ev.ID
				if ev.TS.After(maxTS) {
					maxTS = ev.TS
				}
			}
			if err := s.MarkMetricsUploaded(ids, maxTS); err != nil {
				return err
			}
			mu.Lock()
			for _, id := range ids {
				uploaded[id]++
			}
			mu.Unlock()
		}
	}

	drainerErr := make(chan error, 1)
	var drainerWG sync.WaitGroup
	drainerWG.Add(1)
	go func() {
		defer drainerWG.Done()
		for {
			if err := drainOnce(); err != nil {
				drainerErr <- err
				return
			}
			select {
			case <-stopCh:
				drainerErr <- drainOnce()
				return
			default:
				runtime.Gosched()
			}
		}
	}()

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(workerID int) {
			defer writerWG.Done()
			for i := 0; i < perWriter; i++ {
				ev := sampleSessionEvent(fmt.Sprintf("w%d-%03d", workerID, i), time.Time{}, int64(i+1))
				if err := s.AppendMetric(ev); err != nil {
					t.Errorf("AppendMetric: %v", err)
					return
				}
			}
		}(w)
	}
	writerWG.Wait()
	close(stopCh)
	drainerWG.Wait()
	if err := <-drainerErr; err != nil {
		t.Fatalf("drainer: %v", err)
	}

	if len(uploaded) != total {
		t.Fatalf("drained %d unique events, want %d (dropped %d)", len(uploaded), total, total-len(uploaded))
	}
	for id, count := range uploaded {
		if count != 1 {
			t.Fatalf("event %s uploaded %d times, want 1", id, count)
		}
	}
}

func TestMetricsStoreOutOfOrderCallerTimestampsNeverDrop(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	s, err := OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}

	t1 := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	t2 := t1.Add(100 * time.Millisecond)
	t0 := t1.Add(-100 * time.Millisecond)

	// Append t2 first and mark it uploaded.
	if err := s.AppendMetric(sampleSessionEvent("ev-t2", t2, 20)); err != nil {
		t.Fatal(err)
	}
	batch, err := s.ReadPendingMetrics(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 || batch[0].ID != "ev-t2" {
		t.Fatalf("expected [ev-t2], got %+v", batch)
	}
	if err := s.MarkMetricsUploaded([]string{"ev-t2"}, t2); err != nil {
		t.Fatal(err)
	}

	// Now append an older caller-timestamped event ev-t1 (t1 < t2).
	if err := s.AppendMetric(sampleSessionEvent("ev-t1", t1, 10)); err != nil {
		t.Fatal(err)
	}
	pending, err := s.ReadPendingMetrics(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "ev-t1" {
		t.Fatalf("pending after out-of-order append = %+v, want [ev-t1]", pending)
	}

	// Simulate an older event ev-t0 arriving after ReadPendingMetrics([ev-t1])
	// but before MarkMetricsUploaded([ev-t1], t1) runs.
	if err := s.AppendMetric(sampleSessionEvent("ev-t0", t0, 5)); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkMetricsUploaded([]string{"ev-t1"}, t1); err != nil {
		t.Fatal(err)
	}
	pending2, err := s.ReadPendingMetrics(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending2) != 1 || pending2[0].ID != "ev-t0" {
		t.Fatalf("pending after concurrent older append = %+v, want [ev-t0]", pending2)
	}
}
