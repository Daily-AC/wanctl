//go:build (darwin || linux) && !android

package clientd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"
)

// Exercise separate CLI processes, real local IPC, the real WS dialer, mTLS,
// pin lookup and SessionPool. The only network peer is this loopback fixture.
func TestCLIWarmStatusAndLogout(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the CLI")
	}
	ep := isolatedEndpoint(t)
	id, err := transport.IdentityFromSeed(bytes.Repeat([]byte{0x31}, 32), "lab")
	if err != nil {
		t.Fatal(err)
	}
	controller, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	const target = "test/lab"
	known, err := transport.OpenStore("known_servers.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := known.Pin(target, id.Fingerprint, false); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveToken("fixture"); err != nil {
		t.Fatal(err)
	}
	var dials, statuses, commands atomic.Int32
	payload := bytes.Repeat([]byte("data"), protocol.MaxChunk/4+1)
	disconnected := make(chan struct{}, 8)
	active := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resolve":
			_ = json.NewEncoder(w).Encode(protocol.NodeResolveResponse{Target: target})
		case "/dial":
			dials.Add(1)
			sock, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { disconnected <- struct{}{} }()
			conn, fp, err := transport.ServerHandshake(r.Context(), wsconn.FromAccepted(r.Context(), sock), id)
			if err != nil {
				return
			}
			defer conn.Close()
			if fp != controller.Fingerprint {
				return
			}
			hello, err := protocol.ReadMessage(conn)
			if err != nil || hello.Kind != protocol.KindHello {
				return
			}
			if protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK}) != nil {
				return
			}
			for {
				msg, err := protocol.ReadMessage(conn)
				if err != nil {
					return
				}
				if msg.Kind == protocol.KindExec {
					commands.Add(1)
					if msg.Command == "disconnect" {
						return // request reached the device, with no terminal frame
					}
					if msg.Command == "legacy" || msg.Command == "legacy-zero" {
						if !msg.Elevate || !msg.OneShot {
							t.Error("elevated request changed in transit")
							return
						}
						code := 17
						if msg.Command == "legacy-zero" {
							code = 0
						}
						// Older agents run the command and omit elevated_via.
						if protocol.WriteFrame(conn, protocol.FrameStdout, []byte("ran once")) != nil ||
							protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExit, Code: code}) != nil {
							return
						}
						continue
					}
					if msg.Command != "fixture" || !msg.OneShot || msg.Cwd != "/lab" {
						t.Error("exec arguments changed in transit")
						return
					}
					if protocol.WriteFrame(conn, protocol.FrameStdout, payload) != nil ||
						protocol.WriteFrame(conn, protocol.FrameStderr, []byte("warning")) != nil ||
						protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExit, Code: 17}) != nil {
						return
					}
					continue
				}
				if msg.Kind != protocol.KindStatus {
					return
				}
				if statuses.Add(1) == 3 {
					close(active)
					// Hold the RPC open until the CLI logs out.
					_, _ = protocol.ReadMessage(conn)
					return
				}
				if protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindStatus, ConsoleMode: "normal", Version: "fixture-v1"}) != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("WANCTL_RELAY", srv.URL)
	t.Setenv("WANCTL_TRANSPORT", "ws")
	t.Setenv("WANCTL_PROXY", "none")
	t.Setenv("WANCTL_RELAY_NODE", "auto")
	t.Setenv("WANCTL_LAN_DIRECT", "off")
	t.Setenv("WANCTL_TELEMETRY", "off")
	t.Setenv("WANCTL_CLIENTD", "1")
	bin := filepath.Join(t.TempDir(), "wanctl")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", out, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	daemon := exec.CommandContext(ctx, bin, "clientd")
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = daemon.Process.Signal(os.Interrupt)
		if err := daemon.Wait(); err != nil {
			t.Error(err)
		}
	}()
	for {
		if _, err := os.Stat(filepath.Join(ep.dir, secretName)); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("clientd did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	run := func(args ...string) string {
		out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("CLI: %s %v", out, err)
		}
		return string(out)
	}
	if got := run("clientd", "ping"); !strings.Contains(got, "clientd ready") {
		t.Fatal(got)
	}
	if got := run("status", "--target", target); !strings.Contains(got, "fixture-v1") {
		t.Fatal(got)
	}
	run("config", "set", "clientd=on")
	t.Setenv("WANCTL_CLIENTD", "")
	for range 2 {
		cmd := exec.CommandContext(ctx, bin, "exec", "--target", target, "--oneshot", "--cwd", "/lab", "fixture")
		var out, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 17 || !bytes.Equal(out.Bytes(), payload) || stderr.String() != "warning" {
			t.Fatalf("exec: err=%v stdout bytes=%d stderr=%q", err, out.Len(), stderr.String())
		}
	}
	if got := run("status", "--target", target); !strings.Contains(got, "fixture-v1") {
		t.Fatal(got)
	}
	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.ReadPendingMetrics(32)
	if err != nil {
		t.Fatal(err)
	}
	var hits []bool
	for _, ev := range events {
		if ev.Session != nil {
			hits = append(hits, ev.Session.PoolHit)
		}
	}
	t.Logf("status, exec, exec, status: mTLS dials=%d pool_hit=%v", dials.Load(), hits)
	if statuses.Load() != 2 || commands.Load() != 2 || dials.Load() != 1 || !slices.Equal(hits, []bool{false, true, true, true}) {
		t.Fatal("consecutive CLI calls did not share one session")
	}
	if err := config.ClearToken(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-disconnected:
	case <-time.After(4 * time.Second):
		t.Fatal("logout left TLS session open")
	}
	if err := config.SaveToken("fixture"); err != nil {
		t.Fatal(err)
	}
	pending := exec.CommandContext(ctx, bin, "status", "--target", target)
	var msg bytes.Buffer
	pending.Stderr = &msg
	if err := pending.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-active:
	case <-ctx.Done():
		t.Fatal("third status did not start")
	}
	run("logout")
	if err := pending.Wait(); err == nil || !strings.Contains(msg.String(), ErrOutcomeUnknown.Error()) {
		t.Fatalf("interrupted CLI outcome: %v %s", err, msg.String())
	}
	select {
	case <-disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("live TLS connection survived CLI logout")
	}
	if statuses.Load() != 3 || dials.Load() != 2 {
		t.Fatal("interrupted call replayed")
	}
	if err := config.SaveToken("fixture"); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(ctx, bin, "exec", "--target", target, "disconnect").CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte(ErrOutcomeUnknown.Error())) || commands.Load() != 3 || dials.Load() != 3 {
		t.Fatalf("lost device result: %v commands=%d dials=%d", err, commands.Load(), dials.Load())
	}
	_, err = (Local{}).Open(ctx, Start{Op: "ping", ConfigEpoch: 1})
	if !errors.Is(err, ErrStale) {
		t.Fatal("stale config epoch accepted")
	}
	for _, tc := range []struct {
		command             string
		deviceCode, cliCode int
	}{
		{"legacy", 17, 17},
		{"legacy-zero", 0, 1}, // Do not claim that the requested elevation succeeded.
	} {
		t.Run(fmt.Sprintf("legacy-elevation-exit-%d", tc.deviceCode), func(t *testing.T) {
			before := commands.Load()
			// Call the daemon without a direct fallback first. The subsequent
			// enabled CLI must reuse this known session, including after a warning.
			req := client.ExecRequest{Target: target, Command: tc.command, OneShot: true, Elevate: true}
			var output bytes.Buffer
			code, err := (Local{}).ExecTo(ctx, req, &output, &output)
			var confirmed *client.UnelevatedExitError
			if code != tc.deviceCode || !errors.As(err, &confirmed) || confirmed.Code != code || confirmed.Target != target || output.String() != "ran once" {
				t.Fatalf("daemon lost confirmed exit: code=%d err=%v output=%q", code, err, output.String())
			}
			dialCount := dials.Load()
			expected := fmt.Sprintf("it ran with the agent's own privileges (exit %d)", tc.deviceCode)
			var direct string
			for _, enabled := range []string{"0", "1"} {
				cmd := exec.CommandContext(ctx, bin, "exec", "--target", target, "--oneshot", "--elevate", tc.command)
				cmd.Env = append(os.Environ(), "WANCTL_CLIENTD="+enabled)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				err := cmd.Run()
				warning := stderr.String()
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.cliCode || stdout.String() != "ran once" ||
					!strings.Contains(warning, expected) || !strings.Contains(warning, target) {
					t.Errorf("clientd=%s: %v, stdout=%q stderr=%q", enabled, err, stdout.String(), warning)
				}
				if enabled == "0" {
					direct = warning
				} else if warning != direct {
					t.Error("clientd lost the warning from direct exec")
				}
			}
			if delta := commands.Load() - before; delta != 3 || dials.Load()-dialCount != 1 {
				t.Errorf("expected three operations and only one extra direct dial, got %d operations and %d extra dials", delta, dials.Load()-dialCount)
			}
		})
	}
}

// Verify the production agent's pipelined exec reader can hand the next
// request back to the same session. A real relay counts new carrier opens.
func TestCLIWarmRealAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the CLI")
	}
	bin := filepath.Join(t.TempDir(), "wanctl")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", out, err)
	}
	for _, carrier := range []string{"ws", "http"} {
		t.Run(carrier, func(t *testing.T) {
			key := rand.Text()
			broker := relay.New(relay.EnvTokenStore(key + ":lab"))
			defer broker.Close()
			var dials atomic.Int32
			handler := broker.Handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/dial" || req.URL.Path == "/h/dial" {
					dials.Add(1)
				}
				handler.ServeHTTP(w, req)
			}))
			defer srv.Close()
			t.Setenv("WANCTL_RELAY", "ws"+strings.TrimPrefix(srv.URL, "http"))
			t.Setenv("WANCTL_TRANSPORT", carrier)
			t.Setenv("WANCTL_LAN_DIRECT", "off")
			t.Setenv("WANCTL_PROXY", "none")
			t.Setenv("WANCTL_RELAY_NODE", "auto")
			t.Setenv("WANCTL_TELEMETRY", "off")
			t.Setenv("WANCTL_AUTO_UPDATE", "off")
			t.Setenv("WANCTL_CLIENTD", "1")
			t.Setenv("WANCTL_WORKSPACE", "")
			t.Setenv("WANCTL_PROFILE", "default")
			agentDir := t.TempDir()
			t.Setenv("WANCTL_CONFIG_DIR", agentDir)
			device, err := transport.LoadOrCreateIdentity()
			if err != nil {
				t.Fatal(err)
			}
			id, err := transport.LoadOrCreateDeviceID()
			if err != nil {
				t.Fatal(err)
			}
			target := "lab/" + id
			ep := isolatedEndpoint(t)
			if err := config.SaveToken(key); err != nil {
				t.Fatal(err)
			}
			pins, err := transport.OpenStore("known_servers.json")
			if err != nil {
				t.Fatal(err)
			}
			if err := pins.Pin(target, device.Fingerprint, false); err != nil {
				t.Fatal(err)
			}
			probe, err := client.New()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			start := func(env []string, args ...string) func() {
				t.Helper()
				cmd := exec.CommandContext(ctx, bin, args...)
				cmd.Env = env
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				return func() {
					_ = cmd.Process.Signal(os.Interrupt)
					if err := cmd.Wait(); err != nil {
						t.Errorf("%s: %v", args[0], err)
					}
				}
			}
			stopAgent := start(append(os.Environ(), "WANCTL_CONFIG_DIR="+agentDir, "WANCTL_TOKEN="+key),
				"agent", "--yes", "--name", "test-agent", "--mode", "bypass")
			defer stopAgent()
			stopDaemon := start(os.Environ(), "clientd")
			defer stopDaemon()
			for {
				_, err := os.Stat(filepath.Join(ep.dir, secretName))
				if peers, probeErr := probe.Peers(ctx); probeErr == nil && len(peers) == 1 && err == nil {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("agent or controller not ready")
				case <-time.After(20 * time.Millisecond):
				}
			}
			run := func(env []string, args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(ctx, bin, args...)
				cmd.Env = env
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("CLI %s: %v", args[0], err)
				}
				return string(out)
			}
			run(nil, "status", "--target", target)
			for range 2 {
				if got := run(nil, "exec", "--target", target, "--oneshot", "printf warm"); got != "warm" {
					t.Fatal("exec output was not delivered")
				}
			}
			run(nil, "status", "--target", target)
			if dials.Load() != 1 {
				t.Fatalf("status and exec opened %d mTLS sessions", dials.Load())
			}
			// A verified environment mismatch must fall back before start,
			// without disturbing the daemon's existing session.
			changed := append(os.Environ(), "WANCTL_LABEL="+rand.Text())
			if got := run(changed, "exec", "--target", target, "--oneshot", "printf direct"); got != "direct" {
				t.Fatal("pre-start fallback lost the operation")
			}
			run(nil, "status", "--target", target)
			store, err := eventlog.OpenMetrics()
			if err != nil {
				t.Fatal(err)
			}
			events, err := store.ReadPendingMetrics(32)
			if err != nil {
				t.Fatal(err)
			}
			var hits []bool
			for _, e := range events {
				if e.Session != nil {
					hits = append(hits, e.Session.PoolHit)
				}
			}
			t.Logf("production agent status/exec/exec/status/direct/status: dials=%d pool_hit=%v", dials.Load(), hits)
			if dials.Load() != 2 || !slices.Equal(hits, []bool{false, true, true, true, false, true}) {
				t.Fatal("unexpected replay, fallback, or failure to reuse the warm session")
			}
		})
	}
}
