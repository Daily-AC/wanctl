package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/delegation"
	"wanctl/internal/httpconn"
	"wanctl/internal/httpstream"
	"wanctl/internal/sessionauth"
	"wanctl/internal/wsconn"

	"github.com/coder/websocket"
)

func waitBridgeCond(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for spin := 0; time.Now().Before(deadline); spin++ {
		if cond() {
			return
		}
		if spin < 100 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func startBridgeClockPump(clk *httpstream.SimClock, step time.Duration) func() {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			default:
				if clk.Waiters() > 0 {
					clk.Advance(step)
				}
				runtime.Gosched()
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

func bridgeDeterministicPayload(seed uint64, length int) []byte {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	buf := make([]byte, length)
	i := 0
	for ; i+8 <= length; i += 8 {
		binary.LittleEndian.PutUint64(buf[i:], rng.Uint64())
	}
	if i < length {
		v := rng.Uint64()
		for ; i < length; i++ {
			buf[i] = byte(v)
			v >>= 8
		}
	}
	return buf
}

// bridgeWriteUneven writes data using a schedule that deliberately hits every
// uploadSlabTiers boundary (4 KiB / 64 KiB / 256 KiB / 1 MiB) plus randomized
// uneven chunks.
func bridgeWriteUneven(w io.Writer, data []byte, seed uint64) error {
	boundarySchedule := [...]int{
		1, 4095, 4096, 4097,
		65535, 65536, 65537,
		262143, 262144, 262145,
		1048575, 1048576,
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x517cc1b727220a95))
	off := 0
	idx := 0
	for off < len(data) {
		var sz int
		if idx < len(boundarySchedule) {
			sz = boundarySchedule[idx]
			idx++
		} else {
			sz = 1 + rng.IntN(96<<10)
		}
		if sz > len(data)-off {
			sz = len(data) - off
		}
		n, err := w.Write(data[off : off+sz])
		if err != nil {
			return err
		}
		if n != sz {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

// bridgeReadExact reads wantLen bytes using rotating uneven read buffer sizes
// so both httpSessionConn.Read partial readBatch offsets and httpconn.Read
// c.leftover / c.leftoverSlab retention are exercised.
func bridgeReadExact(r io.Reader, wantLen int) ([]byte, error) {
	readSizes := [...]int{1, 333, 4095, 4097, 32768, 65537, 131072}
	out := make([]byte, wantLen)
	off := 0
	step := 0
	for off < wantLen {
		sz := readSizes[step%len(readSizes)]
		step++
		if sz > wantLen-off {
			sz = wantLen - off
		}
		n, err := r.Read(out[off : off+sz])
		off += n
		if err != nil {
			if errors.Is(err, io.EOF) && off == wantLen {
				return out, nil
			}
			return out[:off], err
		}
	}
	return out, nil
}

func bridgeChaosTotal(st httpstream.ChaosStats) int64 {
	return st.UpDroppedBefore + st.UpDroppedAfter + st.DownDroppedBefore + st.DownTruncated + st.UpReordered
}

// boundedChaosTransport wraps httpstream.ChaosTransport so that under concurrent
// multi-lane uploads (upWindow=8) and windowed downloads (DownWindowSize=4),
// sibling lane successes cannot reset ChaosTransport's shared consecutive-fail
// counter and starve a single seq/want past httpconn's retry budget.
type boundedChaosTransport struct {
	chaos   *httpstream.ChaosTransport
	handler http.Handler
	maxFail int

	mu    sync.Mutex
	fails map[string]int
}

func newBoundedChaosTransport(handler http.Handler, cfg httpstream.ChaosConfig, onInject func()) *boundedChaosTransport {
	maxFail := cfg.MaxConsecutiveFail
	if maxFail <= 0 {
		maxFail = 2
	}
	return &boundedChaosTransport{
		chaos:   httpstream.NewChaosTransport(handler, cfg, onInject),
		handler: handler,
		maxFail: maxFail,
		fails:   make(map[string]int),
	}
}

func (t *boundedChaosTransport) Stats() httpstream.ChaosStats { return t.chaos.Stats() }
func (t *boundedChaosTransport) CloseIdleConnections()        { t.chaos.CloseIdleConnections() }

func (t *boundedChaosTransport) keyFor(req *http.Request) string {
	raw := req.URL.RawQuery
	switch req.URL.Path {
	case "/h/up":
		sid, _ := queryParam(raw, "session")
		role, _ := queryParam(raw, "role")
		seq, _ := queryParam(raw, httpconn.UpSeqParam)
		return "up:" + sid + ":" + role + ":" + seq
	case "/h/down":
		sid, _ := queryParam(raw, "session")
		role, _ := queryParam(raw, "role")
		ack, _ := queryParam(raw, httpconn.DownAckParam)
		want, _ := queryParam(raw, httpconn.DownWantParam)
		return "down:" + sid + ":" + role + ":" + ack + ":" + want
	default:
		return ""
	}
}

func (t *boundedChaosTransport) recordFail(key string) {
	t.mu.Lock()
	t.fails[key]++
	t.mu.Unlock()
}

func (t *boundedChaosTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := t.keyFor(req)
	if key == "" {
		return t.chaos.RoundTrip(req)
	}
	t.mu.Lock()
	exhausted := t.fails[key] >= t.maxFail
	t.mu.Unlock()
	if exhausted {
		var bodyBytes []byte
		if req.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
		}
		cloned := req.Clone(req.Context())
		cloned.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		cloned.ContentLength = int64(len(bodyBytes))
		cloned.RequestURI = req.URL.RequestURI()
		rec := httptest.NewRecorder()
		t.handler.ServeHTTP(rec, cloned)
		resp := rec.Result()
		resp.Request = req
		return resp, nil
	}

	resp, err := t.chaos.RoundTrip(req)
	if err != nil || (resp != nil && resp.StatusCode >= 500) {
		t.recordFail(key)
		return resp, err
	}
	if resp != nil && resp.StatusCode == http.StatusOK && req.URL.Path == "/h/down" {
		resp.Body = &failTrackingBody{
			ReadCloser: resp.Body,
			onErr:      func() { t.recordFail(key) },
		}
	}
	return resp, nil
}

type failTrackingBody struct {
	io.ReadCloser
	once  sync.Once
	onErr func()
}

func (b *failTrackingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.once.Do(b.onErr)
	}
	return n, err
}

func bridgeRegisterWSAgent(t *testing.T, r *Relay, srv *httptest.Server, wsBase, token, device string) net.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctrl, _, err := wsconn.DialWith(ctx, wsBase+"/agent", admission.Header(token), srv.Client())
	if err != nil {
		t.Fatalf("dial WS agent control: %v", err)
	}
	if err := json.NewEncoder(ctrl).Encode(map[string]string{"op": "register", "device": device}); err != nil {
		_ = ctrl.Close()
		t.Fatalf("register WS agent: %v", err)
	}
	waitBridgeCond(t, 2*time.Second, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.agents["alice/"+device] != nil
	}, "WS agent registration")
	return ctrl
}

// TestDST_WSHTTPBridgeChaos verifies cross-protocol WS<->HTTP bridging in both
// directions over a real Relay with a deterministic virtual clock and seeded
// ChaosTransport, plus instantaneous virtual-clock agentSessionOpenTimeout and
// abrupt mid-stream disconnects with zero relay residency leaks.
func TestDST_WSHTTPBridgeChaos(t *testing.T) {
	t.Run("WSClient_To_HTTPAgent", func(t *testing.T) {
		seeds := dstSeeds(t, 6)
		var totalInjected int64
		for _, seed := range seeds {
			totalInjected += runDSTWSClientToHTTPAgentSeed(t, seed)
		}
		if totalInjected == 0 {
			t.Fatal("WSClient_To_HTTPAgent injected zero chaos faults — simulation is vacuous")
		}
		t.Logf("WSClient_To_HTTPAgent passed %d seeds with %d total injected faults", len(seeds), totalInjected)
	})

	t.Run("HTTPClient_To_WSAgent", func(t *testing.T) {
		seeds := dstSeeds(t, 6)
		var totalInjected int64
		for _, seed := range seeds {
			totalInjected += runDSTHTTPClientToWSAgentSeed(t, seed)
		}
		if totalInjected == 0 {
			t.Fatal("HTTPClient_To_WSAgent injected zero chaos faults — simulation is vacuous")
		}
		t.Logf("HTTPClient_To_WSAgent passed %d seeds with %d total injected faults", len(seeds), totalInjected)
	})

	t.Run("AgentSessionOpenTimeout_VirtualClock", func(t *testing.T) {
		runDSTBridgeAgentOpenTimeout(t)
	})

	t.Run("AbruptDisconnect_ZeroResidentLeak", func(t *testing.T) {
		runDSTBridgeAbruptDisconnect(t)
	})
}

func runDSTWSClientToHTTPAgentSeed(t *testing.T, seed uint64) int64 {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, seed^0x123456789abcdef0))
	clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	r := New(EnvTokenStore("tok-alice:alice"))
	r.SetClock(clk)
	handler := r.Handler()

	srv := httptest.NewServer(handler)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	agentTr := newBoundedChaosTransport(handler, httpstream.ChaosConfig{
		Seed:               seed ^ 0x13579bdf2468ace0,
		UpDropBeforeRelay:  0.14,
		UpDropAfterRelay:   0.14,
		DownDropBefore:     0.14,
		DownTruncateBody:   0.25,
		UpReorderChance:    0.35,
		MaxConsecutiveFail: 2,
	}, func() { runtime.Gosched() })
	agentHC := &http.Client{Transport: agentTr}

	type pollRes struct {
		open   sessionauth.Open
		status int
		upSeq  string
		downW  string
		err    error
	}
	pollCh := make(chan pollRes, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, "http://relay.sim/h/poll?device=http-box&inst=inst-1", nil)
		if err != nil {
			pollCh <- pollRes{err: err}
			return
		}
		admission.SetBearer(req, "tok-alice")
		resp, err := agentHC.Do(req)
		if err != nil {
			pollCh <- pollRes{err: err}
			return
		}
		defer resp.Body.Close()
		var open sessionauth.Open
		err = json.NewDecoder(resp.Body).Decode(&open)
		pollCh <- pollRes{
			open:   open,
			status: resp.StatusCode,
			upSeq:  resp.Header.Get(httpconn.UpSeqCapabilityHeader),
			downW:  resp.Header.Get(httpconn.DownWindowCapabilityHeader),
			err:    err,
		}
	}()

	waitBridgeCond(t, 2*time.Second, func() bool {
		r.hmu.Lock()
		defer r.hmu.Unlock()
		return r.hagents["alice/http-box"] != nil
	}, fmt.Sprintf("seed=%d HTTP agent registration", seed))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	wsClient, _, err := wsconn.DialWith(ctx, wsBase+"/dial?target=alice/http-box", admission.Header("tok-alice"), srv.Client())
	if err != nil {
		t.Fatalf("WANCTL_DST_SEED=%d WS dial to HTTP agent: %v", seed, err)
	}
	defer wsClient.Close()

	var sid string
	select {
	case res := <-pollCh:
		if res.err != nil || res.status != http.StatusOK || res.open.Session == "" {
			t.Fatalf("WANCTL_DST_SEED=%d HTTP agent poll failed: %+v", seed, res)
		}
		if res.upSeq != "1" || res.downW != "4" {
			t.Fatalf("WANCTL_DST_SEED=%d missing capability headers on /h/poll: upSeq=%q downWindow=%q", seed, res.upSeq, res.downW)
		}
		sid = res.open.Session
	case <-ctx.Done():
		t.Fatalf("WANCTL_DST_SEED=%d timed out waiting for HTTP agent poll: %v", seed, ctx.Err())
	}

	agentConn, err := httpconn.DialWithClock(ctx, "http://relay.sim", sid, "agent", "tok-alice", agentHC, clk)
	if err != nil {
		t.Fatalf("WANCTL_DST_SEED=%d dial HTTP agent conn: %v", seed, err)
	}
	httpconn.MarkOrdered(agentConn)
	httpconn.MarkWindow(agentConn)

	stopPump := startBridgeClockPump(clk, 300*time.Millisecond)
	defer stopPump()

	// Payloads cross 4 KiB / 64 KiB / 256 KiB / 1 MiB slab boundaries with odd tails.
	c2aLen := (1280+rng.IntN(256))<<10 + 1 + rng.IntN(4095)
	a2cLen := (1280+rng.IntN(256))<<10 + 1 + rng.IntN(4095)
	c2a := bridgeDeterministicPayload(seed^0x1111, c2aLen)
	a2c := bridgeDeterministicPayload(seed^0x2222, a2cLen)
	wantC2A := sha256.Sum256(c2a)
	wantA2C := sha256.Sum256(a2c)

	var (
		wg     sync.WaitGroup
		errCh  = make(chan error, 4)
		gotC2A []byte
		gotA2C []byte
	)

	wg.Add(4)
	go func() {
		defer wg.Done()
		if err := bridgeWriteUneven(wsClient, c2a, seed+1); err != nil {
			errCh <- fmt.Errorf("ws client write: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := bridgeWriteUneven(agentConn, a2c, seed+2); err != nil {
			errCh <- fmt.Errorf("http agent write: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		buf, err := bridgeReadExact(agentConn, len(c2a))
		if err != nil {
			errCh <- fmt.Errorf("http agent read: %w", err)
			return
		}
		gotC2A = buf
	}()
	go func() {
		defer wg.Done()
		buf, err := bridgeReadExact(wsClient, len(a2c))
		if err != nil {
			errCh <- fmt.Errorf("ws client read: %w", err)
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
		_ = wsClient.Close()
		_ = agentConn.Close()
		t.Fatalf("WANCTL_DST_SEED=%d WS->HTTP bridge deadlock/timeout: %v", seed, ctx.Err())
	}

	// Alternate close order across seeds so both teardown paths are exercised.
	if seed%2 == 0 {
		_ = wsClient.Close()
		_ = agentConn.Close()
	} else {
		_ = agentConn.Close()
		_ = wsClient.Close()
	}
	stopPump()

	close(errCh)
	for err := range errCh {
		t.Fatalf("WANCTL_DST_SEED=%d WS->HTTP bridge transfer failed: %v", seed, err)
	}

	if sha256.Sum256(gotC2A) != wantC2A || !bytes.Equal(gotC2A, c2a) {
		t.Fatalf("WANCTL_DST_SEED=%d WS client->HTTP agent stream corrupted (got=%d want=%d)", seed, len(gotC2A), len(c2a))
	}
	if sha256.Sum256(gotA2C) != wantA2C || !bytes.Equal(gotA2C, a2c) {
		t.Fatalf("WANCTL_DST_SEED=%d HTTP agent->WS client stream corrupted (got=%d want=%d)", seed, len(gotA2C), len(a2c))
	}

	waitBridgeCond(t, 2*time.Second, func() bool {
		return r.session(sid) == nil
	}, fmt.Sprintf("WANCTL_DST_SEED=%d WS->HTTP session retirement", seed))

	if got := r.resident.resident(); got != 0 {
		t.Fatalf("WANCTL_DST_SEED=%d leaked relay residency bytes=%d after WS->HTTP teardown", seed, got)
	}

	return bridgeChaosTotal(agentTr.Stats())
}

func runDSTHTTPClientToWSAgentSeed(t *testing.T, seed uint64) int64 {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, seed^0xfedcba9876543210))
	clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))

	r := New(EnvTokenStore("tok-alice:alice"))
	r.SetClock(clk)
	handler := r.Handler()

	srv := httptest.NewServer(handler)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctrl := bridgeRegisterWSAgent(t, r, srv, wsBase, "tok-alice", "ws-box")
	defer ctrl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	agentCh := make(chan net.Conn, 1)
	agentErrCh := make(chan error, 1)
	go func() {
		var open sessionauth.Open
		if err := json.NewDecoder(bufio.NewReader(ctrl)).Decode(&open); err != nil {
			agentErrCh <- fmt.Errorf("decode ws open: %w", err)
			return
		}
		if open.Op != "open" || open.URL != "/session/"+open.Session {
			agentErrCh <- fmt.Errorf("unexpected ws open: %+v", open)
			return
		}
		nc, _, err := wsconn.DialWith(ctx, wsBase+open.URL, admission.Header("tok-alice"), srv.Client())
		if err != nil {
			agentErrCh <- fmt.Errorf("dial ws agent session: %w", err)
			return
		}
		agentCh <- nc
	}()

	clientTr := newBoundedChaosTransport(handler, httpstream.ChaosConfig{
		Seed:               seed ^ 0xabcdef1234567890,
		UpDropBeforeRelay:  0.14,
		UpDropAfterRelay:   0.14,
		DownDropBefore:     0.14,
		DownTruncateBody:   0.25,
		UpReorderChance:    0.35,
		MaxConsecutiveFail: 2,
	}, func() { runtime.Gosched() })
	clientHC := &http.Client{Transport: clientTr}

	dialReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://relay.sim/h/dial?target=alice/ws-box", nil)
	if err != nil {
		t.Fatalf("WANCTL_DST_SEED=%d build /h/dial: %v", seed, err)
	}
	admission.SetBearer(dialReq, "tok-alice")
	dialResp, err := clientHC.Do(dialReq)
	if err != nil {
		t.Fatalf("WANCTL_DST_SEED=%d /h/dial: %v", seed, err)
	}
	var dialOut struct{ Session string }
	decErr := json.NewDecoder(dialResp.Body).Decode(&dialOut)
	dialResp.Body.Close()
	if dialResp.StatusCode != http.StatusOK || decErr != nil || dialOut.Session == "" {
		t.Fatalf("WANCTL_DST_SEED=%d /h/dial status=%d err=%v sid=%q", seed, dialResp.StatusCode, decErr, dialOut.Session)
	}
	sid := dialOut.Session

	var wsAgent net.Conn
	select {
	case wsAgent = <-agentCh:
	case err := <-agentErrCh:
		t.Fatalf("WANCTL_DST_SEED=%d WS agent session connect: %v", seed, err)
	case <-ctx.Done():
		t.Fatalf("WANCTL_DST_SEED=%d timed out waiting for WS agent session: %v", seed, ctx.Err())
	}
	defer wsAgent.Close()

	sess := r.session(sid)
	if sess == nil {
		t.Fatalf("WANCTL_DST_SEED=%d session %q missing after /h/dial", seed, sid)
	}

	clientConn, err := httpconn.DialWithClock(ctx, "http://relay.sim", sid, "client", "tok-alice", clientHC, clk)
	if err != nil {
		t.Fatalf("WANCTL_DST_SEED=%d dial HTTP client conn: %v", seed, err)
	}
	httpconn.MarkOrdered(clientConn)
	httpconn.MarkWindow(clientConn)

	c2aLen := (1280+rng.IntN(256))<<10 + 1 + rng.IntN(4095)
	a2cLen := (1280+rng.IntN(256))<<10 + 1 + rng.IntN(4095)
	c2a := bridgeDeterministicPayload(seed^0x3333, c2aLen)
	a2c := bridgeDeterministicPayload(seed^0x4444, a2cLen)
	wantC2A := sha256.Sum256(c2a)
	wantA2C := sha256.Sum256(a2c)

	var (
		wg     sync.WaitGroup
		errCh  = make(chan error, 4)
		gotC2A []byte
		gotA2C []byte
	)

	wg.Add(4)
	go func() {
		defer wg.Done()
		if err := bridgeWriteUneven(clientConn, c2a, seed+3); err != nil {
			errCh <- fmt.Errorf("http client write: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := bridgeWriteUneven(wsAgent, a2c, seed+4); err != nil {
			errCh <- fmt.Errorf("ws agent write: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		buf, err := bridgeReadExact(wsAgent, len(c2a))
		if err != nil {
			errCh <- fmt.Errorf("ws agent read: %w", err)
			return
		}
		gotC2A = buf
	}()
	go func() {
		defer wg.Done()
		buf, err := bridgeReadExact(clientConn, len(a2c))
		if err != nil {
			errCh <- fmt.Errorf("http client read: %w", err)
			return
		}
		gotA2C = buf
	}()

	// Wait until bridgeHTTPControllerToWS has accepted wsAgent and entered pipe
	// (wsAgent writes flow over real TCP directly into s.toClient without ChaosTransport)
	// before advancing SimClock, so agentSessionOpenTimeout cannot race startup.
	waitBridgeCond(t, 2*time.Second, func() bool {
		sess.toClient.ackMu.Lock()
		active := sess.toClient.rlen > 0 || sess.toClient.seq > 0 || len(sess.toClient.assigned) > 0
		sess.toClient.ackMu.Unlock()
		return active
	}, fmt.Sprintf("WANCTL_DST_SEED=%d bridge pipe activation", seed))

	stopPump := startBridgeClockPump(clk, 300*time.Millisecond)
	defer stopPump()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = wsAgent.Close()
		t.Fatalf("WANCTL_DST_SEED=%d HTTP->WS bridge deadlock/timeout: %v", seed, ctx.Err())
	}

	if seed%2 == 0 {
		_ = clientConn.Close()
		_ = wsAgent.Close()
	} else {
		_ = wsAgent.Close()
		_ = clientConn.Close()
	}
	stopPump()

	close(errCh)
	for err := range errCh {
		t.Fatalf("WANCTL_DST_SEED=%d HTTP->WS bridge transfer failed: %v", seed, err)
	}

	if sha256.Sum256(gotC2A) != wantC2A || !bytes.Equal(gotC2A, c2a) {
		t.Fatalf("WANCTL_DST_SEED=%d HTTP client->WS agent stream corrupted (got=%d want=%d)", seed, len(gotC2A), len(c2a))
	}
	if sha256.Sum256(gotA2C) != wantA2C || !bytes.Equal(gotA2C, a2c) {
		t.Fatalf("WANCTL_DST_SEED=%d WS agent->HTTP client stream corrupted (got=%d want=%d)", seed, len(gotA2C), len(a2c))
	}

	waitBridgeCond(t, 2*time.Second, func() bool {
		r.mu.Lock()
		_, hasPending := r.pending[sid]
		r.mu.Unlock()
		return r.session(sid) == nil && !hasPending
	}, fmt.Sprintf("WANCTL_DST_SEED=%d HTTP->WS session retirement", seed))

	if got := r.resident.resident(); got != 0 {
		t.Fatalf("WANCTL_DST_SEED=%d leaked relay residency bytes=%d after HTTP->WS teardown", seed, got)
	}

	return bridgeChaosTotal(clientTr.Stats())
}

func runDSTBridgeAgentOpenTimeout(t *testing.T) {
	t.Helper()
	t0 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	clk := httpstream.NewSimClock(t0)

	r := New(EnvTokenStore("tok-alice:alice"))
	r.SetClock(clk)
	handler := r.Handler()

	srv := httptest.NewServer(handler)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctrl := bridgeRegisterWSAgent(t, r, srv, wsBase, "tok-alice", "silent-ws")
	defer ctrl.Close()

	openCh := make(chan sessionauth.Open, 1)
	go func() {
		var open sessionauth.Open
		if json.NewDecoder(bufio.NewReader(ctrl)).Decode(&open) == nil {
			openCh <- open
		}
	}()

	cleanTr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{Seed: 1}, nil)
	hc := &http.Client{Transport: cleanTr}

	dialReq, _ := http.NewRequest(http.MethodGet, "http://relay.sim/h/dial?target=alice/silent-ws", nil)
	admission.SetBearer(dialReq, "tok-alice")
	dialResp, err := hc.Do(dialReq)
	if err != nil {
		t.Fatalf("/h/dial silent-ws: %v", err)
	}
	var dialOut struct{ Session string }
	_ = json.NewDecoder(dialResp.Body).Decode(&dialOut)
	dialResp.Body.Close()
	if dialResp.StatusCode != http.StatusOK || dialOut.Session == "" {
		t.Fatalf("/h/dial silent-ws status=%d sid=%q", dialResp.StatusCode, dialOut.Session)
	}
	sid := dialOut.Session

	select {
	case open := <-openCh:
		if open.Session != sid {
			t.Fatalf("silent WS agent got open session %q, want %q", open.Session, sid)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("silent WS agent did not receive open request")
	}

	// Upload a 256 KiB payload before the silent WS agent times out so we also
	// verify pooled upload slabs & residency accounting are reclaimed cleanly.
	const bufferedBytes = 256 << 10
	upReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://relay.sim/h/up?session=%s&role=client&seq=1", sid), bytes.NewReader(bridgeDeterministicPayload(999, bufferedBytes)))
	admission.SetBearer(upReq, "tok-alice")
	upResp, err := hc.Do(upReq)
	if err != nil {
		t.Fatalf("upload before open timeout: %v", err)
	}
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK {
		t.Fatalf("upload before open timeout status=%d, want 200", upResp.StatusCode)
	}
	if got := r.resident.resident(); got != bufferedBytes {
		t.Fatalf("residency before open timeout = %d, want %d", got, bufferedBytes)
	}

	wallStart := time.Now()
	downStatusCh := make(chan int, 1)
	downErrCh := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://relay.sim/h/down?session=%s&role=client&ack=0", sid), nil)
		admission.SetBearer(req, "tok-alice")
		resp, err := hc.Do(req)
		if err != nil {
			downErrCh <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		downStatusCh <- resp.StatusCode
	}()

	// Wait for both bridgeHTTPControllerToWS (agentSessionOpenTimeout=15s) and
	// /h/down (downPollWait=20s) to park on the virtual clock.
	waitBridgeCond(t, 2*time.Second, func() bool {
		return clk.Waiters() >= 2
	}, "bridge open timeout + /h/down waiters on SimClock")

	// 14s virtual: must still be open (must not fire early).
	clk.Advance(agentSessionOpenTimeout - time.Second)
	runtime.Gosched()
	select {
	case status := <-downStatusCh:
		t.Fatalf("/h/down returned early at 14s with status %d", status)
	case err := <-downErrCh:
		t.Fatalf("/h/down errored early at 14s: %v", err)
	default:
	}
	if r.session(sid) == nil {
		t.Fatal("session closed prematurely before agentSessionOpenTimeout")
	}
	if got := r.resident.resident(); got != bufferedBytes {
		t.Fatalf("residency dropped prematurely at 14s: got %d want %d", got, bufferedBytes)
	}

	// Advance past 15s (total 16s < 20s downPollWait): timeout must fire instantly!
	clk.Advance(2 * time.Second)

	select {
	case err := <-downErrCh:
		t.Fatalf("/h/down error after timeout: %v", err)
	case status := <-downStatusCh:
		if status != http.StatusGone {
			t.Fatalf("/h/down status after agentSessionOpenTimeout = %d, want 410", status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bridgeHTTPControllerToWS did not respect r.clock (timed out waiting for 410)")
	}

	if wallElapsed := time.Since(wallStart); wallElapsed > 2*time.Second {
		t.Fatalf("virtual clock timeout took %v wall-clock (expected instantaneous << 15s)", wallElapsed)
	}

	waitBridgeCond(t, 2*time.Second, func() bool {
		r.mu.Lock()
		_, hasPending := r.pending[sid]
		r.mu.Unlock()
		return r.session(sid) == nil && !hasPending
	}, "pending + http session cleanup after open timeout")

	if got := r.resident.resident(); got != 0 {
		t.Fatalf("leaked residency bytes=%d after agentSessionOpenTimeout", got)
	}

	// Also verify the WS-to-WS handleDial open timeout respects r.clock.
	wsWallStart := time.Now()
	wsClient, _, err := wsconn.DialWith(context.Background(), wsBase+"/dial?target=alice/silent-ws", admission.Header("tok-alice"), srv.Client())
	if err != nil {
		t.Fatalf("WS dial silent-ws: %v", err)
	}
	defer wsClient.Close()
	wsReadErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, rerr := wsClient.Read(buf)
		wsReadErr <- rerr
	}()
	waitBridgeCond(t, 2*time.Second, func() bool {
		return clk.Waiters() >= 1
	}, "WS handleDial open timeout waiter on SimClock")
	clk.Advance(agentSessionOpenTimeout + time.Second)
	select {
	case rerr := <-wsReadErr:
		if rerr == nil {
			t.Fatal("WS dial to silent agent did not close on virtual open timeout")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WS handleDial did not respect r.clock for agentSessionOpenTimeout")
	}
	if elapsed := time.Since(wsWallStart); elapsed > 2*time.Second {
		t.Fatalf("WS handleDial virtual open timeout took %v wall-clock", elapsed)
	}
}

func runDSTBridgeAbruptDisconnect(t *testing.T) {
	t.Helper()

	// Case 1: WS client <-> HTTP agent abrupt WS disconnect mid-transfer while
	// HTTP agent is actively reading/writing, followed by HTTP agent Close.
	t.Run("WSClientDropsMidStream", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		handler := r.Handler()
		srv := httptest.NewServer(handler)
		defer srv.Close()
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

		agentTr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{
			Seed:               2026120591,
			UpDropAfterRelay:   0.15,
			DownTruncateBody:   0.25,
			UpReorderChance:    0.30,
			MaxConsecutiveFail: 2,
		}, func() { runtime.Gosched() })
		agentHC := &http.Client{Transport: agentTr}

		pollCh := make(chan sessionauth.Open, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://relay.sim/h/poll?device=drop-http&inst=i1", nil)
			admission.SetBearer(req, "tok-alice")
			resp, err := agentHC.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var open sessionauth.Open
			if json.NewDecoder(resp.Body).Decode(&open) == nil {
				pollCh <- open
			}
		}()

		waitBridgeCond(t, 2*time.Second, func() bool {
			r.hmu.Lock()
			defer r.hmu.Unlock()
			return r.hagents["alice/drop-http"] != nil
		}, "drop-http registration")

		rawWSClient, _, err := websocket.Dial(context.Background(), wsBase+"/dial?target=alice/drop-http", &websocket.DialOptions{HTTPHeader: admission.Header("tok-alice"), HTTPClient: srv.Client()})
		if err != nil {
			t.Fatalf("WS dial drop-http: %v", err)
		}
		wsClient := wsconn.FromAccepted(context.Background(), rawWSClient)
		var sid string
		select {
		case open := <-pollCh:
			sid = open.Session
		case <-time.After(2 * time.Second):
			_ = wsClient.Close()
			t.Fatal("timed out waiting for open on drop-http")
		}

		agentConn, err := httpconn.DialWithClock(context.Background(), "http://relay.sim", sid, "agent", "tok-alice", agentHC, clk)
		if err != nil {
			_ = wsClient.Close()
			t.Fatalf("dial agentConn: %v", err)
		}
		httpconn.MarkOrdered(agentConn)
		httpconn.MarkWindow(agentConn)

		stopPump := startBridgeClockPump(clk, 300*time.Millisecond)
		defer stopPump()

		payload := bridgeDeterministicPayload(777, 2500<<10)
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, wsClient)
		}()
		go func() {
			defer wg.Done()
			_ = bridgeWriteUneven(wsClient, payload, 11)
		}()
		go func() {
			defer wg.Done()
			_ = bridgeWriteUneven(agentConn, payload, 12)
		}()
		firstRead := make(chan struct{})
		go func() {
			defer wg.Done()
			buf := make([]byte, 333)
			once := sync.Once{}
			for {
				n, err := agentConn.Read(buf)
				if n > 0 {
					once.Do(func() { close(firstRead) })
				}
				if err != nil {
					return
				}
			}
		}()

		select {
		case <-firstRead:
		case <-time.After(5 * time.Second):
			_ = wsClient.Close()
			_ = agentConn.Close()
			t.Fatal("never observed initial bytes before abrupt close")
		}

		// Abruptly sever the WS leg while slabs are in flight in both directions.
		_ = rawWSClient.CloseNow()
		_ = wsClient.Close()
		_ = agentConn.Close()
		wg.Wait()
		stopPump()

		waitBridgeCond(t, 2*time.Second, func() bool {
			return r.session(sid) == nil
		}, "WSClientDropsMidStream session cleanup")

		if got := r.resident.resident(); got != 0 {
			t.Fatalf("leaked residency bytes=%d after abrupt WS client drop", got)
		}
	})

	// Case 2: HTTP client <-> WS agent abrupt WS agent drop mid-transfer, plus
	// verifying zero leak after client closes.
	t.Run("WSAgentDropsMidStream", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		handler := r.Handler()
		srv := httptest.NewServer(handler)
		defer srv.Close()
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

		ctrl := bridgeRegisterWSAgent(t, r, srv, wsBase, "tok-alice", "drop-ws")
		defer ctrl.Close()

		type wsDialed struct {
			raw *websocket.Conn
			nc  net.Conn
		}
		agentCh := make(chan wsDialed, 1)
		go func() {
			var open sessionauth.Open
			if json.NewDecoder(bufio.NewReader(ctrl)).Decode(&open) != nil {
				return
			}
			raw, _, err := websocket.Dial(context.Background(), wsBase+open.URL, &websocket.DialOptions{HTTPHeader: admission.Header("tok-alice"), HTTPClient: srv.Client()})
			if err == nil {
				agentCh <- wsDialed{raw: raw, nc: wsconn.FromAccepted(context.Background(), raw)}
			}
		}()

		clientTr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{
			Seed:               2026120592,
			UpDropAfterRelay:   0.15,
			DownTruncateBody:   0.25,
			UpReorderChance:    0.30,
			MaxConsecutiveFail: 2,
		}, func() { runtime.Gosched() })
		clientHC := &http.Client{Transport: clientTr}

		dialReq, _ := http.NewRequest(http.MethodGet, "http://relay.sim/h/dial?target=alice/drop-ws", nil)
		admission.SetBearer(dialReq, "tok-alice")
		dialResp, err := clientHC.Do(dialReq)
		if err != nil {
			t.Fatalf("/h/dial drop-ws: %v", err)
		}
		var dialOut struct{ Session string }
		_ = json.NewDecoder(dialResp.Body).Decode(&dialOut)
		dialResp.Body.Close()
		sid := dialOut.Session

		var rawWSAgent *websocket.Conn
		var wsAgent net.Conn
		select {
		case d := <-agentCh:
			rawWSAgent, wsAgent = d.raw, d.nc
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for drop-ws agent connect")
		}

		sess := r.session(sid)
		if sess == nil {
			_ = wsAgent.Close()
			t.Fatal("session missing for drop-ws")
		}

		clientConn, err := httpconn.DialWithClock(context.Background(), "http://relay.sim", sid, "client", "tok-alice", clientHC, clk)
		if err != nil {
			_ = wsAgent.Close()
			t.Fatalf("dial clientConn: %v", err)
		}
		httpconn.MarkOrdered(clientConn)
		httpconn.MarkWindow(clientConn)

		payload := bridgeDeterministicPayload(888, 2500<<10)
		var wg sync.WaitGroup
		firstRead := make(chan struct{})
		wg.Add(4)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, wsAgent)
		}()
		go func() {
			defer wg.Done()
			_ = bridgeWriteUneven(clientConn, payload, 21)
		}()
		go func() {
			defer wg.Done()
			_ = bridgeWriteUneven(wsAgent, payload, 22)
		}()
		go func() {
			defer wg.Done()
			buf := make([]byte, 333)
			once := sync.Once{}
			for {
				n, err := clientConn.Read(buf)
				if n > 0 {
					once.Do(func() { close(firstRead) })
				}
				if err != nil {
					return
				}
			}
		}()

		// Wait for bridgeHTTPControllerToWS to enter pipe before advancing SimClock,
		// then start the pumper so a truncated first /h/down can retry immediately.
		waitBridgeCond(t, 2*time.Second, func() bool {
			sess.toClient.ackMu.Lock()
			active := sess.toClient.rlen > 0 || sess.toClient.seq > 0 || len(sess.toClient.assigned) > 0
			sess.toClient.ackMu.Unlock()
			return active
		}, "drop-ws bridge pipe activation")

		stopPump := startBridgeClockPump(clk, 300*time.Millisecond)
		defer stopPump()

		select {
		case <-firstRead:
		case <-time.After(5 * time.Second):
			_ = wsAgent.Close()
			_ = clientConn.Close()
			wg.Wait()
			t.Fatal("never observed initial bytes before abrupt WS agent close")
		}

		_ = rawWSAgent.CloseNow()
		_ = wsAgent.Close()
		_ = clientConn.Close()
		wg.Wait()
		stopPump()

		waitBridgeCond(t, 2*time.Second, func() bool {
			return r.session(sid) == nil
		}, "WSAgentDropsMidStream session cleanup")

		if got := r.resident.resident(); got != 0 {
			t.Fatalf("leaked residency bytes=%d after abrupt WS agent drop", got)
		}
	})

	// Case 3: WS client closes while HTTP agent vanishes without calling /h/close
	// (leaving buffered/unacked slabs on toAgent). Virtual clock reap frees 100%.
	t.Run("AbandonedHTTPAgentReapedViaVirtualClock", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		handler := r.Handler()
		srv := httptest.NewServer(handler)
		defer srv.Close()
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

		cleanTr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{Seed: 3}, nil)
		hc := &http.Client{Transport: cleanTr}

		pollCh := make(chan sessionauth.Open, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://relay.sim/h/poll?device=vanish-http&inst=v1", nil)
			admission.SetBearer(req, "tok-alice")
			resp, err := hc.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var open sessionauth.Open
			if json.NewDecoder(resp.Body).Decode(&open) == nil {
				pollCh <- open
			}
		}()
		waitBridgeCond(t, 2*time.Second, func() bool {
			r.hmu.Lock()
			defer r.hmu.Unlock()
			return r.hagents["alice/vanish-http"] != nil
		}, "vanish-http registration")

		wsClient, _, err := wsconn.DialWith(context.Background(), wsBase+"/dial?target=alice/vanish-http", admission.Header("tok-alice"), srv.Client())
		if err != nil {
			t.Fatalf("WS dial vanish-http: %v", err)
		}
		var sid string
		select {
		case open := <-pollCh:
			sid = open.Session
		case <-time.After(2 * time.Second):
			_ = wsClient.Close()
			t.Fatal("timed out waiting for open on vanish-http")
		}

		// WS client writes 300 KiB into s.toAgent, then abruptly disconnects.
		// HTTP agent downloads seq=1 WITHOUT ever acking or calling /h/close.
		const total = 300 << 10
		if _, err := wsClient.Write(bridgeDeterministicPayload(42, total)); err != nil {
			t.Fatalf("WS client write: %v", err)
		}
		waitBridgeCond(t, 2*time.Second, func() bool {
			return r.resident.resident() >= total
		}, "WS payload buffered on relay")

		// Agent pulls a 64 KiB split chunk (creating both assigned and q.head slabs)
		// and then vanishes without acking or closing.
		downReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://relay.sim/h/down?session=%s&role=agent&ack=0&max=65536", sid), nil)
		admission.SetBearer(downReq, "tok-alice")
		downResp, err := hc.Do(downReq)
		if err != nil {
			t.Fatalf("partial agent down poll: %v", err)
		}
		_, _ = io.Copy(io.Discard, downResp.Body)
		downResp.Body.Close()

		_ = wsClient.Close()
		// Wait for WS pipe to mark session closedAt.
		waitBridgeCond(t, 2*time.Second, func() bool {
			s := r.session(sid)
			return s != nil && r.gracefullyClosed(s)
		}, "WS close marking session drainable")

		if r.resident.resident() == 0 {
			t.Fatal("expected unacked + split-head bytes to still be resident before reap")
		}

		clk.Advance(unackedRetention + time.Minute)
		r.reapHTTP(clk.Now())

		if r.session(sid) != nil {
			t.Fatal("abandoned session survived unackedRetention reap")
		}
		if got := r.resident.resident(); got != 0 {
			t.Fatalf("leaked residency bytes=%d after virtual-clock reap", got)
		}
	})

	// Case 4: httpSessionConn drains a chunkBatch overflowing inline[4] into
	// chunkBatch.extra (>4 pooled slabs), reads halfway into extra with odd reads,
	// and abruptly closes — verifying releaseReadBatchLocked releases only unread
	// slabs with zero double-release panic and zero residency leak.
	t.Run("HTTPSessionConnCloseMidExtraBatch", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		handler := r.Handler()

		sid := "bridge-extra-close"
		s, err := r.newHTTPSession(sid, sessionauth.Open{
			Session:         sid,
			CallerNamespace: "alice",
			OwnerNamespace:  "alice",
		}, delegation.Access{Namespace: "alice"}, "tok-alice")
		if err != nil {
			t.Fatalf("newHTTPSession: %v", err)
		}

		// Queue 10 distinct pooled slabs (overflowing inline[4] into 6 extra entries).
		sizes := []int{4096, 4097, 1024, 4095, 65536, 4096, 2048, 4097, 65535, 1024}
		total := 0
		for _, sz := range sizes {
			total += sz
		}
		data := bridgeDeterministicPayload(2026120588, total)
		off := 0
		for i, sz := range sizes {
			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/h/up?session=%s&role=agent&seq=%d", sid, i+1), bytes.NewReader(data[off:off+sz]))
			req.ContentLength = int64(sz)
			admission.SetBearer(req, "tok-alice")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("upload %d status=%d", i+1, rec.Code)
			}
			off += sz
		}

		conn := r.httpSessionConn(sid, s, "client")
		// Zero-length read must be a safe no-op.
		if n0, err0 := conn.Read(nil); n0 != 0 || err0 != nil {
			t.Fatalf("zero-len httpSessionConn.Read = (%d, %v)", n0, err0)
		}
		// Consume past inline[0..3] (first 4 chunks = 13,312 bytes) and halfway into extra[0] (chunk 5 = 65,536 bytes).
		partialWant := sizes[0] + sizes[1] + sizes[2] + sizes[3] + 1000
		got, err := bridgeReadExact(conn, partialWant)
		if err != nil {
			t.Fatalf("partial read across extra batch: %v", err)
		}
		if !bytes.Equal(got, data[:partialWant]) {
			t.Fatal("partial read across extra batch corrupted")
		}
		// Abruptly close mid-extra chunk, then close agent side too.
		_ = conn.Close()
		s.toAgent.free()
		r.releaseDrainedSession(sid, s)

		if r.session(sid) != nil {
			t.Fatal("session not retired after closing mid-extra batch")
		}
		if got := r.resident.resident(); got != 0 {
			t.Fatalf("leaked residency bytes=%d after mid-extra batch close", got)
		}
	})
}
