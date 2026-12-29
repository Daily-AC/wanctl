package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/httpconn"
	"wanctl/internal/policy"
)

// A dropped poll is a network failure, whatever its URL happens to contain.
// The error text of a failed request carries the whole poll URL — device ID,
// instance, fingerprint, name — so matching "401" in it took an agent down for
// good on an ordinary timeout whenever one of those spelled 401 somewhere. A
// real rejection arrives as a status code, and only that may end the loop.
func TestPollTransportErrorIsNotATokenRejection(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.Path, "/h/poll") {
			return
		}
		if polls.Add(1) == 1 {
			// Drop the connection without an answer: a transport error.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	a, err := New(Options{RelayURL: srv.URL, Token: "synthetic", Mode: policy.ModeNormal, Name: "box-401"})
	if err != nil {
		t.Fatal(err)
	}
	a.httpPollBackoff = 10 * time.Millisecond
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = a.runHTTP(ctx)
	if n := polls.Load(); n < 2 {
		t.Fatalf("agent stopped after %d poll(s) with %v; a dropped connection must be retried", n, err)
	}
	if err == nil || !strings.Contains(err.Error(), "(401)") {
		t.Fatalf("runHTTP = %v, want the relay's real 401 to end it", err)
	}
}

// Observe the effect at the next poll. Shutdown itself revokes all tickets,
// which must not mask either a lost revoke or a partially decoded one.
func TestPollDispatchRequiresCompleteBody(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		delay      time.Duration
		wantRevoke bool
	}{
		{"flushed_headers", `{"op":"lan_revoke","lan_request_id":"first"}`, 25 * time.Millisecond, true},
		{"invalid_capabilities", `{"op":"lan_revoke","lan_request_id":"first","capabilities":"invalid"}`, 0, false},
		{"trailing_token", `{"op":"lan_revoke","lan_request_id":"first"}{}`, 0, false},
		{"oversized", `{"op":"lan_revoke","lan_request_id":"first"}` + strings.Repeat(" ", 64<<10), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			var polls atomic.Int32
			var revoked, observed atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/h/poll" {
					return
				}
				if polls.Add(1) == 1 {
					if tc.delay != 0 {
						w.(http.Flusher).Flush()
						time.Sleep(tc.delay)
					}
					_, _ = w.Write([]byte(tc.body))
					return
				}
				observed.Store(revoked.Load())
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer srv.Close()
			a, err := New(Options{RelayURL: srv.URL, Token: "synthetic", Mode: policy.ModeNormal, Name: "poll-test"})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			a.httpPollBackoff = time.Millisecond
			a.lanActive = map[string]*activeLANState{"first": {cancel: func() { revoked.Store(true) }}}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := a.runHTTP(ctx); err == nil || !strings.Contains(err.Error(), "(401)") {
				t.Fatal("poll did not reach the final rejection")
			}
			if observed.Load() != tc.wantRevoke {
				t.Fatalf("revoke before next poll = %t, want %t", observed.Load(), tc.wantRevoke)
			}
		})
	}
}

func TestPollDelayedBody(t *testing.T) {
	for _, major := range []int{1, 2} {
		t.Run(fmt.Sprintf("HTTP%d", major), func(t *testing.T) {
			var polls atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != major || r.URL.Path != "/h/poll" {
					t.Errorf("unexpected poll protocol or path (HTTP/%d)", r.ProtoMajor)
				}
				polls.Add(1)
				w.Header().Set(httpconn.UpSeqCapabilityHeader, "1")
				w.Header().Set(httpconn.DownWindowCapabilityHeader, "4")
				w.(http.Flusher).Flush()
				time.Sleep(25 * time.Millisecond)
				q := r.URL.Query()
				switch q.Get("op") {
				case "open":
					fmt.Fprintf(w, `{"op":"open","session":%q,"device":"box","caller_namespace":"owner","owner_namespace":"owner","capabilities":"exec","future":true}`, q.Get("id"))
				case "lan_open", "lan_revoke":
					fmt.Fprintf(w, `{"op":%q,"lan_request_id":%q}`, q.Get("op"), q.Get("id"))
				default:
					_, _ = w.Write([]byte("{}"))
				}
			}))
			srv.EnableHTTP2 = major == 2
			srv.StartTLS()
			defer srv.Close()
			hc := srv.Client()
			hc.Timeout = 3 * time.Second
			a := &Agent{pollWake: make(chan struct{}, 1)}
			for i := 0; i < 12; i++ {
				op := []string{"open", "lan_open", "lan_revoke", ""}[i%4]
				id := fmt.Sprintf("poll-%d", i)
				p, err := a.pollHTTP(t.Context(), hc, srv.URL, url.Values{"op": {op}, "id": {id}})
				if err != nil || p.status != http.StatusOK || !p.ordered || !p.windowed || p.msg.Op != op {
					t.Fatalf("lost poll %d (op %q, status %d, err %v)", i, op, p.status, err)
				}
				if op == "open" && (p.msg.Session != id || !p.msg.ValidFor("box")) {
					t.Fatal("session metadata lost")
				}
				if strings.HasPrefix(op, "lan_") && p.msg.LANRequestID != id {
					t.Fatal("LAN message lost")
				}
			}
			if got := polls.Load(); got != 12 {
				t.Fatalf("received %d polls, want 12", got)
			}
		})
	}
}

func TestPollCancellationDuringBody(t *testing.T) {
	for _, cause := range []string{"switch", "shutdown"} {
		t.Run(cause, func(t *testing.T) {
			started := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"op":"lan_revoke",`))
				w.(http.Flusher).Flush()
				close(started)
				<-r.Context().Done()
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			a := &Agent{pollWake: make(chan struct{}, 1)}
			done := make(chan error, 1)
			go func() {
				p, err := a.pollHTTP(ctx, srv.Client(), srv.URL, nil)
				if p.msg.Op != "" {
					t.Error("cancelled poll returned a partial message")
				}
				done <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("poll never started")
			}
			if cause == "switch" {
				a.pollWake <- struct{}{}
			} else {
				cancel()
			}
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("poll cancellation = %v", err)
			}
		})
	}
}

func TestPollExactBodyLimit(t *testing.T) {
	const limit = 64 << 10
	for _, size := range []int{limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const object = `{"op":"lan_revoke","lan_request_id":"boundary"}`
				w.(http.Flusher).Flush()
				_, _ = w.Write([]byte(object + strings.Repeat(" ", size-len(object))))
			}))
			defer srv.Close()
			p, err := (&Agent{}).pollHTTP(t.Context(), srv.Client(), srv.URL, nil)
			if (err == nil) != (size == limit) || (p.msg.Op == "lan_revoke") != (size == limit) {
				t.Fatalf("poll with %d bytes: op=%q err=%v", size, p.msg.Op, err)
			}
		})
	}
}
