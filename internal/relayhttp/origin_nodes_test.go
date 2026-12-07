package relayhttp

import "testing"

func TestNodeOriginAndRelayHTTPOriginValidation(t *testing.T) {
	if got, err := RelayHTTPOrigin("https://user:pass@relay.example.com"); err == nil || got != "" {
		t.Fatalf("RelayHTTPOrigin accepted userinfo: %q (%v)", got, err)
	}
	if got, err := RelayHTTPOrigin("wss://relay.example.com/v1/edge/"); err != nil || got != "https://relay.example.com/v1/edge" {
		t.Fatalf("RelayHTTPOrigin path preservation broken: %q (%v)", got, err)
	}

	for _, bad := range []string{
		"",
		"ftp://sat.example.com",
		"https://user:pass@sat.example.com",
		"https://sat.example.com/path",
		"https://sat.example.com?q=1",
		"https://sat.example.com#frag",
	} {
		if got, err := NodeOrigin(bad); err == nil || got != "" {
			t.Fatalf("NodeOrigin(%q) = %q (%v), want error", bad, got, err)
		}
	}

	if got, err := NodeOrigin("wss://sat.example.com:8443/"); err != nil || got != "https://sat.example.com:8443" {
		t.Fatalf("NodeOrigin(wss://sat.example.com:8443/) = %q (%v), want https://sat.example.com:8443", got, err)
	}

	if !IsLoopbackHost("127.0.0.1:8080") || !IsLoopbackHost("localhost:9000") || !IsLoopbackHost("[::1]:8080") {
		t.Fatal("IsLoopbackHost rejected valid loopback host")
	}
	if IsLoopbackHost("sat.example.com:8080") || IsLoopbackHost("10.0.0.1") {
		t.Fatal("IsLoopbackHost accepted non-loopback host")
	}

	if AllowsNodeScheme("http://sat.example.com", "https://primary.example.com") {
		t.Fatal("AllowsNodeScheme allowed http:// downgrade for non-loopback node")
	}
	if !AllowsNodeScheme("http://127.0.0.1:8080", "https://primary.example.com") {
		t.Fatal("AllowsNodeScheme rejected loopback http:// node")
	}
	if !AllowsNodeScheme("https://sat.example.com", "https://primary.example.com") {
		t.Fatal("AllowsNodeScheme rejected https:// node")
	}
}
