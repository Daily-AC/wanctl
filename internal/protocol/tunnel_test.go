package protocol

import "testing"

func TestParseTunnelTarget(t *testing.T) {
	for _, raw := range []string{"localhost:1", "db-1.example:443", "127.0.0.1:65535", "[::1]:22", "[2001:db8::1]:443"} {
		if _, _, err := ParseTunnelTarget(raw); err != nil {
			t.Errorf("valid target %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"", "*", "*:80", "*.example:80", "db:0", "db:+80", "db:080", "db:65536", "db:http", "db:80 ", "db.:80",
		"DB:80", "db..example:80", "a-.example:80", "foo@127.0.0.1:80", "[db]:80", "db/path:80", "db:80:90",
		"0.0.0.0:42", "169.254.1.1:80", "224.0.0.1:80", "127.1:80", "2130706433:80", "0177.0.0.1:80",
		"::1:80", "[::]:80", "[::ffff:127.0.0.1]:80", "[fe80::1%test]:443", "[::1%test]:443", "a\x00b:80",
	} {
		if _, _, err := ParseTunnelTarget(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}
