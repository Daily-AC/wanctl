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
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/delegation"
	"wanctl/internal/httpconn"
	"wanctl/internal/httpstream"
	"wanctl/internal/sessionauth"
)

func assertQueryParamMatches(t *testing.T, raw, key string) {
	t.Helper()
	vals, _ := url.ParseQuery(raw)
	wantVal := vals.Get(key)
	wantOK := vals.Has(key)
	gotVal, gotOK := queryParam(raw, key)
	if gotOK != wantOK || gotVal != wantVal {
		t.Fatalf("queryParam(%q, %q) = (%q, %v), want (%q, %v) [url.ParseQuery=%#v]",
			raw, key, gotVal, gotOK, wantVal, wantOK, vals)
	}
}

// TestQueryParamMatchesURLParseQueryPBT verifies that zero-alloc queryParam
// matches url.ParseQuery / url.Values.Get+Has across curated edge cases and
// 1,000 randomized adversarial query strings.
func TestQueryParamMatchesURLParseQueryPBT(t *testing.T) {
	curatedQueries := []string{
		"",
		"&",
		"&&&",
		"=",
		"==",
		"=val",
		"==val",
		"want",
		"want=",
		"want=1",
		"&want=1",
		"want=1&",
		"&&&want=1&&&",
		"other=1",
		"want=1&wanted=2",
		"wanted=2&want=1",
		"want=&want=second",
		"want&want=second",
		"want=first&want=second&want=third",
		"want=%ZZ&want=second",
		"want=first&want=%ZZ",
		"want=%2&want=ok",
		"want=%&want=ok",
		"want=1;bad=2&want=good",
		"want=1&want=2;3",
		"a=1;b=2",
		";a=1",
		"a=1;",
		"a;b=1",
		"a=1%3Bb=2",
		"a%3Bb=1",
		"a=%20",
		"a=+",
		"a=%2B",
		"a=%2F",
		"a=hello+world%20%2B%2F",
		"a%20b=1%202",
		"a+b=1+2",
		"a%2Bb=3",
		"a%2Fb=4",
		"a%3Db=c%3Dd",
		"a%26b=c%26d",
		"a=1=2=3",
		"a===",
		"a=&=b",
		"a=%",
		"a=%2",
		"a=%ZZ",
		"a=%0g",
		"a=%g0",
		"a=%%20",
		"a=%25",
		"a=%2520",
		"a=%25ZZ",
		"a%2520=1",
		"%ZZ=1",
		"%2=1",
		"%=1",
		"%ZZ=1&a=ok",
		"a=ok&%ZZ=1",
		"a%ZZ=1",
		"a=%ff%fe%00",
		"%ff=val",
		"k=v1&k%ZZ=v2&k=v3",
		"session=abc123&role=client&ack=42&max=4194304&want=43",
		"device=box-1&inst=inst-1&wanctl_version=&opencu_version=1.2.3",
		"target=alice%2Fbox+1&role=agent",
	}

	probeKeys := []string{
		"", "a", "b", "k", "want", "wanted", "other", "ack", "seq", "max",
		"session", "role", "device", "inst", "target", "wanctl_version", "opencu_version",
		"a b", "a+b", "a/b", "a=b", "a&b", "a;b", "%20", "a%20", "%ZZ", "a%ZZ", "\xff", "missing",
	}

	checks := 0
	for _, raw := range curatedQueries {
		vals, _ := url.ParseQuery(raw)
		for k := range vals {
			assertQueryParamMatches(t, raw, k)
			checks++
		}
		for _, k := range probeKeys {
			assertQueryParamMatches(t, raw, k)
			checks++
		}
	}

	// Deterministic 1,000-case randomized PBT mixing structured query mutation
	// and unconstrained adversarial alphabet strings.
	rng := rand.New(rand.NewPCG(20261205, 0x9e3779b97f4a7c15))
	keyTokens := []string{
		"", "a", "b", "want", "ack", "seq", "role", "session",
		"a+b", "a%20b", "a%2Bb", "a%2Fb", "a%3Db", "a%26b", "a%3Bb", "a%2520",
		"a;b", "%ZZ", "%2", "%", "k%0g", "%ff", "中文",
	}
	valTokens := []string{
		"", "0", "1", "42", "client", "hello+world", "%20", "+", "%2B", "%2F", "%25", "%2520",
		"1=2=3", "===", "x;y", "x%3By", "%ZZ", "%2", "%", "%%20", "%0g", "%ff%00",
		"foo&bar", "a+b%20c%2Bd%2Fe", "中文",
	}
	rawAlphabet := []byte("ab01=&;%+/%Z g?\r\n\x00/#")

	const randomCases = 1000
	for i := 0; i < randomCases; i++ {
		var raw string
		if i%2 == 0 {
			// Structured query with edge-case segments, empty segments, duplicates, semicolons, and bad escapes.
			nSeg := rng.IntN(10)
			var sb strings.Builder
			for s := 0; s < nSeg; s++ {
				if s > 0 {
					if rng.IntN(8) == 0 {
						sb.WriteByte(';')
					} else {
						sb.WriteByte('&')
					}
				}
				switch rng.IntN(10) {
				case 0:
					// Empty segment (leading/trailing/consecutive '&')
				case 1:
					// Bare key with no '='
					sb.WriteString(keyTokens[rng.IntN(len(keyTokens))])
				case 2:
					// Multiple '=' in value
					sb.WriteString(keyTokens[rng.IntN(len(keyTokens))])
					sb.WriteByte('=')
					sb.WriteString(valTokens[rng.IntN(len(valTokens))])
					sb.WriteByte('=')
					sb.WriteString(valTokens[rng.IntN(len(valTokens))])
				default:
					sb.WriteString(keyTokens[rng.IntN(len(keyTokens))])
					sb.WriteByte('=')
					sb.WriteString(valTokens[rng.IntN(len(valTokens))])
				}
			}
			raw = sb.String()
		} else {
			// Unconstrained random string over adversarial ASCII + control bytes.
			n := rng.IntN(48)
			buf := make([]byte, n)
			for j := range buf {
				buf[j] = rawAlphabet[rng.IntN(len(rawAlphabet))]
			}
			raw = string(buf)
		}

		vals, _ := url.ParseQuery(raw)
		for k := range vals {
			assertQueryParamMatches(t, raw, k)
			checks++
		}
		for _, k := range probeKeys {
			assertQueryParamMatches(t, raw, k)
			checks++
		}
	}

	if checks < 5000 {
		t.Fatalf("too few PBT checks executed: %d", checks)
	}
	t.Logf("queryParam PBT matched url.ParseQuery across %d curated + %d random queries (%d total checks)",
		len(curatedQueries), randomCases, checks)
}

var slabPathologicalSizes = []int{
	1, 4095, 4096, 4097,
	65535, 65536, 65537,
	262144, 1048576, 3145729,
}

func slabReadWithPattern(r io.Reader, wantLen int, bufSizes []int) ([]byte, error) {
	out := make([]byte, wantLen)
	off := 0
	step := 0
	for off < wantLen {
		if step == 1 {
			// Exercise zero-length Read while c.leftoverSlab may be held.
			n0, err0 := r.Read(nil)
			if n0 != 0 || err0 != nil {
				return out[:off], fmt.Errorf("zero-len Read returned (%d, %v)", n0, err0)
			}
		}
		sz := bufSizes[step%len(bufSizes)]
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

func slabWriteChunks(w io.Writer, data []byte, sizes []int) error {
	if n0, err0 := w.Write(nil); n0 != 0 || err0 != nil {
		return fmt.Errorf("zero-len Write returned (%d, %v)", n0, err0)
	}
	off := 0
	for _, sz := range sizes {
		if off+sz > len(data) {
			return fmt.Errorf("write schedule exceeds payload (%d+%d > %d)", off, sz, len(data))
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
	if off != len(data) {
		return fmt.Errorf("write schedule short: wrote %d of %d", off, len(data))
	}
	return nil
}

func sumInts(xs []int) int {
	total := 0
	for _, x := range xs {
		total += x
	}
	return total
}

func newDirectHTTPClient(base *http.Client) (*http.Client, func()) {
	tr := base.Transport.(*http.Transport).Clone()
	tr.MaxIdleConns = 32
	tr.MaxIdleConnsPerHost = 16
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}, tr.CloseIdleConnections
}

// TestSlabPoolStressOddSizesPartialReadsAndRetries hammers httpconn <-> relay
// <-> httpconn under -race with pathological slab-boundary sizes, 1-byte /
// 333-byte / 131072-byte Read buffers (forcing q.head slab splits and
// c.leftoverSlab retention), real early-503 retries without draining req.Body,
// post-commit 503 dedup retries, and abrupt mid-stream Close(), asserting
// exact byte-for-byte integrity and zero r.resident byte leaks.
func TestSlabPoolStressOddSizesPartialReadsAndRetries(t *testing.T) {
	t.Parallel()
	t.Run("OddSizes_PartialReads_Early503_ConcurrentSessions", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		baseHandler := r.Handler()

		type attemptKey struct {
			sid  string
			role string
			seq  uint64
		}
		var (
			attMu      sync.Mutex
			attempts   = make(map[attemptKey]int)
			early503s  atomic.Int64
			post503s   atomic.Int64
			downSplits atomic.Int64
		)

		// Middleware over real TCP httptest.NewServer:
		//  - Early 503 WITHOUT reading req.Body on selected /h/up requests so
		//    http.Transport's real writeLoop races against client.Do returning
		//    and retrying on the same refcounted upSlab.
		//  - Post-relay 503 AFTER baseHandler commits seq so retry hits relay's
		//    errRepeatWrite dedup path without double-queuing or leaking slabs.
		mw := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/h/up" {
				raw := req.URL.RawQuery
				sid, _ := queryParam(raw, "session")
				role, _ := queryParam(raw, "role")
				seqStr, _ := queryParam(raw, httpconn.UpSeqParam)
				seq, _ := strconv.ParseUint(seqStr, 10, 64)
				if seq > 0 {
					key := attemptKey{sid: sid, role: role, seq: seq}
					attMu.Lock()
					attempts[key]++
					att := attempts[key]
					attMu.Unlock()

					if att == 1 && (seq == 2 || seq == 5 || seq%6 == 0) {
						// Early 503: DO NOT read req.Body!
						early503s.Add(1)
						w.Header().Set(httpconn.UpSeqCapabilityHeader, "1")
						w.Header().Set(httpconn.DownWindowCapabilityHeader, strconv.Itoa(httpconn.DownWindowSize))
						http.Error(w, "injected early 503", http.StatusServiceUnavailable)
						return
					}
					if att == 1 && (seq == 3 || seq == 4 || seq%6 == 3) {
						// Post-commit 503: let relay commit the slab, then tell client 503.
						rec := httptest.NewRecorder()
						baseHandler.ServeHTTP(rec, req)
						if rec.Code == http.StatusOK {
							post503s.Add(1)
							w.Header().Set(httpconn.UpSeqCapabilityHeader, "1")
							w.Header().Set(httpconn.DownWindowCapabilityHeader, strconv.Itoa(httpconn.DownWindowSize))
							http.Error(w, "injected post-commit 503", http.StatusServiceUnavailable)
							return
						}
						for k, vs := range rec.Header() {
							w.Header()[k] = append([]string(nil), vs...)
						}
						w.WriteHeader(rec.Code)
						_, _ = w.Write(rec.Body.Bytes())
						return
					}
				}
			}
			if req.URL.Path == "/h/down" {
				downSplits.Add(1)
			}
			baseHandler.ServeHTTP(w, req)
		})

		srv := httptest.NewServer(mw)
		defer srv.Close()

		stopPump := startBridgeClockPump(clk, 250*time.Millisecond)
		defer stopPump()

		smallBoundary := []int{1, 4095, 4096, 4097, 65535, 65536, 65537}
		largeBoundary := []int{262144, 1048576, 3145729}
		reversedAll := make([]int, len(slabPathologicalSizes))
		for i := range slabPathologicalSizes {
			reversedAll[i] = slabPathologicalSizes[len(slabPathologicalSizes)-1-i]
		}
		shuffledAll := []int{4097, 1048576, 1, 65535, 3145729, 4095, 262144, 65537, 4096, 65536}

		type sessionSpec struct {
			sid          string
			c2aSizes     []int
			a2cSizes     []int
			agentReadBuf []int
			clientReadBf []int
		}
		specs := []sessionSpec{
			{
				sid:          "stress-1byte-and-333",
				c2aSizes:     smallBoundary,
				a2cSizes:     largeBoundary,
				agentReadBuf: []int{1}, // strict 1-byte reads over 208,907 bytes
				clientReadBf: []int{333},
			},
			{
				sid:          "stress-all-333-128k",
				c2aSizes:     slabPathologicalSizes,
				a2cSizes:     slabPathologicalSizes,
				agentReadBuf: []int{131072},
				clientReadBf: []int{333},
			},
			{
				sid:          "stress-reversed-128k-rot",
				c2aSizes:     reversedAll,
				a2cSizes:     reversedAll,
				agentReadBuf: []int{1, 333, 131072},
				clientReadBf: []int{131072},
			},
			{
				sid:          "stress-shuffled-rot",
				c2aSizes:     shuffledAll,
				a2cSizes:     shuffledAll,
				agentReadBuf: []int{333, 1, 131072},
				clientReadBf: []int{1, 333, 131072},
			},
		}

		// Launch all 4 sessions concurrently so they actively share and recycle
		// the global upSlabPool, downSlabPools, and relay uploadSlabTiers.
		var (
			sessWG sync.WaitGroup
			errCh  = make(chan error, len(specs)*4)
		)
		for idx, spec := range specs {
			spec := spec
			idx := idx
			if _, err := r.newHTTPSession(spec.sid, sessionauth.Open{
				Session:         spec.sid,
				CallerNamespace: "alice",
				OwnerNamespace:  "alice",
			}, delegation.Access{Namespace: "alice"}, "tok-alice"); err != nil {
				t.Fatalf("newHTTPSession %s: %v", spec.sid, err)
			}

			sessWG.Add(1)
			go func() {
				defer sessWG.Done()
				clientHC, closeClientTr := newDirectHTTPClient(srv.Client())
				defer closeClientTr()
				agentHC, closeAgentTr := newDirectHTTPClient(srv.Client())
				defer closeAgentTr()

				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()

				clientConn, err := httpconn.DialWithClock(ctx, srv.URL, spec.sid, "client", "tok-alice", clientHC, clk)
				if err != nil {
					errCh <- fmt.Errorf("%s dial client: %w", spec.sid, err)
					return
				}
				agentConn, err := httpconn.DialWithClock(ctx, srv.URL, spec.sid, "agent", "tok-alice", agentHC, clk)
				if err != nil {
					_ = clientConn.Close()
					errCh <- fmt.Errorf("%s dial agent: %w", spec.sid, err)
					return
				}
				httpconn.MarkOrdered(clientConn)
				httpconn.MarkWindow(clientConn)
				httpconn.MarkOrdered(agentConn)
				httpconn.MarkWindow(agentConn)

				c2a := bridgeDeterministicPayload(uint64(1000+idx*10+1), sumInts(spec.c2aSizes))
				a2c := bridgeDeterministicPayload(uint64(1000+idx*10+2), sumInts(spec.a2cSizes))
				wantC2A := sha256.Sum256(c2a)
				wantA2C := sha256.Sum256(a2c)

				var (
					ioWG   sync.WaitGroup
					gotC2A []byte
					gotA2C []byte
				)
				ioWG.Add(4)
				go func() {
					defer ioWG.Done()
					if err := slabWriteChunks(clientConn, c2a, spec.c2aSizes); err != nil {
						errCh <- fmt.Errorf("%s client write: %w", spec.sid, err)
					}
				}()
				go func() {
					defer ioWG.Done()
					if err := slabWriteChunks(agentConn, a2c, spec.a2cSizes); err != nil {
						errCh <- fmt.Errorf("%s agent write: %w", spec.sid, err)
					}
				}()
				go func() {
					defer ioWG.Done()
					got, err := slabReadWithPattern(agentConn, len(c2a), spec.agentReadBuf)
					if err != nil {
						errCh <- fmt.Errorf("%s agent read: %w", spec.sid, err)
						return
					}
					gotC2A = got
				}()
				go func() {
					defer ioWG.Done()
					got, err := slabReadWithPattern(clientConn, len(a2c), spec.clientReadBf)
					if err != nil {
						errCh <- fmt.Errorf("%s client read: %w", spec.sid, err)
						return
					}
					gotA2C = got
				}()

				ioWG.Wait()
				if err := clientConn.Close(); err != nil {
					errCh <- fmt.Errorf("%s client close: %w", spec.sid, err)
				}
				if err := agentConn.Close(); err != nil {
					errCh <- fmt.Errorf("%s agent close: %w", spec.sid, err)
				}

				if len(gotC2A) > 0 && (sha256.Sum256(gotC2A) != wantC2A || !bytes.Equal(gotC2A, c2a)) {
					errCh <- fmt.Errorf("%s client->agent corrupted (got=%d want=%d)", spec.sid, len(gotC2A), len(c2a))
				}
				if len(gotA2C) > 0 && (sha256.Sum256(gotA2C) != wantA2C || !bytes.Equal(gotA2C, a2c)) {
					errCh <- fmt.Errorf("%s agent->client corrupted (got=%d want=%d)", spec.sid, len(gotA2C), len(a2c))
				}
			}()
		}

		sessWG.Wait()
		stopPump()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		if early503s.Load() == 0 {
			t.Fatal("expected early 503 retries without body drain to fire (0 injected)")
		}
		if post503s.Load() == 0 {
			t.Fatal("expected post-commit 503 dedup retries to fire (0 injected)")
		}

		for _, spec := range specs {
			waitBridgeCond(t, 2*time.Second, func() bool {
				return r.session(spec.sid) == nil
			}, "session retirement for "+spec.sid)
		}
		if got := r.resident.resident(); got != 0 {
			t.Fatalf("leaked relay residency bytes=%d after concurrent slab stress", got)
		}
		t.Logf("concurrent slab stress passed: early503=%d post503=%d downPolls=%d",
			early503s.Load(), post503s.Load(), downSplits.Load())
	})

	t.Run("HeadSlabSplits_MultiReplay_And_ConcurrentAck", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		handler := r.Handler()

		sid := "head-split-stress"
		sess, err := r.newHTTPSession(sid, sessionauth.Open{
			Session:         sid,
			CallerNamespace: "alice",
			OwnerNamespace:  "alice",
		}, delegation.Access{Namespace: "alice"}, "tok-alice")
		if err != nil {
			t.Fatalf("newHTTPSession: %v", err)
		}

		// Upload a full 1 MiB slab (1048576) plus odd boundary slabs (12 chunks total,
		// including empty 0-byte chunks and chunked ContentLength=-1 nil-slab chunks)
		// out-of-order so q.seqHeld, uploadSlabTiers (4 KiB / 64 KiB / 256 KiB / 1 MiB),
		// AND chunkBatch.extra (>4 chunks in one batch!) are all heavily exercised.
		uploadSizes := []int{1, 0, 4095, 4096, 4097, 65535, 65536, 65537, 262144, 1048576, 17, 4097}
		totalBytes := sumInts(uploadSizes)
		wantStream := bridgeDeterministicPayload(2026120511, totalBytes)
		wantDigest := sha256.Sum256(wantStream)

		// Also inject invalid / aborted uploads BEFORE valid ones to verify slab &
		// residency cleanup on error paths (400 truncated body, 413 oversized, 503 out-of-window).
		{
			// 1) Truncated body with declared ContentLength=65536 (readUpload allocates slab, hits EOF, must release + unreserve).
			truncReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/h/up?session=%s&role=agent&seq=1", sid), bytes.NewReader(make([]byte, 100)))
			truncReq.ContentLength = 65536
			admission.SetBearer(truncReq, "tok-alice")
			truncRec := httptest.NewRecorder()
			handler.ServeHTTP(truncRec, truncReq)
			if truncRec.Code != http.StatusBadRequest {
				t.Fatalf("truncated upload status=%d, want 400", truncRec.Code)
			}
			// 2) Oversized ContentLength > maxUploadBytes -> 413.
			bigReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/h/up?session=%s&role=agent&seq=1", sid), http.NoBody)
			bigReq.ContentLength = maxUploadBytes + 1
			admission.SetBearer(bigReq, "tok-alice")
			bigRec := httptest.NewRecorder()
			handler.ServeHTTP(bigRec, bigReq)
			if bigRec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("oversized upload status=%d, want 413", bigRec.Code)
			}
			// 3) Out-of-window seq -> 503.
			oowReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/h/up?session=%s&role=agent&seq=999", sid), bytes.NewReader([]byte("oow")))
			oowReq.ContentLength = 3
			admission.SetBearer(oowReq, "tok-alice")
			oowRec := httptest.NewRecorder()
			handler.ServeHTTP(oowRec, oowReq)
			if oowRec.Code != http.StatusServiceUnavailable {
				t.Fatalf("out-of-window upload status=%d, want 503", oowRec.Code)
			}
			if got := r.resident.resident(); got != 0 {
				t.Fatalf("residency leaked after rejected uploads: %d", got)
			}
		}

		type seqChunk struct {
			seq     uint64
			data    []byte
			chunked bool // ContentLength = -1 (nil-slab path mixed with pooled slabs)
		}
		chunks := make([]seqChunk, 0, len(uploadSizes))
		off := 0
		for i, sz := range uploadSizes {
			chunks = append(chunks, seqChunk{
				seq:     uint64(i + 1),
				data:    wantStream[off : off+sz],
				chunked: i == 4 || i == 10, // mix unpooled chunked bodies with pooled slabs
			})
			off += sz
		}

		// Deliver uploads in intentionally scrambled order to exercise q.seqHeld
		// slab ownership (including empty 0-byte chunk in seqHeld!) + repeat-write dedup.
		uploadOrder := []int{2, 1, 0, 5, 4, 3, 8, 7, 6, 11, 10, 9}
		for _, idx := range uploadOrder {
			ch := chunks[idx]
			for attempt := 0; attempt < 2; attempt++ {
				// Second attempt repeats the exact same seq to stress errRepeatWrite slab cleanup.
				req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/h/up?session=%s&role=agent&seq=%d", sid, ch.seq), bytes.NewReader(ch.data))
				if ch.chunked {
					req.ContentLength = -1
				} else {
					req.ContentLength = int64(len(ch.data))
				}
				admission.SetBearer(req, "tok-alice")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("upload seq=%d attempt=%d status=%d body=%q", ch.seq, attempt, rec.Code, rec.Body.String())
				}
			}
		}

		if got := r.resident.resident(); got != int64(totalBytes) {
			t.Fatalf("residency after scrambled uploads = %d, want %d", got, totalBytes)
		}

		// First drain with a 512 KiB cap so >4 queued chunks coalesce into a SINGLE
		// chunkBatch overflowing inline[4] into chunkBatch.extra AND splitting the
		// 1 MiB slab into q.head! Then concurrently replay that extra-bearing batch
		// while another goroutine runs dropAcked on it.
		var reassembled []byte
		var ack uint64
		var seq uint64
		splitCaps := []int{524288, 1, 333, 333, 4095, 4097, 333, 65537, 131072}
		pollStep := 0

		doDown := func(ctx context.Context, ackParam, wantParam uint64, maxCap int) (int, uint64, []byte) {
			rawURL := fmt.Sprintf("/h/down?session=%s&role=client&ack=%d&max=%d", sid, ackParam, maxCap)
			if wantParam > 0 {
				rawURL += fmt.Sprintf("&want=%d", wantParam)
			}
			req := httptest.NewRequest(http.MethodGet, rawURL, nil).WithContext(ctx)
			admission.SetBearer(req, "tok-alice")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			gotSeq, _ := strconv.ParseUint(rec.Header().Get(httpconn.DownSeqHeader), 10, 64)
			return rec.Code, gotSeq, rec.Body.Bytes()
		}

		// Pull windowed chunks 4 at a time, replaying earlier chunks concurrently
		// while another goroutine advances ack to hammer chunkBatch.retainAll/releaseAll.
		for len(reassembled) < totalBytes {
			// Take a 4-chunk window concurrently with odd max= caps (forcing q.head splits).
			type winRes struct {
				want uint64
				seq  uint64
				code int
				body []byte
			}
			baseWant := seq + 1
			res := make([]winRes, httpconn.DownWindowSize)
			winCtx, winCancel := context.WithCancel(context.Background())
			var remInQueue atomic.Int64
			remInQueue.Store(int64(totalBytes - len(reassembled)))
			var wg sync.WaitGroup
			for lane := 0; lane < httpconn.DownWindowSize; lane++ {
				lane := lane
				w := baseWant + uint64(lane)
				capBytes := splitCaps[(pollStep+lane)%len(splitCaps)]
				wg.Add(1)
				go func() {
					defer wg.Done()
					code, s, b := doDown(winCtx, ack, w, capBytes)
					res[lane] = winRes{want: w, seq: s, code: code, body: b}
					// Mirror httpconn.stopBatch: a short chunk or exact exhaustion
					// drains the queue, so cancel trailing prefetch lanes.
					if code == http.StatusOK && (len(b) < capBytes || remInQueue.Add(-int64(len(b))) <= 0) {
						winCancel()
					}
				}()
			}
			wg.Wait()
			winCancel()
			pollStep += httpconn.DownWindowSize

			var gotAny bool
			for _, rItem := range res {
				if rItem.code == http.StatusOK && len(rItem.body) > 0 {
					if rItem.seq != rItem.want {
						t.Fatalf("windowed down want=%d got seq=%d", rItem.want, rItem.seq)
					}
					reassembled = append(reassembled, rItem.body...)
					seq = rItem.seq
					gotAny = true
				}
			}
			if !gotAny {
				break
			}

			// Race a replay of baseWant (including iteration 1's chunkBatch.extra
			// >4-slab batch!) directly against dropAcked(baseWant), stressing
			// concurrent chunkBatch.writeTo / retainAll / releaseAll on shared extra.
			if res[0].code == http.StatusOK && len(res[0].body) > 0 {
				replayTarget := res[0].want
				wantBody := res[0].body
				var rwg sync.WaitGroup
				rwg.Add(2)
				var replayBody []byte
				var replayCode int
				go func() {
					defer rwg.Done()
					replayCode, _, replayBody = doDown(context.Background(), ack, replayTarget, 524288)
				}()
				go func() {
					defer rwg.Done()
					sess.toClient.ackMu.Lock()
					sess.toClient.dropAcked(replayTarget)
					sess.toClient.ackMu.Unlock()
				}()
				rwg.Wait()
				switch replayCode {
				case http.StatusOK:
					if !bytes.Equal(replayBody, wantBody) {
						t.Fatalf("concurrent replay of seq=%d corrupted: got %d bytes, want %d", replayTarget, len(replayBody), len(wantBody))
					}
				case http.StatusNoContent:
					// dropAcked won the lock before replay; stale want returns 204.
				default:
					t.Fatalf("concurrent replay of seq=%d unexpected status=%d", replayTarget, replayCode)
				}
			}
			ack = seq
			if len(reassembled) >= totalBytes {
				// Final ack release via dropAcked on close.
				break
			}
		}

		// Close via /h/close from both sides so final unacked seq is freed and retired.
		for _, role := range []string{"client", "agent"} {
			req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/h/close?session=%s&role=%s", sid, role), nil)
			admission.SetBearer(req, "tok-alice")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
				t.Fatalf("/h/close role=%s status=%d", role, rec.Code)
			}
		}

		if sha256.Sum256(reassembled) != wantDigest || !bytes.Equal(reassembled, wantStream) {
			t.Fatalf("head-split reassembly corrupted: got=%d want=%d", len(reassembled), len(wantStream))
		}
		if r.session(sid) != nil {
			t.Fatal("head-split session not retired after both sides closed")
		}
		if got := r.resident.resident(); got != 0 {
			t.Fatalf("leaked relay residency bytes=%d after head-split stress", got)
		}
	})

	t.Run("AbruptCloseMidStream_NoCorruptionOrLeak", func(t *testing.T) {
		clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
		r := New(EnvTokenStore("tok-alice:alice"))
		r.SetClock(clk)
		handler := r.Handler()

		// Wrap handler with real-TCP early-503 server for half the iterations and
		// ChaosTransport (truncation + drop + reorder) for the other half.
		var earlyFlag atomic.Int64
		earlySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/h/up" && earlyFlag.Add(1)%3 == 1 {
				w.Header().Set(httpconn.UpSeqCapabilityHeader, "1")
				http.Error(w, "early 503", http.StatusServiceUnavailable)
				return
			}
			handler.ServeHTTP(w, req)
		}))
		defer earlySrv.Close()

		payload := bridgeDeterministicPayload(2026120599, 3145729) // 3 MiB + 1 byte

		for iter := 0; iter < 8; iter++ {
			sid := fmt.Sprintf("abrupt-close-%d", iter)
			if _, err := r.newHTTPSession(sid, sessionauth.Open{
				Session:         sid,
				CallerNamespace: "alice",
				OwnerNamespace:  "alice",
			}, delegation.Access{Namespace: "alice"}, "tok-alice"); err != nil {
				t.Fatalf("iter=%d newHTTPSession: %v", iter, err)
			}

			var (
				baseURL     string
				clientHC    *http.Client
				agentHC     *http.Client
				closeClient = func() {}
				closeAgent  = func() {}
			)
			if iter%2 == 0 {
				baseURL = earlySrv.URL
				clientHC, closeClient = newDirectHTTPClient(earlySrv.Client())
				agentHC, closeAgent = newDirectHTTPClient(earlySrv.Client())
			} else {
				baseURL = "http://relay.sim"
				cTr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{
					Seed:               uint64(5000 + iter),
					UpDropAfterRelay:   0.20,
					DownTruncateBody:   0.25,
					UpReorderChance:    0.35,
					MaxConsecutiveFail: 2,
				}, func() { runtime.Gosched() })
				aTr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{
					Seed:               uint64(6000 + iter),
					UpDropAfterRelay:   0.20,
					DownTruncateBody:   0.25,
					UpReorderChance:    0.35,
					MaxConsecutiveFail: 2,
				}, func() { runtime.Gosched() })
				clientHC = &http.Client{Transport: cTr}
				agentHC = &http.Client{Transport: aTr}
			}

			stopPump := startBridgeClockPump(clk, 250*time.Millisecond)

			clientConn, err := httpconn.DialWithClock(context.Background(), baseURL, sid, "client", "tok-alice", clientHC, clk)
			if err != nil {
				stopPump()
				closeClient()
				closeAgent()
				t.Fatalf("iter=%d dial client: %v", iter, err)
			}
			agentConn, err := httpconn.DialWithClock(context.Background(), baseURL, sid, "agent", "tok-alice", agentHC, clk)
			if err != nil {
				_ = clientConn.Close()
				stopPump()
				closeClient()
				closeAgent()
				t.Fatalf("iter=%d dial agent: %v", iter, err)
			}
			httpconn.MarkOrdered(clientConn)
			httpconn.MarkWindow(clientConn)
			httpconn.MarkOrdered(agentConn)
			httpconn.MarkWindow(agentConn)

			firstRead := make(chan struct{})
			var firstOnce sync.Once
			var wg sync.WaitGroup
			wg.Add(4)
			go func() {
				defer wg.Done()
				_, _ = clientConn.Write(payload)
			}()
			go func() {
				defer wg.Done()
				_, _ = agentConn.Write(payload)
			}()
			readBufSize := []int{1, 333, 131072}[iter%3]
			go func() {
				defer wg.Done()
				buf := make([]byte, readBufSize)
				for {
					n, err := agentConn.Read(buf)
					if n > 0 {
						firstOnce.Do(func() { close(firstRead) })
					}
					if err != nil {
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				buf := make([]byte, readBufSize)
				for {
					n, err := clientConn.Read(buf)
					if n > 0 {
						firstOnce.Do(func() { close(firstRead) })
					}
					if err != nil {
						return
					}
				}
			}()

			select {
			case <-firstRead:
			case <-time.After(5 * time.Second):
				_ = clientConn.Close()
				_ = agentConn.Close()
				wg.Wait()
				stopPump()
				closeClient()
				closeAgent()
				t.Fatalf("iter=%d timed out waiting for partial stream before abrupt Close", iter)
			}

			// Exercise four distinct abrupt close orderings while leftoverSlab,
			// prefetch batches, upSlab retries, and relay slabs are all hot.
			switch iter % 4 {
			case 0:
				_ = clientConn.Close()
				_ = agentConn.Close()
			case 1:
				_ = agentConn.Close()
				_ = clientConn.Close()
			case 2:
				var cwg sync.WaitGroup
				cwg.Add(2)
				go func() { defer cwg.Done(); _ = clientConn.Close() }()
				go func() { defer cwg.Done(); _ = agentConn.Close() }()
				cwg.Wait()
			case 3:
				// Only close client; let agent read hit EOF, then close agent OR reap.
				_ = clientConn.Close()
				_ = agentConn.Close()
			}

			wg.Wait()
			stopPump()
			closeClient()
			closeAgent()

			// If any residual unacked state remained because a close race occurred,
			// advance virtual clock past unackedRetention and reap, or expect immediate retirement.
			if r.session(sid) != nil {
				clk.Advance(unackedRetention + time.Minute)
				r.reapHTTP(clk.Now())
			}
			if r.session(sid) != nil {
				t.Fatalf("iter=%d session %q still registered after teardown", iter, sid)
			}
			if got := r.resident.resident(); got != 0 {
				t.Fatalf("iter=%d leaked relay residency bytes=%d after abrupt Close", iter, got)
			}
		}

		// Post-chaos sanity check: run a clean transfer using the exact same global
		// slab pools to prove no pooled upSlab/downSlab/bufSlab was corrupted or
		// left with broken refcounts by the abrupt closes above.
		verifySid := "post-abrupt-verify"
		if _, err := r.newHTTPSession(verifySid, sessionauth.Open{
			Session:         verifySid,
			CallerNamespace: "alice",
			OwnerNamespace:  "alice",
		}, delegation.Access{Namespace: "alice"}, "tok-alice"); err != nil {
			t.Fatalf("post-abrupt newHTTPSession: %v", err)
		}
		cleanTr := httpstream.NewChaosTransport(handler, httpstream.ChaosConfig{Seed: 9001}, nil)
		cleanHC := &http.Client{Transport: cleanTr}
		cConn, err := httpconn.DialWithClock(context.Background(), "http://relay.sim", verifySid, "client", "tok-alice", cleanHC, clk)
		if err != nil {
			t.Fatalf("post-abrupt dial client: %v", err)
		}
		aConn, err := httpconn.DialWithClock(context.Background(), "http://relay.sim", verifySid, "agent", "tok-alice", cleanHC, clk)
		if err != nil {
			_ = cConn.Close()
			t.Fatalf("post-abrupt dial agent: %v", err)
		}
		httpconn.MarkOrdered(cConn)
		httpconn.MarkWindow(cConn)
		httpconn.MarkOrdered(aConn)
		httpconn.MarkWindow(aConn)

		verifySizes := []int{1, 4096, 65536, 262144, 1048576, 3145729}
		verifyData := bridgeDeterministicPayload(2026120577, sumInts(verifySizes))
		wantSum := sha256.Sum256(verifyData)

		var (
			vwg    sync.WaitGroup
			gotA   []byte
			gotC   []byte
			vErrCh = make(chan error, 4)
		)
		vwg.Add(4)
		go func() {
			defer vwg.Done()
			if err := slabWriteChunks(cConn, verifyData, verifySizes); err != nil {
				vErrCh <- err
			}
		}()
		go func() {
			defer vwg.Done()
			if err := slabWriteChunks(aConn, verifyData, verifySizes); err != nil {
				vErrCh <- err
			}
		}()
		go func() {
			defer vwg.Done()
			var err error
			gotA, err = slabReadWithPattern(aConn, len(verifyData), []int{333, 131072})
			if err != nil {
				vErrCh <- err
			}
		}()
		go func() {
			defer vwg.Done()
			var err error
			gotC, err = slabReadWithPattern(cConn, len(verifyData), []int{131072, 333})
			if err != nil {
				vErrCh <- err
			}
		}()
		vwg.Wait()
		_ = cConn.Close()
		_ = aConn.Close()
		close(vErrCh)
		for err := range vErrCh {
			t.Fatalf("post-abrupt verification transfer failed: %v", err)
		}
		if sha256.Sum256(gotA) != wantSum || sha256.Sum256(gotC) != wantSum {
			t.Fatal("post-abrupt verification detected slab pool corruption")
		}
		waitBridgeCond(t, 2*time.Second, func() bool {
			return r.session(verifySid) == nil
		}, "post-abrupt session retirement")
		if got := r.resident.resident(); got != 0 {
			t.Fatalf("post-abrupt leaked residency bytes=%d", got)
		}
	})
}
