package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"
)

func TestExtensionNeverBorrowsOrReturnsAnOrdinarySession(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary user")
	}
	for _, tr := range []string{"ws", "http"} {
		t.Run(tr, func(t *testing.T) {
			base, ag, fp, counters, _ := startPoolFixture(t, tr)
			target := "alice/" + ag.DeviceID()
			c := makePinnedClient(t, base, "tok-alice", tr, "ctl", target, fp)
			pool := NewSessionPool()
			defer pool.Close()
			c.UseSessionPool(pool)
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			if _, err := c.Status(ctx, target); err != nil {
				t.Fatal(err)
			}
			c.SetLANDirect(true)
			c.lanSubnetsFn = func() []netip.Prefix {
				t.Error("extension tried a LAN ticket")
				return nil
			}
			conn, err := c.DialExtension(ctx, target)
			if err != nil {
				t.Fatal(err)
			}
			mux, err := pluginhost.NewMux(ctx, conn, true)
			if err != nil {
				t.Fatal(err)
			}
			defer mux.Close()
			if counters.dials.Load() != 2 || pool.idleCount() != 1 {
				t.Fatal("extension borrowed a pooled session")
			}
			c.SetLANDirect(false)
			if _, err := c.Status(ctx, target); err != nil {
				t.Fatal(err)
			}
			if err := c.known.RemoveName(target); err != nil {
				t.Fatal(err)
			}
			select {
			case <-mux.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("local pin removal left extension open")
			}
			if err := c.known.Pin(target, fp, false); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Status(ctx, target); err != nil || pool.idleCount() != 1 || counters.dials.Load() != 2 {
				t.Fatal("extension changed the ordinary pool")
			}
			c.UseWorkspaceLink(NewWorkspaceLink())
			if _, err := c.DialExtension(ctx, target); err == nil || counters.dials.Load() != 2 {
				t.Fatal("workspace reached the extension protocol")
			}
		})
	}
}

// Model a pre-extension peer that closes a session for an unknown greeting.
// The next ordinary hello/status must still work with the same pin.
func TestLegacyAgentExtensionFailureIsBoundedAndExplicit(t *testing.T) {
	const target = "lab/device"
	id := seededTestID(t, "legacy")
	var dials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/resolve" {
			_ = json.NewEncoder(w).Encode(protocol.NodeResolveResponse{Target: target})
			return
		}
		if req.URL.Path != "/dial" {
			http.NotFound(w, req)
			return
		}
		sock, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		conn, _, err := transport.ServerHandshake(req.Context(), wsconn.FromAccepted(req.Context(), sock), id)
		if err != nil {
			return
		}
		defer conn.Close()
		dials.Add(1)
		hello, err := protocol.ReadMessage(conn)
		if err != nil || hello.Kind != protocol.KindHello {
			return
		}
		_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK})
		msg, err := protocol.ReadMessage(conn)
		if err == nil && msg.Kind == protocol.KindStatus {
			_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindStatus, Version: "legacy", ConsoleMode: "normal"})
		}
	}))
	defer srv.Close()
	c := makePinnedClient(t, srv.URL, "fixture", "ws", "ctl", target, id.Fingerprint)
	pool := NewSessionPool()
	defer pool.Close()
	c.UseSessionPool(pool)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	conn, err := c.DialExtension(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pluginhost.NewMux(ctx, conn, true); !errors.Is(err, pluginhost.ErrUnsupported) || pool.idleCount() != 0 {
		t.Fatalf("legacy error: %v", err)
	}
	status, err := c.Status(ctx, target)
	if err != nil || status.Version != "legacy" || dials.Load() != 2 {
		t.Fatalf("legacy status after extension: dials=%d err=%v", dials.Load(), err)
	}
}
