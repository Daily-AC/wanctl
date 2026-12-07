package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"wanctl/internal/policy"
	"wanctl/internal/relayhttp"
)

func TestDelegationAndNotifyHTTPClientsHonorDefaultProxyFunc(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())

	var (
		mu   sync.Mutex
		hits []string
	)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/agent/delegation-check":
			w.WriteHeader(http.StatusNoContent)
		case "/agent/notify-policy":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"include_detail":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { relayhttp.SetDefaultProxyFunc(nil) })
	relayhttp.SetDefaultProxyFunc(func(*http.Request) (*url.URL, error) { return proxyURL, nil })

	ag, err := New(Options{
		RelayURL:  "http://relay.invalid:8080",
		Token:     "tok",
		Name:      "proxy-agent",
		Transport: "http",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if !ag.relayCheckNoContent(ctx, "/agent/delegation-check", url.Values{"device": {ag.DeviceID()}}) {
		t.Fatal("relayCheckNoContent returned false via proxy")
	}
	if err := ag.refreshNotifyPolicy(ctx); err != nil {
		t.Fatalf("refreshNotifyPolicy via proxy: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 2 || hits[0] != "/agent/delegation-check" || hits[1] != "/agent/notify-policy" {
		t.Fatalf("proxy hits = %v, want [/agent/delegation-check /agent/notify-policy]", hits)
	}
}
