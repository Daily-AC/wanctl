package clientd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"wanctl/internal/client"
)

// Substitute only IPC discovery. The real client and server still negotiate,
// send start, set deadlines, stream output and cancel leases on net.Pipe.
type pipeController struct {
	parent context.Context
	server *server
}

func (p pipeController) Open(ctx context.Context, req Start) (Call, error) {
	a, b := net.Pipe()
	req.ConfigEpoch = testKey.ConfigEpoch
	go p.server.serveConn(p.parent, b, testScope, testSecret)
	return (Local{}).openConnected(ctx, req, a, testScope, fixtureSecret)
}

func TestStreamingExecPastFiveMinutes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{"no-deadline", 0},
		{"later-caller-deadline", 7 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.timeout != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				start := time.Now()
				srv := testServer(t, func(ctx context.Context, _ *client.SessionPool, req Start, _ <-chan []byte, emit func(Event) error) (json.RawMessage, error) {
					if req.BudgetMS != uint32(tc.timeout.Milliseconds()) {
						t.Errorf("exec budget=%dms, want %v", req.BudgetMS, tc.timeout)
					}
					for range 11 {
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(30 * time.Second):
						}
						if err := emit(Event{Kind: "stdout", Data: []byte(".")}); err != nil {
							return nil, err
						}
					}
					return json.RawMessage(`{"executed":true,"code":17}`), nil
				})
				l := Local{Disabled: true, Fallback: pipeController{t.Context(), srv}}
				var out bytes.Buffer
				code, err := l.ExecTo(ctx, client.ExecRequest{Command: "fixture"}, &out, &out)
				if err != nil || code != 17 || out.String() != strings.Repeat(".", 11) || time.Since(start) != 330*time.Second {
					t.Fatalf("stream ended at %v, chunks=%d exit=%d error=%v", time.Since(start), out.Len(), code, err)
				}
			})
		})
	}
}

func TestOnlyExecAcceptsUnboundedOrLongWireBudget(t *testing.T) {
	for _, ms := range []uint32{0, 7 * 60 * 1000} {
		req := ping()
		req.BudgetMS = ms
		if req.valid() {
			t.Fatalf("ping accepted %d ms", ms)
		}
		req.Op = "invalidate"
		if req.valid() {
			t.Fatalf("invalidate accepted %d ms", ms)
		}
		req.Op, req.Target = "status", "lab"
		if req.valid() {
			t.Fatalf("status accepted %d ms", ms)
		}
		req.Op, req.Args = "exec", json.RawMessage(`{"command":"fixture"}`)
		if !req.valid() {
			t.Fatalf("exec rejected %d ms", ms)
		}
	}
}

func TestStreamingExecCallerDeadlineCancelsLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		stopped := make(chan struct{})
		srv := testServer(t, func(ctx context.Context, _ *client.SessionPool, _ Start, _ <-chan []byte, _ func(Event) error) (json.RawMessage, error) {
			defer close(stopped)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		l := Local{Disabled: true, Fallback: pipeController{t.Context(), srv}}
		start := time.Now()
		var out bytes.Buffer
		_, err := l.ExecTo(ctx, client.ExecRequest{Command: "fixture"}, &out, &out)
		if !errors.Is(err, ErrOutcomeUnknown) || time.Since(start) != 20*time.Second {
			t.Fatalf("caller deadline: elapsed=%v err=%v", time.Since(start), err)
		}
		<-stopped
	})
}

func TestUnboundedExecStopsOnCancellation(t *testing.T) {
	for _, cause := range []string{"caller", "disconnect", "revocation"} {
		t.Run(cause, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			active := make(chan context.Context, 1)
			srv := testServer(t, func(ctx context.Context, _ *client.SessionPool, _ Start, _ <-chan []byte, _ func(Event) error) (json.RawMessage, error) {
				active <- ctx
				<-ctx.Done()
				return nil, ctx.Err()
			})
			p := pipeController{t.Context(), srv}
			call, err := p.Open(ctx, Start{ID: "running", Op: "exec", Args: json.RawMessage(`{"command":"fixture"}`)})
			if err != nil {
				t.Fatal(err)
			}
			lease := <-active
			if _, ok := lease.Deadline(); ok {
				t.Fatal("daemon imposed a deadline on an unbounded exec")
			}
			switch cause {
			case "caller":
				cancel()
			case "disconnect":
				call.(*remoteCall).c.Close()
			case "revocation":
				srv.pools.Invalidate()
			}
			select {
			case <-lease.Done():
			case <-time.After(time.Second):
				t.Fatal("unbounded command outlived its lease")
			}
			if _, err := call.Recv(); !errors.Is(err, ErrOutcomeUnknown) {
				t.Fatalf("lost terminal event: got %v", err)
			}
		})
	}
}
