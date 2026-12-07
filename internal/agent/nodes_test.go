package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
)

func TestAgentStartupSelectsLowestRTTNodeAndSwitches(t *testing.T) {
	for _, tr := range []string{"http", "ws"} {
		t.Run(tr, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())

			var satConnCount, primaryConnCount atomic.Int32
			var satDelay, primaryDelay atomic.Int64
			satDelay.Store(int64(2 * time.Millisecond))
			primaryDelay.Store(int64(50 * time.Millisecond))

			matchPath := "/h/poll"
			if tr == "ws" {
				matchPath = "/agent"
			}

			satRelay := relay.New(relay.EnvTokenStore("tok:alice"))
			satMux := http.NewServeMux()
			satMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(time.Duration(satDelay.Load()))
				w.Write([]byte("ok"))
			})
			satMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == matchPath {
					satConnCount.Add(1)
				}
				satRelay.Handler().ServeHTTP(w, r)
			})
			satSrv := httptest.NewServer(satMux)
			defer satSrv.Close()

			primaryRelay := relay.New(relay.EnvTokenStore("tok:alice"))
			var primarySrv *httptest.Server
			primaryMux := http.NewServeMux()
			primaryMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(time.Duration(primaryDelay.Load()))
				w.Write([]byte("ok"))
			})
			primaryMux.HandleFunc("/nodes", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(protocol.NodeDirectory{
					DefaultNode: "tchk",
					Nodes: []protocol.RelayNode{
						{ID: "tchk", URL: primarySrv.URL, Primary: true, Healthy: true},
						{ID: "ls", URL: satSrv.URL, Healthy: true},
					},
				})
			})
			primaryMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == matchPath {
					primaryConnCount.Add(1)
				}
				primaryRelay.Handler().ServeHTTP(w, r)
			})
			primarySrv = httptest.NewServer(primaryMux)
			defer primarySrv.Close()

			ag, err := New(Options{
				RelayURL:  primarySrv.URL,
				Token:     "tok",
				Name:      "agent-node-test",
				Transport: tr,
				RelayNode: "auto",
				AutoYes:   true,
				Mode:      policy.ModeBypass,
			})
			if err != nil {
				t.Fatal(err)
			}
			ag.nodeNetCheckInterval = 50 * time.Millisecond
			ag.nodeProbeInterval = 100 * time.Millisecond
			t.Cleanup(ag.Close)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go ag.Run(ctx)

			deadline := time.Now().Add(4 * time.Second)
			for satConnCount.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if satConnCount.Load() == 0 {
				t.Fatalf("expected agent (%s) to connect to lowest-RTT satellite ls, primaryConns=%d", tr, primaryConnCount.Load())
			}

			// Flip RTTs dramatically so idle re-probe switches agent to primarySrv.
			satDelay.Store(int64(80 * time.Millisecond))
			primaryDelay.Store(int64(1 * time.Millisecond))

			deadline = time.Now().Add(4 * time.Second)
			for primaryConnCount.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if primaryConnCount.Load() == 0 {
				t.Fatalf("expected agent (%s) periodic idle re-probe to switch to faster primary node", tr)
			}
		})
	}
}

func TestAgentPinnedNodeRefusesMissingNode(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	srv := httptest.NewServer(relay.New(relay.EnvTokenStore("tok:alice")).Handler())
	defer srv.Close()

	ag, err := New(Options{
		RelayURL:  srv.URL,
		Token:     "tok",
		Name:      "pin-box",
		Transport: "http",
		RelayNode: "nonexistent-node",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := ag.Run(ctx); err == nil {
		t.Fatal("expected pinned missing node to fail Run")
	}
}
