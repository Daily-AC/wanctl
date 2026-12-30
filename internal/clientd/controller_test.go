package clientd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/protocol"
)

const testScope = "test-profile"

var testKey = PoolKey{Profile: testScope, ConfigEpoch: 3, NetworkEpoch: "net-test"}
var testSecret = bytes.Repeat([]byte{9}, 32)

func fixtureSecret() ([]byte, error) { return testSecret, nil }

func ping() Start {
	return Start{ID: "probe", Op: "ping", ConfigEpoch: testKey.ConfigEpoch, BudgetMS: 5000}
}

func testServer(t *testing.T, h handler) *server {
	t.Helper()
	s := &server{snapshot: func() (PoolKey, error) { return testKey, nil }, handle: h}
	t.Cleanup(s.pools.Close)
	return s
}

func openTest(t *testing.T, s *server, req Start) (Call, net.Conn, error) {
	t.Helper()
	a, b := net.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serveConn(ctx, b, testScope, testSecret)
	}()
	t.Cleanup(func() {
		cancel()
		a.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("server did not stop")
		}
	})
	c, err := (Local{}).openConnected(ctx, req, a, testScope, fixtureSecret)
	return c, a, err
}

func TestFullDuplexAndHalfClose(t *testing.T) {
	s := testServer(t, func(ctx context.Context, p *client.SessionPool, s Start, in <-chan []byte, emit func(Event) error) (json.RawMessage, error) {
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case b, ok := <-in:
				if !ok {
					return json.RawMessage(`{"ok":true}`), nil
				}
				for _, kind := range []string{"stdout", "stderr", "data"} {
					if err := emit(Event{Kind: kind, Data: b}); err != nil {
						return nil, err
					}
				}
			}
		}
	})
	c, _, err := openTest(t, s, ping())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(make([]byte, protocol.MaxChunk+1)); !errors.Is(err, protocol.ErrBadFrame) {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), protocol.MaxChunk)
	if err := c.Send(payload); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{"stdout", "stderr", "data"} {
		e, err := c.Recv()
		if err != nil || e.Kind != kind || e.Seq != uint64(i+1) || !bytes.Equal(e.Data, payload) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if err := c.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if err := c.Send([]byte("late")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	e, err := c.Recv()
	if err != nil || e.Seq != 4 || e.Kind != "result" || string(e.Data) != `{"ok":true}` {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := c.Recv(); err != io.EOF {
		t.Fatal(err)
	}
}

func TestDisconnectAndCancelInterruptOnlyOwnLease(t *testing.T) {
	handled := make(chan context.Context, 2)
	s := testServer(t, func(ctx context.Context, _ *client.SessionPool, _ Start, _ <-chan []byte, _ func(Event) error) (json.RawMessage, error) {
		handled <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	})
	c, a, err := openTest(t, s, ping())
	if err != nil {
		t.Fatal(err)
	}
	first := <-handled
	other, _, err := openTest(t, s, ping())
	if err != nil {
		t.Fatal(err)
	}
	second := <-handled
	a.Close()
	if _, err := c.Recv(); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatal(err)
	}
	select {
	case <-first.Done():
	case <-time.After(time.Second):
		t.Fatal("disconnect did not cancel")
	}
	if second.Err() != nil {
		t.Fatal("sibling cancelled")
	}
	if err := other.Cancel(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-second.Done():
	case <-time.After(time.Second):
		t.Fatal("explicit cancel not delivered")
	}
}

func TestRejectStaleAndUndeclared(t *testing.T) {
	var calls atomic.Int32
	s := testServer(t, func(context.Context, *client.SessionPool, Start, <-chan []byte, func(Event) error) (json.RawMessage, error) {
		calls.Add(1)
		return nil, nil
	})
	for _, change := range []func(*Start){
		func(r *Start) { r.Op = "exec" },
		func(r *Start) { r.Args = json.RawMessage(`{"token":"forbidden"}`) },
		func(r *Start) { r.ConfigEpoch++ },
		func(r *Start) { r.Target = "not-empty" },
		func(r *Start) { r.ID = "" },
		func(r *Start) { r.Op = "status"; r.Target = "bad\nname" },
	} {
		req := ping()
		change(&req)
		if _, _, err := openTest(t, s, req); !errors.Is(err, ErrProtocol) && !errors.Is(err, ErrStale) {
			t.Fatalf("bad request returned %v", err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("request reached handler")
	}
}

type fallbackCounter struct{ count int }

func (f *fallbackCounter) Open(context.Context, Start) (Call, error) { f.count++; return nil, io.EOF }

func TestNoReplayEvenBeforeAccepted(t *testing.T) {
	f := &fallbackCounter{}
	l := Local{Fallback: f, Disabled: true}
	if _, err := l.Open(t.Context(), ping()); !errors.Is(err, io.EOF) || f.count != 1 {
		t.Fatal("disabled fallback")
	}
	for _, stage := range []string{"start", "accepted", "bad-mac", "wrong-scope", "bad-ack"} {
		t.Run(stage, func(t *testing.T) {
			a, b := net.Pipe()
			scope, secret := testScope, testSecret
			if stage == "bad-mac" {
				secret = make([]byte, 32)
			}
			if stage == "wrong-scope" {
				scope = "other"
			}
			seen := make(chan bool, 1)
			go func() {
				defer b.Close()
				if serverHello(b, scope, secret) != nil {
					seen <- false
					return
				}
				var sf startFrame
				if readJSON(b, &sf) != nil {
					seen <- false
					return
				}
				seen <- sf.Kind == "start"
				if stage == "accepted" {
					_ = writeJSON(b, control{Kind: "accepted", ID: sf.Request.ID})
				}
				if stage == "bad-ack" {
					_ = writeJSON(b, control{Kind: "accepted", ID: "different"})
				}
			}()
			call, err := l.openConnected(t.Context(), ping(), a, testScope, fixtureSecret)
			if err == nil {
				_, err = call.Recv()
			}
			gotStart := <-seen
			if stage == "bad-mac" || stage == "wrong-scope" {
				if !errors.Is(err, ErrAuth) || gotStart {
					t.Fatalf("auth failure: %v start=%v", err, gotStart)
				}
			} else if !errors.Is(err, ErrOutcomeUnknown) || !gotStart {
				t.Fatalf("lost response: %v start=%v", err, gotStart)
			}
			if f.count != 1 {
				t.Fatal("unexpected fallback")
			}
		})
	}
}

func TestAuthenticatedVersionOrEnvironmentMismatchFallsBack(t *testing.T) {
	for _, test := range []string{"version", "proxy"} {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			var req hello
			if readJSON(b, &req) != nil {
				return
			}
			reply := challenge("challenge", testScope)
			if test == "version" {
				reply.Version++
			} else {
				reply.Env[0]++
			}
			reply.MAC = proof(testSecret, "server", req, reply)
			_ = writeJSON(b, reply)
		}()
		f := &fallbackCounter{}
		if _, err := (Local{Fallback: f}).openConnected(t.Context(), ping(), a, testScope, fixtureSecret); err != io.EOF || f.count != 1 {
			t.Fatalf("%s fallback: %v", test, err)
		}
	}
}

func TestNonceReplayAndReflectionRejected(t *testing.T) {
	var old []byte
	for i := range 2 {
		a, b := net.Pipe()
		done := make(chan error, 1)
		go func() { defer b.Close(); done <- serverHello(b, testScope, testSecret) }()
		req := challenge("hello", testScope)
		if err := writeJSON(a, req); err != nil {
			t.Fatal(err)
		}
		var reply hello
		if err := readJSON(a, &reply); err != nil {
			t.Fatal(err)
		}
		req.Kind = "proof"
		if i == 0 {
			req.MAC = reply.MAC
			old = proof(testSecret, "client", req, reply)
		} else {
			req.MAC = old
		}
		if err := writeJSON(a, req); err != nil {
			t.Fatal(err)
		}
		a.Close()
		if err := <-done; !errors.Is(err, ErrAuth) {
			t.Fatal("accepted replay or reflection")
		}
	}
}

func TestPoolEpochAndExplicitRevocation(t *testing.T) {
	p := &Pools{}
	defer p.Close()
	key := testKey
	p.refresh(key)
	for _, reason := range []string{"profile", "config", "proxy", "network", "logout", "pin", "revoke"} {
		one, err := p.acquire(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		two, err := p.acquire(t.Context(), key)
		if err != nil || one.pool != two.pool {
			t.Fatal("warm pool not shared")
		}
		one.release()
		if two.ctx.Err() != nil {
			t.Fatal("release revoked sibling")
		}
		prior := key
		switch reason {
		case "profile":
			key.Profile += "2"
		case "config":
			key.ConfigEpoch++
		case "proxy":
			key.Proxy[0]++
		case "network":
			key.NetworkEpoch += "2"
		default:
			p.Invalidate()
		}
		p.refresh(key)
		if two.ctx.Err() == nil {
			t.Fatalf("%s did not revoke", reason)
		}
		two.release()
		next, err := p.acquire(t.Context(), key)
		if err != nil || next.pool == two.pool {
			t.Fatalf("%s reused stale pool", reason)
		}
		next.release()
		if prior != key {
			if _, err := p.acquire(t.Context(), prior); !errors.Is(err, ErrStale) {
				t.Fatal("stale key accepted")
			}
		}
	}
	p.Close()
	p.refresh(key)
	if _, err := p.acquire(t.Context(), key); !errors.Is(err, ErrStale) {
		t.Fatal("closed pool resurrected")
	}
}

func TestInvalidateRevokesActiveHandler(t *testing.T) {
	active := make(chan context.Context, 1)
	s := testServer(t, func(ctx context.Context, _ *client.SessionPool, _ Start, _ <-chan []byte, _ func(Event) error) (json.RawMessage, error) {
		active <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	})
	c, _, err := openTest(t, s, ping())
	if err != nil {
		t.Fatal(err)
	}
	leaseCtx := <-active
	r := ping()
	r.Op = "invalidate"
	invalidate, _, err := openTest(t, s, r)
	if err != nil {
		t.Fatal(err)
	}
	if e, err := invalidate.Recv(); err != nil || e.Kind != "result" {
		t.Fatal("no invalidation result")
	}
	if leaseCtx.Err() == nil {
		t.Fatal("active lease survived acknowledged revocation")
	}
	if _, err := c.Recv(); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatal(err)
	}
}

func TestTerminalFailureIsExplicit(t *testing.T) {
	s := testServer(t, func(context.Context, *client.SessionPool, Start, <-chan []byte, func(Event) error) (json.RawMessage, error) {
		return nil, errors.New("private diagnostic")
	})
	c, _, err := openTest(t, s, ping())
	if err != nil {
		t.Fatal(err)
	}
	e, err := c.Recv()
	if err != nil || e.Kind != "error" || string(e.Data) != "clientd_call_failed" {
		t.Fatalf("terminal event: %+v %v", e, err)
	}
}

func TestExecWireRejectsOverrides(t *testing.T) {
	req := ping()
	req.Op, req.Target = "exec", "test/lab"
	for _, raw := range []string{
		`{}`, `{"command":" "}`, `{"command":"ok","command":"other"}`,
		`{"command":"ok","env":{}}`, `{"command":"ok","token":"other"}`,
		`{"command":"ok","target":"other"}`, `{"command":"ok","script":"/local"}`,
		`{"command":"ok","via":"adb"}`, `{"command":"ok","elevate":true,"via":"other"}`,
		`{"command":"ok","cwd":"a\u0000b"}`,
	} {
		req.Args = json.RawMessage(raw)
		if req.valid() {
			t.Errorf("accepted %s", raw)
		}
	}
	req.Args = json.RawMessage(`{"command":"one","cwd":"dir","oneshot":true,"elevate":true,"via":"su"}`)
	got, err := req.execRequest()
	if !req.valid() || err != nil || got != (client.ExecRequest{Target: req.Target, Command: "one", Cwd: "dir", OneShot: true, Elevate: true, Via: "su"}) {
		t.Fatalf("typed arguments did not survive: %+v, %v", got, err)
	}
}

func TestLargeExecFallsBackBeforeStart(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	req := ping()
	req.Op = "exec"
	req.Args, _ = json.Marshal(execArgs{Command: string(bytes.Repeat([]byte("x"), protocol.MaxControl))})
	seen := make(chan error, 1)
	go func() {
		if err := serverHello(b, testScope, testSecret); err != nil {
			seen <- err
			return
		}
		_, err := b.Read(make([]byte, 1))
		seen <- err
	}()
	f := &fallbackCounter{}
	_, err := (Local{Fallback: f}).openConnected(t.Context(), req, a, testScope, fixtureSecret)
	if !errors.Is(err, io.EOF) || f.count != 1 || !errors.Is(<-seen, io.EOF) {
		t.Fatal("oversized start wrote a byte or failed to use the direct path")
	}
}
