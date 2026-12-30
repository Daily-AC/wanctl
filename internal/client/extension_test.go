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
	"github.com/google/uuid"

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

func TestDesktopDevicesOnlyPinnedOwnerRoutes(t *testing.T) {
	dev := uuid.NewString()
	if !transport.ValidDeviceID(dev) {
		t.Fatal("invalid fixture")
	}
	var queries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/peers" {
			t.Error("discovery contacted a device")
			w.WriteHeader(404)
			return
		}
		queries.Add(1)
		_ = json.NewEncoder(w).Encode(peerInfo{Namespace: "owner", Devices: []string{dev, dev, "alias"}, Aliases: map[string]string{dev: "lab"},
			Desktop: map[string]string{dev: "linux", "alias": "windows"}, Shared: []SharedDevice{{Target: "other/" + dev, Online: true}}})
	}))
	defer srv.Close()
	pins := transport.NewMemStore()
	fp := seededTestID(t, "desktop").Fingerprint
	for _, target := range []string{"other/" + dev, "owner/alias"} {
		if err := pins.Pin(target, fp, false); err != nil {
			t.Fatal(err)
		}
	}
	c := NewWith(seededTestID(t, "controller"), pins, srv.URL, "test", "ws")
	if devices, err := c.DesktopDevices(t.Context()); err != nil || len(devices) != 0 {
		t.Fatal("returned a share or alias", err)
	}
	target := "owner/" + dev
	if err := pins.Pin(target, fp, false); err != nil {
		t.Fatal(err)
	}
	pool := NewSessionPool()
	defer pool.Close()
	c.UseSingleAttemptPool(pool)
	for range 2 {
		devices, err := c.DesktopDevices(t.Context())
		if err != nil || len(devices) != 1 || devices[0].Target != target || devices[0].Name != "lab" || devices[0].Platform != "Linux" {
			t.Fatal("wrong pinned devices", err)
		}
		if _, err := c.DialExtension(t.Context(), target, devices[0]); err == nil {
			t.Fatal("pooled desktop opened")
		}
	}
	if queries.Load() != 2 {
		t.Fatal("did not share the metadata cache")
	}
}

func TestDesktopHandshakeCannotRewriteProfilePins(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary user")
	}
	for _, mode := range []string{"ws", "http"} {
		t.Run(mode, func(t *testing.T) {
			base, agent, fp, _, _ := startPoolFixture(t, mode)
			target := "alice/" + agent.DeviceID()
			c := makePinnedClient(t, base, "tok-alice", mode, "ctl", target, fp)
			if ok, _, err := c.Pair(t.Context(), target); err != nil || !ok {
				t.Fatal("pairing failed")
			}
			selected := DesktopDevice{Target: target, pin: fp}
			before, _ := c.known.GetByName(target)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			conn, err := c.DialExtension(ctx, target, selected)
			if err != nil {
				t.Fatal(err)
			}
			mux, err := pluginhost.NewMux(ctx, conn, true)
			if err != nil {
				t.Fatal(err)
			}
			defer mux.Close()
			if after, ok := c.known.GetByName(target); !ok || after != before {
				t.Fatal("desktop handshake rewrote the profile trust store")
			}
			if err := c.known.RemoveName(target); err != nil {
				t.Fatal(err)
			}
			select {
			case <-mux.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("private snapshot outlived the real pin")
			}
		})
	}
}

func TestDisplayHintsSurviveWarmGallery(t *testing.T) {
	p := peerInfo{Display: map[string]string{"host": "windows"}, Desktop: map[string]string{"host": "windows"}}
	c := clonePeerInfo(p)
	delete(p.Display, "host")
	if c.Display["host"] != "windows" || c.Desktop["host"] != "windows" {
		t.Fatal("display capabilities lost from cached pins")
	}
}
