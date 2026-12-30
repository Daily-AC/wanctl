//go:build (darwin || linux) && !android && !slimagent

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
)

// The relay, agent, both tunnel listeners and each policy command are real
// independent binaries. Pair and pin the two ephemeral identities explicitly.
func TestL3TunnelLoopback(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("positive forwarding requires an ordinary user")
	}
	bin := buildWanctl(t)
	for _, pair := range []struct{ name, controller, agent string }{
		{"ws", "ws", "ws"}, {"http", "http", "http"},
		{"ws-to-http", "ws", "http"}, {"http-to-ws", "http", "ws"},
	} {
		t.Run(pair.name, func(t *testing.T) {
			testTunnelCarrier(t, bin, pair.controller, pair.agent)
		})
	}
}

func testTunnelCarrier(t *testing.T, bin, controllerCarrier, agentCarrier string) {
	relayAddr := allocLoopbackAddr(t)
	agentKey, controllerKey, admin := rand.Text(), rand.Text(), rand.Text()+rand.Text()
	relayEnv := buildIsolatedEnv(t.TempDir(), t.TempDir(),
		"WANCTL_TOKENS="+agentKey+":lab,"+controllerKey+":lab", "WANCTL_ADMIN_SECRET="+admin)
	env := func(dir, carrier string) []string {
		return buildIsolatedEnv(t.TempDir(), dir,
			"WANCTL_RELAY=ws://"+relayAddr, "WANCTL_TRANSPORT="+carrier, "WANCTL_PROXY=none",
			"WANCTL_LAN_DIRECT=off", "WANCTL_TELEMETRY=off")
	}
	agentEnv := append(env(t.TempDir(), agentCarrier), "WANCTL_TOKEN="+agentKey)
	controllerDir := t.TempDir()
	storedEnv := env(controllerDir, controllerCarrier)
	controllerEnv := append(slices.Clone(storedEnv), "WANCTL_TOKEN="+controllerKey)
	run := func(env []string, args ...string) string {
		t.Helper()
		out, _, code := runCLI(t, bin, env, args...)
		if code != 0 {
			t.Fatalf("%s failed with exit %d", args[0], code)
		}
		return out
	}
	// Create the identity before starting the relay readiness clock. A new
	// native image may pay a one-time OS verification cost on first launch.
	id := regexp.MustCompile(`device ID:\s+(\S+)\s+fingerprint:\s+(SHA256:\S+)`).FindStringSubmatch(run(agentEnv, "id"))
	if len(id) != 3 {
		t.Fatal("missing test identity")
	}
	target := "lab/" + id[1]
	broker := startManagedProcess(t, "relay", bin, relayEnv, "relay", "--addr", relayAddr)
	waitRelayHealthy(t, broker, relayAddr)
	agent := startManagedProcess(t, "agent", bin, agentEnv, "agent", "--name", "lab-box", "--yes", "--mode", "bypass")
	until := time.Now().Add(10 * time.Second)
	for !strings.Contains(run(controllerEnv, "peers"), "lab-box") {
		if dead, _ := agent.exited(); dead || time.Now().After(until) {
			t.Fatal("agent did not register")
		}
		time.Sleep(20 * time.Millisecond)
	}
	run(controllerEnv, "trust", "server", "--target", target, "--fingerprint", id[2])
	run(controllerEnv, "pair", target)

	var requests atomic.Int32
	payload := bytes.Repeat([]byte("loopback"), 100000)
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		data, err := io.ReadAll(io.LimitReader(r.Body, int64(len(payload)+1)))
		if err != nil || !bytes.Equal(data, payload) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(data)
	}))
	defer httpTarget.Close()
	endpoint := httpTarget.Listener.Addr().String()
	tcpTarget, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer tcpTarget.Close()
	rawTarget := tcpTarget.Addr().String()
	add := func(target string) {
		t.Helper()
		run(agentEnv, "rules", "add", "--kind", "network.connect", "--pattern", target)
	}
	password := rand.Text()
	listen := func(env []string, mode, suffix string) (*managedProc, string) {
		t.Helper()
		addr := allocLoopbackAddr(t)
		p := startManagedProcess(t, mode, bin, append(env, "WANCTL_SOCKS_PASSWORD="+password),
			"tunnel", "--target", target, mode, addr+suffix)
		deadline := time.Now().Add(12 * time.Second)
		for !strings.Contains(p.out.String(), "tunnel listening on "+addr) {
			if dead, _ := p.exited(); dead || time.Now().After(deadline) {
				t.Fatalf("listener %s unavailable: %s", mode, p.out.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
		return p, addr
	}
	fixed, local := listen(controllerEnv, "-L", ":"+endpoint)
	dynamic, socks := listen(controllerEnv, "-D", "")
	anonymous, err := net.DialTimeout("tcp4", socks, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer anonymous.Close()
	_ = anonymous.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = anonymous.Write([]byte{5, 1, 0})
	var method [2]byte
	if _, err := io.ReadFull(anonymous, method[:]); err != nil || method != [2]byte{5, 255} {
		t.Fatal("listener did not reject unauthenticated SOCKS5")
	}
	post := func(proxy bool, host string, allow bool) {
		t.Helper()
		tr := &http.Transport{DisableKeepAlives: true}
		if proxy {
			tr.Proxy = http.ProxyURL(&url.URL{Scheme: "socks5", Host: socks, User: url.UserPassword("wanctl", password)})
		}
		defer tr.CloseIdleConnections()
		hc := &http.Client{Transport: tr, Timeout: 8 * time.Second}
		resp, err := hc.Post("http://"+host+"/echo", "application/octet-stream", bytes.NewReader(payload))
		if err != nil {
			if allow {
				t.Fatalf("permitted HTTP through proxy=%v: %v", proxy, err)
			}
			return
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if !allow || err != nil || resp.StatusCode != 200 || !bytes.Equal(got, payload) {
			t.Fatalf("forward allow=%v status=%d bytes=%d err=%v", allow, resp.StatusCode, len(got), err)
		}
	}

	// An exec rule, --yes and bypass still grant no destination.
	run(agentEnv, "rules", "add", "--kind", "exec", "--pattern", "*")
	post(false, local, false)
	post(true, endpoint, false)
	if requests.Load() != 0 || !strings.Contains(fixed.out.String(), "network.connect denied") {
		t.Fatal("unapproved traffic reached target or lacked an explicit policy denial")
	}
	add(endpoint)
	post(false, local, true)
	post(true, endpoint, true)
	_, port, _ := net.SplitHostPort(endpoint)
	name := net.JoinHostPort("localhost", port)
	post(true, name, false)
	add(name)
	post(true, name, true)
	if requests.Load() != 3 {
		t.Fatalf("target received %d requests, want 3", requests.Load())
	}
	add(rawTarget)
	staticTCP, rawPort := listen(controllerEnv, "-L", ":"+rawTarget)
	// Fill the device-wide ceiling across two muxes. Both still have room
	// individually, so merely enforcing a per-mux limit would fail this test.
	localA, remoteA := openTestForward(t, tcpTarget, rawPort, "")
	held := []net.Conn{localA, remoteA}
	for range pluginhost.MaxTunnelStreams - 1 {
		l, r := openTestForward(t, tcpTarget, socks, password)
		held = append(held, l, r)
	}
	over, err := net.DialTimeout("tcp4", rawPort, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer over.Close()
	_, _ = over.Write([]byte("over limit"))
	assertTunnelDropped(t, over)
	started := time.Now()
	run(agentEnv, "rules", "rm", "3")
	assertTunnelDropped(t, held...)
	t.Logf("device rule removal closed %d endpoint pairs in %v", len(held)/2, time.Since(started))
	post(false, local, true)
	post(true, endpoint, true)
	add(rawTarget)
	localA, remoteA = openTestForward(t, tcpTarget, rawPort, "")
	localB, remoteB := openTestForward(t, tcpTarget, socks, password)
	dynamic.stop()
	assertTunnelDropped(t, localB, remoteB)
	if err := os.WriteFile(filepath.Join(controllerDir, "token"), []byte(controllerKey), 0600); err != nil {
		t.Fatal(err)
	}
	stored, storedPort := listen(storedEnv, "-L", ":"+rawTarget)
	localB, remoteB = openTestForward(t, tcpTarget, storedPort, "")
	run(storedEnv, "logout")
	assertTunnelDropped(t, localB, remoteB)
	select {
	case <-stored.done:
	case <-time.After(3 * time.Second):
		t.Fatal("credential-backed listener survived local logout")
	}
	// A crashed HTTP client cannot send a final /h/close. Its device-side
	// socket must still go away without waiting for a full idle timeout.
	crashed, crashPort := listen(controllerEnv, "-L", ":"+rawTarget)
	left, right := openTestForward(t, tcpTarget, crashPort, "")
	started = time.Now()
	if err := crashed.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	assertTunnelDroppedWithin(t, 5*time.Second, left, right)
	t.Logf("abrupt client loss closed the forwarding pair in %v", time.Since(started))
	// Exercise the actual relay-side token invalidation push. The synthetic
	// token store has no database and the matching hash is scoped to this run.
	body, _ := json.Marshal(protocol.NodeInvalidateRequest{Namespace: "lab", Reason: "token_revoked", TokenHash: relay.HashToken(controllerKey)})
	req, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+relayAddr+"/admin/nodes/invalidate", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Admin-Secret", admin)
	started = time.Now()
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("invalidation returned %d", resp.StatusCode)
	}
	assertTunnelDropped(t, localA, remoteA)
	t.Logf("relay token invalidation closed the forwarding pair in %v", time.Since(started))
	for _, p := range []*managedProc{fixed, staticTCP} {
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			t.Fatal("local listener survived relay disconnect")
		}
	}
	if strings.Contains(dynamic.out.String(), password) {
		t.Fatal("SOCKS credential entered a process log")
	}
	// A static test token is still valid for a new session after the
	// invalidation push. Crash the other endpoint while that session is idle.
	last, lastPort := listen(controllerEnv, "-L", ":"+rawTarget)
	left, right = openTestForward(t, tcpTarget, lastPort, "")
	started = time.Now()
	if err := agent.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	assertTunnelDroppedWithin(t, 5*time.Second, left, right)
	select {
	case <-last.done:
	case <-time.After(2 * time.Second):
		t.Fatal("listener survived agent loss")
	}
	t.Logf("abrupt agent loss closed the forwarding pair in %v", time.Since(started))
}

func openTestForward(t *testing.T, target *net.TCPListener, addr, password string) (net.Conn, net.Conn) {
	t.Helper()
	local, err := net.DialTimeout("tcp4", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	deadline := time.Now().Add(5 * time.Second)
	_ = local.SetDeadline(deadline)
	if password != "" {
		ip := netip.MustParseAddrPort(target.Addr().String())
		req := append([]byte{5, 1, 2, 1, 6}, "wanctl"...)
		req = append(req, byte(len(password)))
		req = append(req, password...)
		req = append(req, 5, 1, 0, 1)
		req = append(req, ip.Addr().AsSlice()...)
		req = binary.BigEndian.AppendUint16(req, ip.Port())
		_, _ = local.Write(append(req, "ping"...))
		var reply [14]byte
		if _, err := io.ReadFull(local, reply[:]); err != nil || !bytes.Equal(reply[:6], []byte{5, 2, 1, 0, 5, 0}) {
			t.Fatalf("SOCKS CONNECT failed: %v", err)
		}
	} else {
		_, _ = local.Write([]byte("ping"))
	}
	_ = target.SetDeadline(deadline)
	remote, err := target.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { remote.Close() })
	_ = remote.SetDeadline(deadline)
	var data [4]byte
	if _, err := io.ReadFull(remote, data[:]); err != nil || string(data[:]) != "ping" {
		t.Fatal("target did not receive TCP payload")
	}
	_, _ = remote.Write([]byte("pong"))
	if _, err := io.ReadFull(local, data[:]); err != nil || string(data[:]) != "pong" {
		t.Fatal("controller did not receive TCP response")
	}
	_ = remote.SetDeadline(time.Time{})
	_ = local.SetDeadline(time.Time{})
	return local, remote
}

func assertTunnelDropped(t *testing.T, conns ...net.Conn) {
	t.Helper()
	assertTunnelDroppedWithin(t, 2*time.Second, conns...)
}

func assertTunnelDroppedWithin(t *testing.T, timeout time.Duration, conns ...net.Conn) {
	t.Helper()
	until := time.Now().Add(timeout)
	for i, c := range conns {
		_ = c.SetReadDeadline(until)
		if n, err := c.Read(make([]byte, 1)); n != 0 || err == nil || os.IsTimeout(err) {
			t.Fatalf("endpoint %d still alive: n=%d err=%v", i, n, err)
		}
	}
}
