package httpconn

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/httpstream"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Regression test (bug ratchet from L4 DST seed 2026120502):
// When /h/dial or /h/poll already advertised X-Wanctl-Down-Window (MarkWindow),
// the first /h/down poll MUST retry across a transient carrier reset rather
// than aborting as if talking to a pre-acknowledgement relay.
func TestMarkWindowEnablesFirstDownPollRetry(t *testing.T) {
	clk := httpstream.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	var attempts atomic.Int32
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/h/close" {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
		}
		if attempts.Add(1) == 1 {
			go func() {
				for clk.Waiters() == 0 {
					time.Sleep(time.Millisecond)
				}
				clk.Advance(downRetryDelay)
			}()
			return nil, errors.New("simulated transient reset on first down poll")
		}
		h := http.Header{}
		h.Set(DownAckCapabilityHeader, "1")
		h.Set(DownSeqHeader, "1")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(bytes.NewReader([]byte("hello-after-retry"))),
			Request:    req,
		}, nil
	})

	nc, err := DialWithClock(context.Background(), "http://relay.sim", "s1", "client", "tok", &http.Client{Transport: tr}, clk)
	if err != nil {
		t.Fatalf("DialWithClock: %v", err)
	}
	defer nc.Close()
	MarkWindow(nc)

	buf := make([]byte, 32)
	n, err := nc.Read(buf)
	if err != nil {
		t.Fatalf("Read failed on first-poll retry after MarkWindow: %v", err)
	}
	if string(buf[:n]) != "hello-after-retry" || attempts.Load() != 2 {
		t.Fatalf("got %q in %d attempts, want hello-after-retry in 2 attempts", string(buf[:n]), attempts.Load())
	}
}
