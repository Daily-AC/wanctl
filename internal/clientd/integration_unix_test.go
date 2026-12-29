//go:build (darwin || linux) && !android

package clientd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"wanctl/internal/config"
	"wanctl/internal/protocol"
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
	var dials, statuses atomic.Int32
	disconnected := make(chan struct{}, 3)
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
				if err != nil || msg.Kind != protocol.KindStatus {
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
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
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
	for range 2 {
		if got := run("status", "--target", target); !strings.Contains(got, "fixture-v1") {
			t.Fatal(got)
		}
	}
	if statuses.Load() != 2 || dials.Load() != 1 {
		t.Fatalf("statuses=%d dials=%d", statuses.Load(), dials.Load())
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
	_, err = (Local{}).Open(ctx, Start{Op: "ping", ConfigEpoch: 1})
	if !errors.Is(err, ErrStale) {
		t.Fatal("stale config epoch accepted")
	}
}
