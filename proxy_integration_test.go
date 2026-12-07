package main

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"wanctl/internal/config"
	"wanctl/internal/notify"
	"wanctl/internal/relayhttp"
	"wanctl/internal/wsconn"
)

func TestConfigCmdProxySetShowUnset(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_PROXY", "")

	if err := configSet([]string{"proxy=socks5h://127.0.0.1:1080"}); err != nil {
		t.Fatalf("configSet proxy: %v", err)
	}
	if got := config.StoredSetting("proxy"); got != "socks5h://127.0.0.1:1080" {
		t.Fatalf("StoredSetting(proxy) = %q", got)
	}

	stdout, _, err := captureStdio(t, configShow)
	if err != nil {
		t.Fatalf("configShow: %v", err)
	}
	if !strings.Contains(stdout, "proxy") || !strings.Contains(stdout, "socks5h://127.0.0.1:1080") {
		t.Fatalf("configShow missing proxy entry:\n%s", stdout)
	}

	if err := configSet([]string{"proxy=none"}); err != nil {
		t.Fatalf("configSet proxy=none: %v", err)
	}
	if got := config.StoredSetting("proxy"); got != "none" {
		t.Fatalf("StoredSetting(proxy) = %q, want none", got)
	}

	if err := configSet([]string{"proxy=ftp://invalid.example"}); err == nil {
		t.Fatal("configSet accepted unsupported ftp:// proxy scheme")
	}

	if err := configUnset([]string{"proxy"}); err != nil {
		t.Fatalf("configUnset proxy: %v", err)
	}
	if got := config.StoredSetting("proxy"); got != "" {
		t.Fatalf("StoredSetting(proxy) after unset = %q, want empty", got)
	}
}

func TestServiceProxyPropagationAndInjectionSafety(t *testing.T) {
	extra, err := serviceAgentArgs("box", "", "", "https://relay.example.org", "http")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("systemd_unit_escaping_and_injection_guard", func(t *testing.T) {
		body, err := systemdUnitBody("/usr/local/bin/wanctl", extra, "http://user%20a:p%20s@127.0.0.1:7890/p%20q")
		if err != nil {
			t.Fatalf("systemdUnitBody: %v", err)
		}
		if !strings.Contains(body, `Environment="WANCTL_PROXY=http://user%%20a:p%%20s@127.0.0.1:7890/p%%20q"`) {
			t.Fatalf("systemd unit missing escaped WANCTL_PROXY:\n%s", body)
		}
		envLine, err := systemdEnvLine("WANCTL_PROXY", "http://box%h%u:7890")
		if err != nil {
			t.Fatalf("systemdEnvLine: %v", err)
		}
		if !strings.Contains(envLine, "WANCTL_PROXY=http://box%%h%%u:7890") {
			t.Fatalf("systemdEnvLine = %q", envLine)
		}
		if _, err := systemdUnitBody("/usr/local/bin/wanctl", extra, "http://127.0.0.1:7890\nExecStartPost=/tmp/evil"); err == nil {
			t.Fatal("systemdUnitBody accepted newline injection")
		}
		noProxyBody, err := systemdUnitBody("/usr/local/bin/wanctl", extra, "")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(noProxyBody, "WANCTL_PROXY") {
			t.Fatalf("empty proxy emitted WANCTL_PROXY:\n%s", noProxyBody)
		}
	})

	t.Run("launchd_plist_xml_escaping", func(t *testing.T) {
		plist, err := macPlistBody("/usr/local/bin/wanctl", extra, "/tmp/a&b<c>.log", "http://127.0.0.1:7890/?a=1&b=2")
		if err != nil {
			t.Fatalf("macPlistBody: %v", err)
		}
		if !strings.Contains(plist, "<key>EnvironmentVariables</key>") ||
			!strings.Contains(plist, "<key>WANCTL_PROXY</key>") ||
			!strings.Contains(plist, "<string>http://127.0.0.1:7890/?a=1&amp;b=2</string>") ||
			!strings.Contains(plist, "<string>/tmp/a&amp;b&lt;c&gt;.log</string>") {
			t.Fatalf("launchd plist missing escaped WANCTL_PROXY:\n%s", plist)
		}
		var doc any
		if err := xml.NewDecoder(strings.NewReader(plist)).Decode(&doc); err != nil {
			t.Fatalf("launchd plist XML invalid: %v\n%s", err, plist)
		}
		noProxyPlist, err := macPlistBody("/usr/local/bin/wanctl", extra, "/tmp/agent.log", "")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(noProxyPlist, "EnvironmentVariables") {
			t.Fatalf("empty proxy emitted EnvironmentVariables:\n%s", noProxyPlist)
		}
	})

	t.Run("windows_task_args_with_proxy", func(t *testing.T) {
		withProxy, err := serviceAgentArgsWithProxy("box", "", "", "https://relay.example.org", "http", "socks5h://127.0.0.1:1080")
		if err != nil {
			t.Fatalf("serviceAgentArgsWithProxy: %v", err)
		}
		got := strings.Join(withProxy, " ")
		if !strings.Contains(got, "--proxy socks5h://127.0.0.1:1080") {
			t.Fatalf("args = %q, want --proxy", got)
		}
		taskXML := winTaskXML(`LAB\alice`, `C:\Windows\System32\conhost.exe`, `C:\wanctl\wanctl.exe`, withProxy)
		dec := xml.NewDecoder(strings.NewReader(taskXML))
		dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
		var parsed struct {
			Arguments string `xml:"Actions>Exec>Arguments"`
		}
		if err := dec.Decode(&parsed); err != nil {
			t.Fatalf("winTaskXML decode: %v", err)
		}
		if !strings.Contains(parsed.Arguments, `"--proxy" "socks5h://127.0.0.1:1080"`) {
			t.Fatalf("Arguments = %q", parsed.Arguments)
		}
		if _, err := serviceAgentArgsWithProxy("box", "", "", "https://relay.example.org", "http", "ftp://bad"); err == nil {
			t.Fatal("serviceAgentArgsWithProxy accepted ftp://")
		}
	})
}

func TestCmdAgentProxyFlagValidation(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Cleanup(func() {
		relayhttp.SetDefaultProxyFunc(nil)
		wsconn.SetDefaultProxyFunc(nil)
	})
	err := cmdAgent(context.Background(), []string{"--proxy", "ftp://bad.example", "--relay", "https://relay.example.org", "--token", "tok"})
	if err == nil || !strings.Contains(err.Error(), "scheme") {
		t.Fatalf("cmdAgent(--proxy ftp://...) = %v, want scheme error", err)
	}
}

func TestNotifySenderIgnoresAllProxySettingsSSRF(t *testing.T) {
	var proxyHits atomic.Int64
	proxyTrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "proxy trap should never be contacted", http.StatusForbidden)
	}))
	defer proxyTrap.Close()

	t.Setenv("HTTP_PROXY", proxyTrap.URL)
	t.Setenv("HTTPS_PROXY", proxyTrap.URL)
	t.Setenv("ALL_PROXY", proxyTrap.URL)
	t.Setenv("WANCTL_PROXY", proxyTrap.URL)

	sender := notify.NewSender(notify.Options{})
	clientVal := reflect.ValueOf(sender).Elem().FieldByName("client")
	hc := (*http.Client)(clientVal.UnsafePointer())
	tr, ok := hc.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("notify sender transport type = %T, want *http.Transport", hc.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("notify sender Transport.Proxy must remain nil for SSRF safety")
	}
	if os.Getenv("WANCTL_PROXY") != proxyTrap.URL {
		t.Fatal("test setup sanity check failed")
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy trap was contacted %d times", proxyHits.Load())
	}
}
