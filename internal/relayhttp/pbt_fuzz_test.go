package relayhttp

import (
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
)

func TestPBT_RelayHTTPOriginIdempotentAndHostSafe(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 11))
	schemes := []string{"ws", "wss", "http", "https"}
	hosts := []string{
		"relay.aws.example.com",
		"ws.internal.local:8080",
		"wanctl-relay.z10.dev",
		"127.0.0.1:18080",
		"news.ws-edge.example",
	}
	paths := []string{"", "/", "/relay", "/v1/edge/"}
	for i := 0; i < 300; i++ {
		sch := schemes[rng.IntN(len(schemes))]
		host := hosts[rng.IntN(len(hosts))]
		p := paths[rng.IntN(len(paths))]
		raw := "  " + sch + "://" + host + p + "?token=abc#frag  "

		got, err := RelayHTTPOrigin(raw)
		if err != nil {
			t.Fatalf("case %d RelayHTTPOrigin(%q): %v", i, raw, err)
		}
		// Law 1: idempotence f(f(x)) == f(x).
		again, err := RelayHTTPOrigin(got)
		if err != nil || again != got {
			t.Fatalf("case %d not idempotent: first=%q second=%q err=%v", i, got, again, err)
		}
		// Law 2: host is preserved verbatim (never mangles "ws" inside hostname).
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("case %d unparseable result %q: %v", i, got, err)
		}
		if u.Host != host {
			t.Fatalf("case %d host mangled: got %q want %q (from %q)", i, u.Host, host, raw)
		}
		// Law 3: scheme normalized strictly to http or https, no query/fragment/trailing slash.
		wantScheme := sch
		if sch == "ws" {
			wantScheme = "http"
		} else if sch == "wss" {
			wantScheme = "https"
		}
		if u.Scheme != wantScheme || u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(got, "/") {
			t.Fatalf("case %d violated normalization invariant: %q", i, got)
		}
	}
}

func FuzzRelayHTTPOrigin(f *testing.F) {
	f.Add("ws://relay.aws.example:8080/path?x=1#f")
	f.Add("wss://wanctl-relay.z10.dev/")
	f.Add("http://127.0.0.1:8080")
	f.Add("ftp://bad.example")
	f.Add("")
	f.Fuzz(func(t *testing.T, raw string) {
		got, err := RelayHTTPOrigin(raw)
		if err != nil {
			return
		}
		again, err := RelayHTTPOrigin(got)
		if err != nil || again != got {
			t.Fatalf("RelayHTTPOrigin not idempotent for %q -> %q -> (%q, %v)", raw, got, again, err)
		}
		if strings.HasSuffix(got, "/") {
			t.Fatalf("trailing slash remained: %q", got)
		}
	})
}
