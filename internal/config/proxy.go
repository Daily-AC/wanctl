package config

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"wanctl/internal/relayhttp"
)

const (
	envProxy = "WANCTL_PROXY"
	// ProxyNone disables proxy usage even when HTTP_PROXY / HTTPS_PROXY are set.
	ProxyNone = "none"
)

func init() {
	settingFiles["proxy"] = "proxy"
}

// ValidateProxy checks that raw is either "none" or a valid http, https,
// socks5, or socks5h proxy URL with a host and no control or whitespace characters.
func ValidateProxy(raw string) error {
	if raw == "" {
		return fmt.Errorf("proxy: value must not be empty (use \"none\" to disable)")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return fmt.Errorf("proxy: must not contain whitespace or control characters")
	}
	if raw == ProxyNone {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("proxy: %q is not a valid URL", raw)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return nil
	default:
		return fmt.Errorf("proxy: scheme %q not supported (want http, https, socks5, socks5h, or \"none\")", u.Scheme)
	}
}

// ProxySetting resolves the configured proxy setting and reports its source
// ("env WANCTL_PROXY", "config file", or "" when unset).
func ProxySetting() (value, source string) {
	if v := os.Getenv(envProxy); v != "" {
		return v, "env " + envProxy
	}
	if v := StoredSetting("proxy"); v != "" {
		return v, "config file"
	}
	return "", ""
}

// Proxy returns the active proxy setting from WANCTL_PROXY or <config>/proxy,
// or "" when unset (meaning fall back to environment HTTP_PROXY/HTTPS_PROXY).
func Proxy() string {
	v, _ := ProxySetting()
	return v
}

// ProxyFunc returns the http.Transport Proxy resolver implementing precedence:
// WANCTL_PROXY env > <config>/proxy > http.ProxyFromEnvironment.
// A literal "none" returns (nil, nil), explicitly bypassing env proxy variables.
func ProxyFunc() func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		v, _ := ProxySetting()
		if v == "" {
			return http.ProxyFromEnvironment(req)
		}
		if v == ProxyNone {
			return nil, nil
		}
		if err := ValidateProxy(v); err != nil {
			return nil, err
		}
		return url.Parse(v)
	}
}

// ProxyActiveFor reports whether a request to rawURL would route through a proxy.
func ProxyActiveFor(rawURL string) bool {
	var u *url.URL
	if rawURL != "" {
		if origin, err := relayhttp.RelayHTTPOrigin(rawURL); err == nil {
			u, _ = url.Parse(origin)
		} else if parsed, err := url.Parse(rawURL); err == nil && parsed.Host != "" {
			u = parsed
		}
	}
	if u == nil {
		u = &url.URL{Scheme: "https", Host: "relay.invalid"}
	}
	pu, err := ProxyFunc()(&http.Request{URL: u})
	return err == nil && pu != nil
}

// ProxyActive reports whether outbound relay traffic is currently routed through a proxy.
func ProxyActive() bool {
	if relay, err := Relay(); err == nil && relay != "" {
		return ProxyActiveFor(relay)
	}
	return ProxyActiveFor("")
}
