package main

import (
	"bytes"
	"crypto/rand"
	"io"
	"strings"
	"testing"
)

func TestTunnelLocalBindAndModes(t *testing.T) {
	t.Setenv("WANCTL_WORKSPACE", "")
	t.Setenv("WANCTL_SOCKS_PASSWORD", rand.Text())
	parse := func(flags ...string) (tunnelSpec, error) {
		return parseTunnel(append([]string{"--target", "lab"}, flags...))
	}
	for _, tc := range []struct {
		flag, value, target string
	}{
		{"-L", "8123:127.0.0.1:8080", "127.0.0.1:8080"},
		{"-L", "127.0.0.1:8123:db.example:443", "db.example:443"},
		{"-L", "8123:[::1]:8443", "[::1]:8443"},
		{"-D", "8123", ""},
		{"-D", "127.0.0.1:8123", ""},
	} {
		got, err := parse(tc.flag, tc.value)
		if err != nil || got.bind.String() != "127.0.0.1:8123" || got.destination != tc.target {
			t.Errorf("bad loopback forward %q: %v", tc.value, err)
		}
	}
	for _, flags := range [][]string{
		{}, {"-R", "1234:host:80"}, {"-L", "0.0.0.0:1234:host:80"},
		{"-D", "[::]:1080"}, {"-D", "0.0.0.0:1080"}, {"-D", "192.0.2.1:1080"},
		{"-L", "localhost:8888:host:80"}, {"-L", "8888:*:80"}, {"-L", "80:broken"},
		{"-L", "0180:host:80"}, {"-D", "0"}, {"-D", "65536"}, {"-D", "1080", "extra"},
		{"-D", "1080", "-L", "8888:host:80"}, {"-D", "1080", "-D", "1081"},
		{"-D", "1080", "--socks-user", ""}, {"-D", "1080", "--socks-user", strings.Repeat("u", 256)},
	} {
		if _, err := parse(flags...); err == nil {
			t.Errorf("accepted %q", flags)
		}
	}
	for _, password := range []string{"", strings.Repeat("x", 256)} {
		t.Setenv("WANCTL_SOCKS_PASSWORD", password)
		if _, err := parse("-D", "1080"); err == nil {
			t.Fatal("accepted a missing or oversized credential")
		}
	}
	t.Setenv("WANCTL_WORKSPACE", "restricted")
	if _, err := parse("-L", "8000:localhost:8080"); err == nil {
		t.Fatal("workspace fell through to legacy device")
	}
}

func TestSOCKSConnectOnly(t *testing.T) {
	auth := []byte{5, 2, 0, 2, 1, 1, 'u', 1, 'p'}
	withAuth := func(request ...byte) []byte { return append(bytes.Clone(auth), request...) }
	for _, tc := range []struct {
		name   string
		wire   []byte
		reply  []byte
		target string
	}{
		{"no-auth", []byte{5, 1, 0}, []byte{5, 255}, ""},
		{"bad-password", []byte{5, 1, 2, 1, 1, 'u', 1, 'x'}, []byte{5, 2, 1, 1}, ""},
		{"longer-password", []byte{5, 1, 2, 1, 1, 'u', 2, 'p', 'x'}, []byte{5, 2, 1, 1}, ""},
		{"empty-password", []byte{5, 1, 2, 1, 1, 'u', 0}, []byte{5, 2, 1, 1}, ""},
		{"bad-user", []byte{5, 1, 2, 1, 1, 'x', 1, 'p'}, []byte{5, 2, 1, 1}, ""},
		{"bind", withAuth(5, 2, 0, 1), []byte{5, 2, 1, 0, 5, 7}, ""},
		{"udp", withAuth(5, 3, 0, 1), []byte{5, 2, 1, 0, 5, 7}, ""},
		{"reserved", withAuth(5, 1, 1, 1), []byte{5, 2, 1, 0, 5, 1}, ""},
		{"unknown-type", withAuth(5, 1, 0, 2), []byte{5, 2, 1, 0, 5, 8}, ""},
		{"zero-port", withAuth(5, 1, 0, 1, 127, 0, 0, 1, 0, 0), []byte{5, 2, 1, 0, 5, 2}, ""},
		{"wildcard", withAuth(5, 1, 0, 3, 1, '*', 0, 80), []byte{5, 2, 1, 0, 5, 2}, ""},
		{"domain", withAuth(5, 1, 0, 3, 2, 'd', 'b', 0, 80), []byte{5, 2, 1, 0}, "db:80"},
		{"IPv4", withAuth(5, 1, 0, 1, 127, 0, 0, 1, 1, 187), []byte{5, 2, 1, 0}, "127.0.0.1:443"},
		{"IPv6", withAuth(5, 1, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 80), []byte{5, 2, 1, 0}, "[::1]:80"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := bytes.NewReader(append(tc.wire, "pipeline"...))
			var reply bytes.Buffer
			got, err := socksConnect(struct {
				io.Reader
				io.Writer
			}{in, &reply}, socksDigests([]byte("u"), []byte("p")))
			if (err == nil) != (tc.target != "") || got != tc.target || !bytes.HasPrefix(reply.Bytes(), tc.reply) {
				t.Fatalf("target=%q err=%v response=%x", got, err, reply.Bytes())
			}
			if got != "" && (in.Len() != len("pipeline") || !bytes.Equal(reply.Bytes(), tc.reply)) {
				t.Fatal("consumed data or replied CONNECT success before remote authorization")
			}
		})
	}
}
