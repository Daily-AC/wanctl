package config

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestValidateProxy(t *testing.T) {
	valid := []string{
		"none",
		"http://127.0.0.1:7890",
		"https://proxy.example.com:8443",
		"http://user:pass@proxy.example.com:8080",
		"socks5://127.0.0.1:1080",
		"socks5h://127.0.0.1:1080",
		"socks5h://user:secret@proxy.internal:1080",
	}
	for _, raw := range valid {
		if err := ValidateProxy(raw); err != nil {
			t.Errorf("ValidateProxy(%q) unexpected error: %v", raw, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"ftp://proxy.example.com:21",
		"ws://proxy.example.com:80",
		"socks4://127.0.0.1:1080",
		"http://",
		"http://:8080",
		"http:opaque",
		"not-a-url",
		"http://127.0.0.1:7890\nX-Injected: 1",
		"http://127.0.0.1:7890\r",
		"http://127.0.0.1:7890\x00",
		"http://proxy example.com:8080",
	}
	for _, raw := range invalid {
		if err := ValidateProxy(raw); err == nil {
			t.Errorf("ValidateProxy(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestProxySettingStoreAndPrecedence(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_PROXY", "")

	if !KnownSetting("proxy") {
		t.Fatal("KnownSetting(proxy) = false, want true")
	}
	if v, src := ProxySetting(); v != "" || src != "" {
		t.Fatalf("unset ProxySetting() = (%q, %q), want empty", v, src)
	}
	if v, src := Setting("proxy"); v != "" || src != "" {
		t.Fatalf("unset Setting(\"proxy\") = (%q, %q), want empty", v, src)
	}
	if got := Proxy(); got != "" {
		t.Fatalf("unset Proxy() = %q, want empty", got)
	}

	if err := SaveSetting("proxy", "socks5h://127.0.0.1:1080"); err != nil {
		t.Fatalf("SaveSetting(proxy): %v", err)
	}
	if got := StoredSetting("proxy"); got != "socks5h://127.0.0.1:1080" {
		t.Fatalf("StoredSetting(proxy) = %q", got)
	}
	if v, src := ProxySetting(); v != "socks5h://127.0.0.1:1080" || src != "config file" {
		t.Fatalf("file ProxySetting() = (%q, %q)", v, src)
	}
	if v, src := Setting("proxy"); v != "socks5h://127.0.0.1:1080" || src != "config file" {
		t.Fatalf("file Setting(\"proxy\") = (%q, %q)", v, src)
	}

	t.Setenv("WANCTL_PROXY", "http://127.0.0.1:7890")
	if v, src := ProxySetting(); v != "http://127.0.0.1:7890" || src != "env WANCTL_PROXY" {
		t.Fatalf("env ProxySetting() = (%q, %q)", v, src)
	}
	if v, src := Setting("proxy"); v != "http://127.0.0.1:7890" || src != "env WANCTL_PROXY" {
		t.Fatalf("env Setting(\"proxy\") = (%q, %q)", v, src)
	}

	t.Setenv("WANCTL_PROXY", "")
	if err := RemoveSetting("proxy"); err != nil {
		t.Fatalf("RemoveSetting(proxy): %v", err)
	}
	if got := StoredSetting("proxy"); got != "" {
		t.Fatalf("StoredSetting(proxy) after remove = %q, want empty", got)
	}
}

func TestProxyFuncPrecedenceAndNoneBypass(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	for _, k := range []string{"WANCTL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}

	targetReq := func() *http.Request {
		u, _ := url.Parse("https://relay.example.com/h/poll")
		return &http.Request{URL: u}
	}

	// 1. Neither WANCTL_PROXY nor file: falls back to HTTP_PROXY/HTTPS_PROXY.
	t.Setenv("HTTPS_PROXY", "http://env-https.invalid:3128")
	fn := ProxyFunc()
	got, err := fn(targetReq())
	if err != nil || got == nil || got.String() != "http://env-https.invalid:3128" {
		t.Fatalf("env fallback = (%v, %v), want http://env-https.invalid:3128", got, err)
	}
	if !ProxyActiveFor("wss://relay.example.com") {
		t.Fatal("ProxyActiveFor(wss) = false, want true")
	}

	// 2. Persisted "none" explicitly bypasses HTTPS_PROXY.
	if err := SaveSetting("proxy", "none"); err != nil {
		t.Fatal(err)
	}
	got, err = fn(targetReq())
	if err != nil || got != nil {
		t.Fatalf("file none bypass = (%v, %v), want (nil, nil)", got, err)
	}
	if ProxyActiveFor("wss://relay.example.com") {
		t.Fatal("ProxyActiveFor(wss) = true with proxy=none, want false")
	}

	// 3. Persisted proxy overrides HTTPS_PROXY.
	if err := SaveSetting("proxy", "socks5://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	got, err = fn(targetReq())
	if err != nil || got == nil || got.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("file proxy = (%v, %v), want socks5://127.0.0.1:1080", got, err)
	}

	// 4. WANCTL_PROXY=none overrides persisted proxy and HTTPS_PROXY.
	t.Setenv("WANCTL_PROXY", "none")
	got, err = fn(targetReq())
	if err != nil || got != nil {
		t.Fatalf("WANCTL_PROXY=none = (%v, %v), want (nil, nil)", got, err)
	}
	if ProxyActive() {
		t.Fatal("ProxyActive() = true with WANCTL_PROXY=none")
	}

	// 5. WANCTL_PROXY URL overrides persisted "none".
	if err := SaveSetting("proxy", "none"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WANCTL_PROXY", "socks5h://127.0.0.1:1081")
	got, err = fn(targetReq())
	if err != nil || got == nil || got.String() != "socks5h://127.0.0.1:1081" {
		t.Fatalf("WANCTL_PROXY URL = (%v, %v), want socks5h://127.0.0.1:1081", got, err)
	}
	if !ProxyActive() {
		t.Fatal("ProxyActive() = false with WANCTL_PROXY set")
	}

	// 6. Invalid WANCTL_PROXY fails closed (returns error, never silently bypasses).
	t.Setenv("WANCTL_PROXY", "ftp://bad-scheme.invalid")
	got, err = fn(targetReq())
	if err == nil || got != nil || !strings.Contains(err.Error(), "scheme") {
		t.Fatalf("invalid WANCTL_PROXY = (%v, %v), want scheme error", got, err)
	}
}
