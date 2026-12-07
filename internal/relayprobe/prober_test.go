package relayprobe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/protocol"
)

func TestSelectLowestRTTAndHysteresis(t *testing.T) {
	var primaryDelay, satDelay atomic.Int64
	primaryDelay.Store(int64(60 * time.Millisecond))
	satDelay.Store(int64(10 * time.Millisecond))

	var satSrv *httptest.Server
	satSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			time.Sleep(time.Duration(satDelay.Load()))
			w.Write([]byte("ok"))
		}
	}))
	defer satSrv.Close()

	var primarySrv *httptest.Server
	primarySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			time.Sleep(time.Duration(primaryDelay.Load()))
			w.Write([]byte("ok"))
		case "/nodes":
			if r.Header.Get("Authorization") != "Bearer tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(protocol.NodeDirectory{
				DefaultNode: "tchk",
				Nodes: []protocol.RelayNode{
					{ID: "tchk", URL: primarySrv.URL, Region: "hk", Primary: true, Healthy: true},
					{ID: "ls", URL: satSrv.URL, Region: "cn", Healthy: true},
				},
			})
		}
	}))
	defer primarySrv.Close()

	p := NewProber(Options{
		HTTPClient: primarySrv.Client(),
		CacheTTL:   time.Minute,
	})

	sel, err := p.Select(context.Background(), SelectInput{
		BaseRelayURL: primarySrv.URL,
		Token:        "tok",
		PinNode:      "auto",
	})
	if err != nil {
		t.Fatalf("Select(auto): %v", err)
	}
	if sel.NodeID != "ls" || sel.NodeURL != satSrv.URL {
		t.Fatalf("expected ls (%s), got %s (%s)", satSrv.URL, sel.NodeID, sel.NodeURL)
	}

	// Now make primary slightly faster than sat, but below hysteresis threshold
	// (<20ms improvement and <25%). Current sat should be retained.
	satDelay.Store(int64(45 * time.Millisecond))
	primaryDelay.Store(int64(35 * time.Millisecond))
	sel, err = p.Select(context.Background(), SelectInput{
		BaseRelayURL: primarySrv.URL,
		Token:        "tok",
		PinNode:      "auto",
		CurrentURL:   satSrv.URL,
		ForceRefresh: true,
	})
	if err != nil {
		t.Fatalf("Select(hysteresis hold): %v", err)
	}
	if sel.NodeID != "ls" || sel.Switched {
		t.Fatalf("expected hysteresis to keep ls, got %s switched=%v", sel.NodeID, sel.Switched)
	}

	// Now make primary dramatically faster (>=25% and >=20ms): should switch.
	satDelay.Store(int64(80 * time.Millisecond))
	primaryDelay.Store(int64(5 * time.Millisecond))
	sel, err = p.Select(context.Background(), SelectInput{
		BaseRelayURL: primarySrv.URL,
		Token:        "tok",
		PinNode:      "auto",
		CurrentURL:   satSrv.URL,
		ForceRefresh: true,
	})
	if err != nil {
		t.Fatalf("Select(hysteresis switch): %v", err)
	}
	if sel.NodeID != "tchk" || !sel.Switched {
		t.Fatalf("expected switch to tchk, got %s switched=%v", sel.NodeID, sel.Switched)
	}
}

func TestSelectPinnedAndLegacy404Fallback(t *testing.T) {
	satSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer satSrv.Close()

	var primarySrv *httptest.Server
	primarySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nodes" {
			_ = json.NewEncoder(w).Encode(protocol.NodeDirectory{
				DefaultNode: "tchk",
				Nodes: []protocol.RelayNode{
					{ID: "tchk", URL: primarySrv.URL, Primary: true, Healthy: true},
					{ID: "ls", URL: satSrv.URL, Healthy: true},
					{ID: "down", URL: "https://down.invalid", Healthy: false},
				},
			})
			return
		}
		w.Write([]byte("ok"))
	}))
	defer primarySrv.Close()

	p := NewProber(Options{HTTPClient: primarySrv.Client()})
	sel, err := p.Select(context.Background(), SelectInput{
		BaseRelayURL: primarySrv.URL,
		PinNode:      "ls",
	})
	if err != nil || sel.NodeID != "ls" || !sel.Pinned {
		t.Fatalf("pinned ls failed: %+v err=%v", sel, err)
	}

	if _, err := p.Select(context.Background(), SelectInput{
		BaseRelayURL: primarySrv.URL,
		PinNode:      "missing",
	}); err == nil {
		t.Fatal("expected error for unknown pinned node")
	}

	if _, err := p.Select(context.Background(), SelectInput{
		BaseRelayURL: primarySrv.URL,
		PinNode:      "down",
	}); err == nil {
		t.Fatal("expected error for unhealthy pinned node")
	}

	legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nodes" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer legacySrv.Close()

	sel, err = p.Select(context.Background(), SelectInput{
		BaseRelayURL: legacySrv.URL,
		PinNode:      "auto",
	})
	if err != nil || sel.NodeID != protocol.DefaultNodeID || sel.NodeURL != legacySrv.URL {
		t.Fatalf("legacy 404 fallback failed: %+v err=%v", sel, err)
	}
}

func TestShouldSwitchRTT(t *testing.T) {
	if shouldSwitchRTT(100*time.Millisecond, 85*time.Millisecond) {
		t.Fatal("15ms/15% improvement should not switch")
	}
	if shouldSwitchRTT(40*time.Millisecond, 25*time.Millisecond) {
		t.Fatal("15ms (<20ms) improvement should not switch even at 37.5%")
	}
	if shouldSwitchRTT(120*time.Millisecond, 95*time.Millisecond) {
		t.Fatal("25ms (<25%) improvement should not switch")
	}
	if !shouldSwitchRTT(100*time.Millisecond, 75*time.Millisecond) {
		t.Fatal("25ms/25% improvement should switch")
	}
}

func TestNetworkSignatureNonEmpty(t *testing.T) {
	if sig := NetworkSignature(); sig == "" {
		t.Fatal("NetworkSignature returned empty string")
	}
}
