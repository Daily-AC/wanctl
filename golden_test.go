package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/catalog"
	"wanctl/internal/client"
	"wanctl/internal/eventlog"
	"wanctl/internal/relayhttp"
	"wanctl/internal/release"
	"wanctl/internal/serverlog"
)

func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name+".golden")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir golden dir: %v", err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("write golden %s: %v", path, err)
		}
		return
	}
	wantBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v (run UPDATE_GOLDEN=1 go test -run TestGolden . to initialize)", path, err)
	}
	want := string(wantBytes)
	if got != want {
		t.Fatalf("golden snapshot %q drifted:\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func TestGolden_HelpIndex(t *testing.T) {
	got := catalog.Index("https://wanctl-relay.z10.dev", "https://wanctl.z10.dev")
	assertGolden(t, "help_index", got)
}

func TestGolden_PeersOutput(t *testing.T) {
	got := sharedPeerLines([]client.SharedDevice{
		{
			Owner:  "daily-ac",
			Device: "8e894048-2222-4333-8444-555566667777",
			Label:  "lab-gpu",
			Target: "daily-ac/8e894048-2222-4333-8444-555566667777",
			Online: true,
		},
		{
			Owner:  "daily-ac",
			Device: "aa11",
			Label:  "aa11",
			Target: "daily-ac/aa11",
			Online: false,
		},
		{
			Owner:  "ops",
			Device: "edge-01",
			Label:  "prod-edge",
			Target: "ops/edge-01",
			Online: true,
		},
	})
	assertGolden(t, "peers_shared", got)
}

func TestGolden_CLIErrors(t *testing.T) {
	var lines []string
	formatPortalErr := func(label string, err error) string {
		var ie *agent.InstallError
		if errors.As(err, &ie) {
			return label + "=" + ie.Reason + " | " + ie.Error()
		}
		return label + "=" + err.Error()
	}

	_, errMissing := fetchPortalUpdate("v9.9.9", []string{"https://releases.example.com"}, func(base string) (updateFetch, error) {
		return updateFetch{}, &updateHTTPError{StatusCode: http.StatusNotFound, Status: "404 Not Found", URL: base + "/" + release.ManifestName}
	})
	lines = append(lines, formatPortalErr("portal_missing", errMissing))

	_, errUnreach := fetchPortalUpdate("v0.30.0", []string{"https://releases.example.com"}, func(base string) (updateFetch, error) {
		return updateFetch{}, &updateHTTPError{StatusCode: http.StatusBadGateway, Status: "502 Bad Gateway", URL: base + "/" + release.ManifestName}
	})
	lines = append(lines, formatPortalErr("portal_unreachable", errUnreach))

	_, errUnexpected := fetchPortalUpdate("v0.30.0", []string{"https://releases.example.com"}, func(string) (updateFetch, error) {
		return updateFetch{}, errors.New("corrupt manifest signature")
	})
	lines = append(lines, formatPortalErr("portal_unexpected", errUnexpected))

	for _, raw := range []string{"", "ftp://relay.example.com", "ws://", "ws://::"} {
		_, err := relayhttp.RelayHTTPOrigin(raw)
		lines = append(lines, "relay_origin("+raw+")="+err.Error())
	}

	assertGolden(t, "cli_errors", strings.Join(lines, "\n")+"\n")
}

func TestGolden_EventAndServerLogs(t *testing.T) {
	fixedTS := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	exitZero := 0
	ev := eventlog.Event{
		Ts:       fixedTS,
		Type:     "exec",
		PeerFP:   "SHA256:fixed-controller-fingerprint",
		PeerName: "ci-runner",
		Detail:   eventlog.RedactText("curl -H 'Authorization: Bearer secret_tok_123456' https://api.example.com?token=topsecret"),
		Cwd:      "/srv/app",
		Decision: "approved",
		Exit:     &exitZero,
	}
	evJSON, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}

	now := time.Now().UTC()
	buf := serverlog.New(16, 4096)
	buf.AppendAt(now.Add(-3*time.Second), "2026/11/28 12:00:00 relay: accepted token=wanctl_0123456789abcdef0123456789abcdef01234567")
	buf.AppendAt(now.Add(-2*time.Second), "2026/11/28 12:00:01 relay: header Authorization: Bearer super_secret_value")
	buf.AppendAt(now.Add(-1*time.Second), "2026/11/28 12:00:02 relay: session closed cleanly")
	resp := buf.Read(serverlog.Query{Service: "relay", Limit: 10, Since: time.Hour})
	var formatted bytes.Buffer
	if err := serverlog.Format(&formatted, resp); err != nil {
		t.Fatalf("format serverlog: %v", err)
	}

	got := "=== eventlog.jsonl ===\n" + string(evJSON) + "\n=== serverlog ===\n" + formatted.String()
	assertGolden(t, "event_and_server_logs", got)
}
