package client

import (
	"bytes"
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
	"wanctl/internal/policy"
	"wanctl/internal/relay"
)

func TestProbeProxyUsesConfigAndNoneBypass(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	for _, k := range []string{"WANCTL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	target, _ := url.Parse("https://relay.example.com")

	if err := config.SaveSetting("proxy", "socks5h://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	got := probeProxy(target)
	if !got.Active || got.Source != "config file" || got.Proxy != "socks5h://127.0.0.1:1080" || got.Error != "" {
		t.Fatalf("config file probeProxy = %+v", got)
	}

	t.Setenv("WANCTL_PROXY", "http://alice:secret@127.0.0.1:7890")
	got = probeProxy(target)
	if !got.Active || got.Source != "env WANCTL_PROXY" || got.Proxy != "http://127.0.0.1:7890" || got.Error != "" {
		t.Fatalf("env probeProxy = %+v (must redact credentials)", got)
	}

	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:3128")
	t.Setenv("WANCTL_PROXY", "none")
	got = probeProxy(target)
	if got.Active || got.Source != "env WANCTL_PROXY (none)" || got.Proxy != "" {
		t.Fatalf("none bypass probeProxy = %+v", got)
	}
}

func TestHTTPPushPullPopulateTransferChunkTelemetry(t *testing.T) {
	srv := httptest.NewServer(relay.New(relay.EnvTokenStore("tok:alice")).Handler())
	defer srv.Close()

	// Agent over HTTP transport in its own config dir.
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	ag, err := agent.New(agent.Options{
		RelayURL:  srv.URL,
		Token:     "tok",
		Name:      "telemetry-box",
		AutoYes:   true,
		Transport: "http",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)
	t.Cleanup(func() {
		cancel()
		ag.Close()
	})
	time.Sleep(300 * time.Millisecond)

	// Controller over HTTP transport with isolated config dir for metrics.jsonl.
	ctrlDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", ctrlDir)
	t.Setenv("WANCTL_RELAY", srv.URL)
	t.Setenv("WANCTL_TOKEN", "tok")
	t.Setenv("WANCTL_TRANSPORT", "http")
	t.Setenv("WANCTL_TELEMETRY", "off")

	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	trustServer(t, c, "telemetry-box")

	payload := bytes.Repeat([]byte("stage-1b-compressible-payload-line-0123456789\n"), 8<<10)
	local := filepath.Join(t.TempDir(), "in.txt")
	if err := os.WriteFile(local, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(t.TempDir(), "remote.txt")
	if err := c.Push(ctx, "telemetry-box", local, remote); err != nil {
		t.Fatalf("Push: %v", err)
	}

	back := filepath.Join(t.TempDir(), "out.txt")
	if err := c.Pull(ctx, "telemetry-box", remote, back); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	got, err := os.ReadFile(back)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Pull mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
	}

	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := store.ReadMetrics(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var upEv, downEv *metrics.TransferEvent
	for i := range evs {
		if evs[i].Group != metrics.GroupTransfer || evs[i].Transfer == nil {
			continue
		}
		switch evs[i].Transfer.Dir {
		case metrics.DirUp:
			upEv = evs[i].Transfer
		case metrics.DirDown:
			downEv = evs[i].Transfer
		}
	}
	if upEv == nil || downEv == nil {
		t.Fatalf("missing transfer events: up=%v down=%v (total events=%d)", upEv, downEv, len(evs))
	}
	for name, ev := range map[string]*metrics.TransferEvent{"up": upEv, "down": downEv} {
		if ev.Path != metrics.PathRelayHTTP {
			t.Errorf("%s Path = %q, want %q", name, ev.Path, metrics.PathRelayHTTP)
		}
		if !ev.Compressed || ev.BytesRaw != int64(len(payload)) || ev.BytesWire <= 0 || ev.BytesWire >= ev.BytesRaw {
			t.Errorf("%s compression stats unexpected: %+v", name, *ev)
		}
		if ev.ChunkCount <= 0 || ev.ChunkMin <= 0 || ev.ChunkMax < ev.ChunkMin {
			t.Errorf("%s httpconn chunk stats not populated: %+v", name, *ev)
		}
	}
}

func TestPooledExecDoesNotPolluteSubsequentPushPullTransferStats(t *testing.T) {
	srv := httptest.NewServer(relay.New(relay.EnvTokenStore("tok:alice")).Handler())
	defer srv.Close()

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	ag, err := agent.New(agent.Options{
		RelayURL:  srv.URL,
		Token:     "tok",
		Name:      "pool-clean-box",
		AutoYes:   true,
		Transport: "http",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ag.Run(ctx)
	t.Cleanup(func() {
		cancel()
		ag.Close()
	})
	time.Sleep(300 * time.Millisecond)

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_RELAY", srv.URL)
	t.Setenv("WANCTL_TOKEN", "tok")
	t.Setenv("WANCTL_TRANSPORT", "http")
	t.Setenv("WANCTL_TELEMETRY", "off")

	c, err := New()
	if err != nil {
		t.Fatal(err)
	}
	pool := NewSessionPool()
	defer pool.Close()
	c.UseSessionPool(pool)
	trustServer(t, c, "pool-clean-box")

	// 1. Prime the pooled connection with an Exec and a large Push (>64 KiB) so
	//    prior up/down chunks exist on the underlying *httpconn.Conn.
	large := bytes.Repeat([]byte("large-uncompressible-noise-"), 4<<10)
	largeFile := filepath.Join(t.TempDir(), "large.bin")
	if err := os.WriteFile(largeFile, large, 0o644); err != nil {
		t.Fatal(err)
	}
	largeRemote := filepath.Join(t.TempDir(), "remote-large.bin")
	if err := c.Push(ctx, "pool-clean-box", largeFile, largeRemote); err != nil {
		t.Fatalf("large Push: %v", err)
	}

	// Run an Exec carrying a >16 KiB command on the same pooled connection
	// before a tiny 32-byte Push & Pull.
	bigEcho := "echo " + string(bytes.Repeat([]byte("x"), 16<<10))
	if code, err := c.Exec(ctx, ExecRequest{Target: "pool-clean-box", Command: bigEcho, OneShot: true}); err != nil || code != 0 {
		t.Fatalf("Exec: code=%d err=%v", code, err)
	}

	tiny := []byte("tiny-32-byte-payload-0123456789!")
	tinyFile := filepath.Join(t.TempDir(), "tiny.txt")
	if err := os.WriteFile(tinyFile, tiny, 0o644); err != nil {
		t.Fatal(err)
	}
	tinyRemote := filepath.Join(t.TempDir(), "remote-tiny.txt")
	if err := c.Push(ctx, "pool-clean-box", tinyFile, tinyRemote); err != nil {
		t.Fatalf("tiny Push: %v", err)
	}

	// Run another large Exec before tiny Pull so downStats has prior chunks if unreset.
	if code, err := c.Exec(ctx, ExecRequest{Target: "pool-clean-box", Command: bigEcho, OneShot: true}); err != nil || code != 0 {
		t.Fatalf("Exec 2: code=%d err=%v", code, err)
	}
	tinyBack := filepath.Join(t.TempDir(), "tiny-back.txt")
	if err := c.Pull(ctx, "pool-clean-box", tinyRemote, tinyBack); err != nil {
		t.Fatalf("tiny Pull: %v", err)
	}

	store, err := eventlog.OpenMetrics()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := store.ReadMetrics(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var tinyUp, tinyDown *metrics.TransferEvent
	for i := range evs {
		if evs[i].Group != metrics.GroupTransfer || evs[i].Transfer == nil {
			continue
		}
		if evs[i].Transfer.BytesRaw == int64(len(tiny)) {
			switch evs[i].Transfer.Dir {
			case metrics.DirUp:
				tinyUp = evs[i].Transfer
			case metrics.DirDown:
				tinyDown = evs[i].Transfer
			}
		}
	}
	if tinyUp == nil || tinyDown == nil {
		t.Fatalf("missing tiny transfer events: up=%v down=%v", tinyUp, tinyDown)
	}
	// Prior 16 KiB Exec chunks must NOT bleed into the 32-byte Push/Pull ChunkMax.
	if tinyUp.ChunkMax >= 4096 || tinyUp.ChunkCount <= 0 {
		t.Fatalf("tiny Push polluted by prior Exec/Push: %+v", *tinyUp)
	}
	if tinyDown.ChunkMax >= 4096 || tinyDown.ChunkCount <= 0 {
		t.Fatalf("tiny Pull polluted by prior Exec: %+v", *tinyDown)
	}
}
