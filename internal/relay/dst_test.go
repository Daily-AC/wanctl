package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/httpconn"
	"wanctl/internal/httpstream"
	"wanctl/internal/sessionauth"
)

func dstSeeds(t *testing.T, defaultCount int) []uint64 {
	t.Helper()
	if raw := os.Getenv("WANCTL_DST_SEED"); raw != "" {
		s, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid WANCTL_DST_SEED=%q: %v", raw, err)
		}
		return []uint64{s}
	}
	seeds := make([]uint64, defaultCount)
	for i := range seeds {
		seeds[i] = uint64(2026120500 + i)
	}
	return seeds
}

// TestDST_HTTPCarrierChaos drives the real production Relay HTTP handlers and
// real production httpconn endpoints across a deterministic virtual clock and
// seeded chaos network (pre-relay drops, post-relay 503 dedup retries,
// truncated /h/down bodies reproducing issue #57, and out-of-order multi-lane
// uploads). Re-run any failing seed with WANCTL_DST_SEED=<seed>.
func TestDST_HTTPCarrierChaos(t *testing.T) {
	seeds := dstSeeds(t, 32)
	var totalInjected int64

	for _, seed := range seeds {
		injected := runDSTCarrierSeed(t, seed)
		totalInjected += injected
	}
	if totalInjected == 0 {
		t.Fatal("DST injected zero faults across all seeds — simulation is vacuous")
	}
	t.Logf("DST passed %d seeds with %d total injected weak-network/out-of-order faults", len(seeds), totalInjected)
}

func runDSTCarrierSeed(t *testing.T, seed uint64) int64 {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, seed^0x517cc1b727220a95))
	clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	r := New(EnvTokenStore("tok-alice:alice"))
	r.SetClock(clk)
	handler := r.Handler()

	sid := fmt.Sprintf("dst-%d", seed)
	sess, err := r.newHTTPSession(sid, sessionauth.Open{
		Session:         sid,
		CallerNamespace: "alice",
		OwnerNamespace:  "alice",
	}, delegation.Access{Namespace: "alice"}, "tok-alice")
	if err != nil {
		t.Fatalf("seed=%d newHTTPSession: %v", seed, err)
	}

	// Keep the virtual clock moving whenever a retry backoff or poll timeout
	// parks on clk, without any wall-clock sleeping.
	pumpCtx, stopPump := context.WithCancel(context.Background())
	defer stopPump()
	var pumpWG sync.WaitGroup
	pumpWG.Add(1)
	go func() {
		defer pumpWG.Done()
		for {
			select {
			case <-pumpCtx.Done():
				return
			default:
				if clk.Waiters() > 0 {
					clk.Advance(300 * time.Millisecond)
				}
				runtime.Gosched()
			}
		}
	}()

	cfgClient := httpstream.ChaosConfig{
		Seed:               seed,
		UpDropBeforeRelay:  0.12,
		UpDropAfterRelay:   0.12,
		DownDropBefore:     0.12,
		DownTruncateBody:   0.20,
		UpReorderChance:    0.35,
		MaxConsecutiveFail: 2,
	}
	cfgAgent := cfgClient
	cfgAgent.Seed = seed ^ 0xabcdef1234567890

	// Short streams can coalesce into one upload each way and roll no
	// faults. Drive client-to-agent retries to the cap on every seed,
	// keeping the reverse direction probabilistic.
	cfgClient.UpDropAfterRelay = 1
	cfgAgent.DownTruncateBody = 1

	// Bound failures per seq or (ack, want) across both injection stages.
	// Passing a pre-relay check or succeeding on another lane must not
	// replenish the budget for an upload or poll that is still retrying.
	clientTr := newBoundedChaosTransport(handler, cfgClient, runtime.Gosched)
	agentTr := newBoundedChaosTransport(handler, cfgAgent, runtime.Gosched)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clientConn, err := httpconn.DialWithClock(ctx, "http://relay.sim", sid, "client", "tok-alice", &http.Client{Transport: clientTr}, clk)
	if err != nil {
		t.Fatalf("seed=%d dial client: %v", seed, err)
	}
	agentConn, err := httpconn.DialWithClock(ctx, "http://relay.sim", sid, "agent", "tok-alice", &http.Client{Transport: agentTr}, clk)
	if err != nil {
		t.Fatalf("seed=%d dial agent: %v", seed, err)
	}
	httpconn.MarkOrdered(clientConn)
	httpconn.MarkOrdered(agentConn)
	httpconn.MarkWindow(clientConn)
	httpconn.MarkWindow(agentConn)

	// Generate randomized multi-chunk bidirectional streams.
	c2aLen := (32 + rng.IntN(256)) << 10 // 32 KiB .. 288 KiB
	a2cLen := (32 + rng.IntN(256)) << 10
	c2a := make([]byte, c2aLen)
	a2c := make([]byte, a2cLen)
	for i := range c2a {
		c2a[i] = byte(rng.Uint32())
	}
	for i := range a2c {
		a2c[i] = byte(rng.Uint32())
	}
	wantC2A := sha256.Sum256(c2a)
	wantA2C := sha256.Sum256(a2c)

	var wg sync.WaitGroup
	errCh := make(chan error, 4)

	// Writer: client -> agent (split into uneven writes to trigger coalescing & sequencing)
	wg.Add(1)
	go func() {
		defer wg.Done()
		off := 0
		stepRNG := rand.New(rand.NewPCG(seed+1, 1))
		for off < len(c2a) {
			chunk := min(len(c2a)-off, 1024+stepRNG.IntN(32<<10))
			if _, err := clientConn.Write(c2a[off : off+chunk]); err != nil {
				errCh <- fmt.Errorf("client write: %w", err)
				return
			}
			off += chunk
		}
		// Flush tail via Write+Read handshake completion; reader stops at exact expected length.
	}()

	// Writer: agent -> client
	wg.Add(1)
	go func() {
		defer wg.Done()
		off := 0
		stepRNG := rand.New(rand.NewPCG(seed+2, 2))
		for off < len(a2c) {
			chunk := min(len(a2c)-off, 1024+stepRNG.IntN(32<<10))
			if _, err := agentConn.Write(a2c[off : off+chunk]); err != nil {
				errCh <- fmt.Errorf("agent write: %w", err)
				return
			}
			off += chunk
		}
	}()

	// Reader: agent reads client -> agent
	var gotC2A []byte
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, len(c2a))
		if _, err := io.ReadFull(agentConn, buf); err != nil {
			errCh <- fmt.Errorf("agent read: %w", err)
			return
		}
		gotC2A = buf
	}()

	// Reader: client reads agent -> client
	var gotA2C []byte
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, len(a2c))
		if _, err := io.ReadFull(clientConn, buf); err != nil {
			errCh <- fmt.Errorf("client read: %w", err)
			return
		}
		gotA2C = buf
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = agentConn.Close()
		t.Fatalf("WANCTL_DST_SEED=%d deadlock/timeout under chaos: %v", seed, ctx.Err())
	}

	// The agent can read every byte before the client gets its upload
	// acknowledgement. Close waits for those retries while the peer is
	// still open. The second close may already see a closed session.
	clientErr := clientConn.Close()
	_ = agentConn.Close()
	stopPump()
	pumpWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("WANCTL_DST_SEED=%d transfer failed: %v", seed, err)
	}
	if clientErr != nil {
		t.Fatalf("WANCTL_DST_SEED=%d client close: %v", seed, clientErr)
	}

	if sha256.Sum256(gotC2A) != wantC2A || !bytes.Equal(gotC2A, c2a) {
		t.Fatalf("WANCTL_DST_SEED=%d client->agent stream corrupted (len=%d want=%d)", seed, len(gotC2A), len(c2a))
	}
	if sha256.Sum256(gotA2C) != wantA2C || !bytes.Equal(gotA2C, a2c) {
		t.Fatalf("WANCTL_DST_SEED=%d agent->client stream corrupted (len=%d want=%d)", seed, len(gotA2C), len(a2c))
	}

	// Clean up session and verify zero memory/residency accounting leak.
	sess.free()
	if got := r.resident.resident(); got != 0 {
		t.Fatalf("WANCTL_DST_SEED=%d leaked relay residency bytes=%d after free", seed, got)
	}
	if sess.toClient.resident != 0 || sess.toAgent.resident != 0 || sess.toClient.slots != 0 || sess.toAgent.slots != 0 {
		t.Fatalf("WANCTL_DST_SEED=%d leaked queue accounting: toClient=(%d,%d) toAgent=(%d,%d)",
			seed, sess.toClient.resident, sess.toClient.slots, sess.toAgent.resident, sess.toAgent.slots)
	}

	cs, as := clientTr.Stats(), agentTr.Stats()
	return cs.UpDroppedBefore + cs.UpDroppedAfter + cs.DownDroppedBefore + cs.DownTruncated + cs.UpReordered +
		as.UpDroppedBefore + as.UpDroppedAfter + as.DownDroppedBefore + as.DownTruncated + as.UpReordered
}

// TestDST_DisconnectReconnectAndVirtualClockReap verifies virtual-clock
// fast-forward invariants across deviceGoneAfter (40s), httpSessionIdle (60s),
// and unackedRetention (10m) without waiting real minutes.
func TestDST_DisconnectReconnectAndVirtualClockReap(t *testing.T) {
	for _, seed := range dstSeeds(t, 16) {
		t0 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		clk := httpstream.NewSimClock(t0)
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		handler := r.Handler()

		// 1) Unacked chunk survives httpSessionIdle (60s) up to unackedRetention (10m),
		//    and is cleanly recovered by the next re-poll, then freed on reap.
		sid := fmt.Sprintf("reap-%d", seed)
		s, err := r.newHTTPSession(sid, sessionauth.Open{
			Session:         sid,
			CallerNamespace: "alice",
			OwnerNamespace:  "alice",
		}, delegation.Access{Namespace: "alice"}, "tok-alice")
		if err != nil {
			t.Fatalf("seed=%d newHTTPSession: %v", seed, err)
		}
		payload := []byte(fmt.Sprintf("critical-unacked-chunk-seed-%d", seed))
		if !s.toClient.pushSeq(1, payload) {
			t.Fatalf("seed=%d pushSeq failed", seed)
		}
		// First take assigns seq=1 without ack (simulating response lost on wire).
		got1, seq1, closed1, ok1 := s.toClient.take(context.Background(), 0, time.Second)
		if !ok1 || closed1 || seq1 != 1 || !bytes.Equal(got1, payload) {
			t.Fatalf("seed=%d first take unexpected: ok=%v closed=%v seq=%d", seed, ok1, closed1, seq1)
		}

		// Fast-forward 5 minutes (far past httpSessionIdle=60s, before unackedRetention=10m).
		clk.Advance(5 * time.Minute)
		r.reapHTTP(clk.Now())
		r.hmu.Lock()
		_, stillThere := r.hsess[sid]
		r.hmu.Unlock()
		if !stillThere {
			t.Fatalf("WANCTL_DST_SEED=%d session with unacked chunk was prematurely reaped at 5m", seed)
		}

		// Re-poll with ack=0 recovers the exact same bytes under seq=1.
		got2, seq2, closed2, ok2 := s.toClient.take(context.Background(), 0, time.Second)
		if !ok2 || closed2 || seq2 != 1 || !bytes.Equal(got2, payload) {
			t.Fatalf("WANCTL_DST_SEED=%d re-poll failed to replay unacked chunk: ok=%v seq=%d got=%q", seed, ok2, seq2, got2)
		}

		// Fast-forward another 6 minutes (total 11m > unackedRetention=10m): session reaped, 0 leaked bytes.
		clk.Advance(6 * time.Minute)
		r.reapHTTP(clk.Now())
		if got := r.resident.resident(); got != 0 {
			t.Fatalf("WANCTL_DST_SEED=%d residency not zero after unackedRetention reap: %d", seed, got)
		}

		// 2) Agent goes silent past deviceGoneAfter (40s): relay ends session with
		//    SessionEndHeader="device-gone" and httpconn surfaces ErrDeviceGone.
		sid2 := fmt.Sprintf("gone-%d", seed)
		s2, err := r.newHTTPSession(sid2, sessionauth.Open{
			Session:         sid2,
			CallerNamespace: "alice",
			OwnerNamespace:  "alice",
		}, delegation.Access{Namespace: "alice"}, "tok-alice")
		if err != nil {
			t.Fatalf("seed=%d newHTTPSession2: %v", seed, err)
		}
		r.hmu.Lock()
		r.hagents["alice/dev-1"] = &httpAgent{
			ns:       "alice",
			device:   "dev-1",
			open:     make(chan sessionauth.Open, 4),
			lastSeen: clk.Now(),
			inst:     "inst-1",
			changed:  make(chan struct{}),
			polls:    0,
		}
		s2.agentKey = "alice/dev-1"
		s2.agentInst = "inst-1"
		r.hmu.Unlock()

		// At +39s: still alive.
		clk.Advance(deviceGoneAfter - time.Second)
		r.endSessionsOfGoneAgents(clk.Now())
		r.hmu.Lock()
		reasonBefore := s2.endReason
		r.hmu.Unlock()
		if reasonBefore != "" {
			t.Fatalf("WANCTL_DST_SEED=%d ended session early before deviceGoneAfter: %q", seed, reasonBefore)
		}

		// At +41s: agent declared gone -> client reading via httpconn gets ErrDeviceGone.
		clk.Advance(2 * time.Second)
		r.endSessionsOfGoneAgents(clk.Now())

		tr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{Seed: seed}, nil)
		cc, err := httpconn.DialWithClock(context.Background(), "http://relay.sim", sid2, "client", "tok-alice", &http.Client{Transport: tr}, clk)
		if err != nil {
			t.Fatalf("seed=%d dial gone: %v", seed, err)
		}
		buf := make([]byte, 16)
		_, readErr := cc.Read(buf)
		_ = cc.Close()
		if !errors.Is(readErr, httpconn.ErrDeviceGone) {
			t.Fatalf("WANCTL_DST_SEED=%d expected ErrDeviceGone after agent silence, got %v", seed, readErr)
		}
		s2.free()
		if got := r.resident.resident(); got != 0 {
			t.Fatalf("WANCTL_DST_SEED=%d residency leak after device-gone: %d", seed, got)
		}
	}
}
