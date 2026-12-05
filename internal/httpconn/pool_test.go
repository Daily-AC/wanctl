package httpconn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWriteStreamingCrossesBatchBoundariesAndCapsPending(t *testing.T) {
	var (
		mu       sync.Mutex
		received = make(map[uint64][]byte)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/h/up":
			seq, _ := strconv.ParseUint(r.URL.Query().Get(UpSeqParam), 10, 64)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mu.Lock()
			received[seq] = body
			mu.Unlock()
			w.Header().Set(UpSeqCapabilityHeader, "1")
			w.WriteHeader(http.StatusOK)
		case "/h/close":
			if seqStr := r.URL.Query().Get(UpSeqParam); seqStr != "" {
				seq, _ := strconv.ParseUint(seqStr, 10, 64)
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				received[seq] = body
				mu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	nc, err := Dial(t.Context(), srv.URL, "s-stream", "client", "tok")
	if err != nil {
		t.Fatal(err)
	}
	MarkOrdered(nc)
	c := nc.(*conn)

	// Build deterministic payload and write it in awkward chunk sizes that
	// exercise every Write path: partial pending fill, pending+prefix batch
	// assembly, direct multi-batch slice copy, and trailing tail.
	const total = 5*writeBatchBytes + 12345
	payload := make([]byte, total)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}

	sizes := []int{
		100 << 10,              // stays in c.pending
		2*writeBatchBytes + 17, // drains c.pending + 2 full batches + tail
		writeBatchBytes,        // pending+prefix batch + tail
		512 << 10,              // accumulates in c.pending
	}
	off := 0
	for _, sz := range sizes {
		if _, err := nc.Write(payload[off : off+sz]); err != nil {
			t.Fatalf("Write(%d): %v", sz, err)
		}
		off += sz
	}
	if _, err := nc.Write(payload[off:]); err != nil {
		t.Fatalf("Write(rest): %v", err)
	}
	if err := c.flushWrites(); err != nil {
		t.Fatalf("flushWrites: %v", err)
	}
	c.writeM.Lock()
	pendingCap := cap(c.pending)
	c.writeM.Unlock()
	if pendingCap > maxRetainedPending {
		t.Fatalf("cap(c.pending) after flush = %d, want <= %d", pendingCap, maxRetainedPending)
	}
	if err := nc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	var got []byte
	for seq := uint64(1); seq <= uint64(len(received)); seq++ {
		got = append(got, received[seq]...)
	}
	mu.Unlock()
	if sha256.Sum256(got) != sha256.Sum256(payload) {
		t.Fatalf("reassembled %d bytes (want %d), digest mismatch", len(got), len(payload))
	}
}

// Regression test for refcounted upSlab safety under -race: when a relay
// replies 503 early without reading a 1 MiB /h/up request body, http.Transport's
// writeLoop may still be reading req.Body after client.Do returns. Retries and
// subsequent writes must never race with that in-flight writeLoop.
func TestUploadSlabSafeAcrossEarly503Reply(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		received = make(map[uint64][]byte)
		rejected atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/h/up":
			seq, _ := strconv.ParseUint(r.URL.Query().Get(UpSeqParam), 10, 64)
			// Reply 503 on the first attempt for seq 2 and 3 WITHOUT reading r.Body.
			if (seq == 2 || seq == 3) && rejected.Add(1) <= 2 {
				w.Header().Set(UpSeqCapabilityHeader, "1")
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mu.Lock()
			received[seq] = body
			mu.Unlock()
			w.Header().Set(UpSeqCapabilityHeader, "1")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	nc, err := Dial(t.Context(), srv.URL, "s-503", "client", "tok")
	if err != nil {
		t.Fatal(err)
	}
	MarkOrdered(nc)

	payload := make([]byte, 12*writeBatchBytes)
	for i := range payload {
		payload[i] = byte((i*13 + 3) & 0xff)
	}
	if _, err := nc.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := nc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	var got []byte
	for seq := uint64(1); seq <= uint64(len(received)); seq++ {
		got = append(got, received[seq]...)
	}
	mu.Unlock()
	if sha256.Sum256(got) != sha256.Sum256(payload) {
		t.Fatalf("uploaded %d bytes (want %d), digest mismatch", len(got), len(payload))
	}
}

func TestReadDownBodyModesAndSlabLifecycle(t *testing.T) {
	t.Run("explicit zero Content-Length", func(t *testing.T) {
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 0,
			Header:        http.Header{"Content-Length": {"0"}},
			Body:          http.NoBody,
		}
		data, slab, err := readDownBody(resp)
		if err != nil || len(data) != 0 || slab != nil {
			t.Fatalf("got (%d bytes, %v, %v), want (0, nil, nil)", len(data), slab, err)
		}
	})

	t.Run("unset Content-Length mock response still reads body", func(t *testing.T) {
		want := []byte("synthetic-body")
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(bytes.NewReader(want)),
		}
		data, slab, err := readDownBody(resp)
		if err != nil || !bytes.Equal(data, want) || slab != nil {
			t.Fatalf("got (%q, %v, %v), want (%q, nil, nil)", data, slab, err, want)
		}
	})

	t.Run("unknown chunked Content-Length falls back to ReadAll", func(t *testing.T) {
		want := bytes.Repeat([]byte("c"), 100<<10)
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: -1,
			Header:        http.Header{},
			Body:          io.NopCloser(bytes.NewReader(want)),
		}
		data, slab, err := readDownBody(resp)
		if err != nil || !bytes.Equal(data, want) || slab != nil {
			t.Fatalf("got (%d bytes, %v, %v), want (%d, nil, nil)", len(data), slab, err, len(want))
		}
	})

	t.Run("exact Content-Length uses pooled slab across tiers", func(t *testing.T) {
		for _, sz := range []int{17, 64 << 10, 256 << 10, 1 << 20, 4 << 20} {
			want := bytes.Repeat([]byte{byte(sz)}, sz)
			resp := &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(sz),
				Header:        http.Header{"Content-Length": {strconv.Itoa(sz)}},
				Body:          io.NopCloser(bytes.NewReader(want)),
			}
			data, slab, err := readDownBody(resp)
			if err != nil {
				t.Fatalf("size %d: %v", sz, err)
			}
			if slab == nil {
				t.Fatalf("size %d: expected pooled slab", sz)
			}
			if !bytes.Equal(data, want) {
				t.Fatalf("size %d: body mismatch", sz)
			}
			releaseDownSlab(slab)
		}
	})

	t.Run("truncated body releases slab and returns error", func(t *testing.T) {
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 4096,
			Header:        http.Header{"Content-Length": {"4096"}},
			Body:          &cutBody{inner: io.NopCloser(bytes.NewReader(make([]byte, 4096))), left: 1024},
		}
		data, slab, err := readDownBody(resp)
		if err == nil {
			t.Fatal("expected truncation error")
		}
		if data != nil || slab != nil {
			t.Fatalf("expected nil data and slab on error, got (%d, %v)", len(data), slab)
		}
	})

	t.Run("boundary cutBody error detected after Content-Length bytes", func(t *testing.T) {
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: 1024,
			Header:        http.Header{"Content-Length": {"1024"}},
			Body:          &cutBody{inner: io.NopCloser(bytes.NewReader(make([]byte, 2048))), left: 1024},
		}
		data, slab, err := readDownBody(resp)
		if err != io.ErrUnexpectedEOF {
			t.Fatalf("got err=%v, want io.ErrUnexpectedEOF", err)
		}
		if data != nil || slab != nil {
			t.Fatalf("expected nil data and slab on error, got (%d, %v)", len(data), slab)
		}
	})
}

func TestPrecomputedURLsEscapeSpecialCharsAndLongSessions(t *testing.T) {
	session := "sess/with spaces&eq=1+pct%20-" + strings.Repeat("x", 300)
	role := "client&extra=1"

	var (
		mu    sync.Mutex
		paths []string
		seqs  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if got := q.Get("session"); got != session {
			t.Errorf("%s session = %q, want %q", r.URL.Path, got, session)
		}
		if got := q.Get("role"); got != role {
			t.Errorf("%s role = %q, want %q", r.URL.Path, got, role)
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		if s := q.Get(UpSeqParam); s != "" {
			seqs = append(seqs, r.URL.Path+":"+s)
		}
		mu.Unlock()
		switch r.URL.Path {
		case "/h/up":
			io.Copy(io.Discard, r.Body)
			w.Header().Set(UpSeqCapabilityHeader, "1")
			w.WriteHeader(http.StatusOK)
		case "/h/down":
			if q.Get(DownAckParam) == "" || q.Get(DownMaxParam) == "" {
				t.Errorf("/h/down missing ack or max: %q", r.URL.RawQuery)
			}
			w.Header().Set(DownAckCapabilityHeader, "1")
			w.Header().Set(DownSeqHeader, "1")
			w.Header().Set("Content-Length", "2")
			w.Write([]byte("ok"))
		case "/h/close":
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	nc, err := Dial(context.Background(), srv.URL, session, role, "tok")
	if err != nil {
		t.Fatal(err)
	}
	MarkOrdered(nc)
	if _, err := nc.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	n, err := nc.Read(buf)
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("Read = (%q, %v), want (\"ok\", nil)", buf[:n], err)
	}
	if _, err := nc.Write([]byte("tail")); err != nil {
		t.Fatal(err)
	}
	if err := nc.Close(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seqs) != 2 || seqs[0] != "/h/up:1" || seqs[1] != "/h/close:2" {
		t.Fatalf("seqs = %v, want [/h/up:1 /h/close:2]", seqs)
	}
}
