//go:build desktop_e2e && (darwin || linux) && !android && !slimagent

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/delegation"
	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/release"
	"wanctl/internal/transport"
)

// An actual release-keyed agent, two clientd profiles, the Rust shell's
// command bridge, a signed child and a Pion receiver are separate processes.
// This process owns the real relay and counts route opens without reading
// signaling. Only temporary login roots and loopback addresses are used.
func TestL3DesktopLoopback(t *testing.T) { desktopLoopback(t, false) }
func TestL3DesktopDisplay(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires VideoToolbox")
	}
	desktopLoopback(t, true)
}
func desktopLoopback(t *testing.T, display bool) {
	if !localuser.Ordinary() {
		t.Fatal("requires an ordinary login")
	}
	for _, cmd := range []string{"cargo", "python3", "ffmpeg"} {
		if _, err := exec.LookPath(cmd); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(nil)
	checkDesktop(t, err)
	trust := base64.StdEncoding.EncodeToString(pub)
	bin := filepath.Join(dir, "wanctl")
	child := filepath.Join(dir, "remote-desktop")
	viewer := filepath.Join(dir, "viewer.test")
	build := func(cwd string, args ...string) {
		t.Helper()
		c := exec.CommandContext(t.Context(), "go", args...)
		c.Dir = cwd
		c.Stderr = os.Stderr
		checkDesktop(t, c.Run())
	}
	agentBuild := []string{"build", "-trimpath", "-ldflags", "-s -w -X main.buildVersion=v1.0.0 -X wanctl/internal/release.TrustedPublicKeys=" + trust, "-o", bin}
	if display {
		// Only the OS OpenCU launcher is replaced. The production writer
		// fence must cancel and drain its pending call before human takeover.
		path := filepath.Join(dir, "overlay.json")
		overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{"internal/agent/android_opencu.go": "internal/agent/testdata/offscreen_opencu.go"}})
		checkDesktop(t, err)
		checkDesktop(t, os.WriteFile(path, overlay, 0600))
		agentBuild = append(agentBuild, "-overlay", path)
	}
	build(".", append(agentBuild, ".")...)
	fixtures := map[string]string{"synthetic": child}
	if display {
		fixtures = map[string]string{"offscreen": child, "unarmed": child + "-unarmed"}
		for name, image := range fixtures {
			flags := "-s -w"
			if name == "unarmed" {
				flags += " -X main.failMonitor=1"
			}
			build("plugins/remote-desktop", "build", "-tags=desktop_offscreen", "-trimpath", "-ldflags", flags, "-o", image, ".")
		}
	} else {
		build("plugins/remote-desktop", "build", "-trimpath", "-ldflags", "-s -w", "-o", child, ".")
	}
	build("plugins/remote-desktop", "test", "-c", "-tags=desktop_e2e", "-o", viewer, ".")
	rust := desktopBridgeBinary(t)
	for _, mode := range []string{"ws", "http"} {
		t.Run(mode, func(t *testing.T) {
			for fixture, image := range fixtures {
				t.Run(fixture, func(t *testing.T) { testDesktopPath(t, mode, bin, image, viewer, rust, trust, priv, fixture) })
			}
		})
	}
}

func checkDesktop(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func desktopBridgeBinary(t *testing.T) string {
	cmd := exec.CommandContext(t.Context(), "cargo", "test", "--locked", "--no-run", "--message-format=json", "-p", "wanctl-desktop")
	cmd.Dir = "desktop/src-tauri"
	cmd.Stderr = os.Stderr
	b, err := cmd.Output()
	checkDesktop(t, err)
	for line := range bytes.Lines(b) {
		var msg struct {
			Executable string `json:"executable"`
			Target     struct {
				Name string `json:"name"`
			} `json:"target"`
		}
		if json.Unmarshal(line, &msg) == nil && msg.Target.Name == "wanctl-desktop" && msg.Executable != "" {
			return msg.Executable
		}
	}
	t.Fatal("missing Rust desktop test binary")
	return ""
}

func installDesktop(t *testing.T, dir, child, trust string, priv ed25519.PrivateKey) string {
	image, err := os.ReadFile(child)
	checkDesktop(t, err)
	sum := sha256.Sum256(image)
	manifest := pluginhost.Manifest{Schema: 1, ID: "remote-desktop", Version: "1.0.0", HostAPI: 1, MinHost: "1.0.0",
		KeyID: release.KeyID(priv.Public().(ed25519.PublicKey)), License: "Apache-2.0", Runtime: "stdio-v1", Privilege: "user",
		Ops: []string{"view", "control"}, Requires: []string{"desktop.view", "desktop.input"},
		Artifacts: []release.Artifact{{OS: runtime.GOOS, Arch: runtime.GOARCH, Name: "remote-desktop", Size: int64(len(image)), SHA256: hex.EncodeToString(sum[:])}},
	}
	raw, err := json.Marshal(manifest)
	checkDesktop(t, err)
	sig := ed25519.Sign(priv, append([]byte("wanctl/plugin/v1\x00"), raw...))
	// Set the test installer trust root only. The separate agent uses the
	// compiled public key and receives no private material or test options.
	old := release.TrustedPublicKeys
	defer func() { release.TrustedPublicKeys = old }()
	release.TrustedPublicKeys = trust
	h := pluginhost.NewHost(pluginhost.Options{Dir: dir, HostVersion: "1.0.0"})
	_, err = h.Install(t.Context(), pluginhost.Bundle{Manifest: raw, Signature: sig, Artifact: bytes.NewReader(image)})
	checkDesktop(t, err)
	digest := sha256.Sum256(raw)
	return filepath.Join(dir, "remote-desktop-"+hex.EncodeToString(digest[:]))
}

// The PTY belongs only to the disposable agent. Consent follows its normal
// interactive path. No --yes, saved rule or remote console can answer it.
func desktopTTY(t *testing.T) (*os.File, io.Writer) {
	helper := exec.CommandContext(t.Context(), "python3", "-I", "-u", "-c", `
import os, pty, sys
master, slave = pty.openpty()
print(os.ttyname(slave))
for line in sys.stdin.buffer:
    os.write(master, line)
`)
	input, err := helper.StdinPipe()
	checkDesktop(t, err)
	output, err := helper.StdoutPipe()
	checkDesktop(t, err)
	checkDesktop(t, helper.Start())
	t.Cleanup(func() { input.Close(); _ = helper.Wait() })
	path, err := bufio.NewReader(output).ReadString('\n')
	checkDesktop(t, err)
	if !strings.HasPrefix(path, "/dev/tty") && !strings.HasPrefix(path, "/dev/pts/") {
		t.Fatal("unexpected pseudo-terminal")
	}
	tty, err := os.OpenFile(strings.TrimSpace(path), os.O_RDWR, 0)
	checkDesktop(t, err)
	t.Cleanup(func() { tty.Close() })
	return tty, input
}

type desktopDecisions struct {
	buffer             string
	keyboard           io.Writer
	allowed            atomic.Int32
	denyNext           atomic.Bool
	views, controls    atomic.Int32
	entered, cancelled atomic.Bool
}

var desktopConsent = regexp.MustCompile(`Operation: (\[SYNTHETIC\] view synthetic video[^\n]*|\[LIVE DISPLAY VIEW\] view the primary display|\[LIVE DISPLAY CONTROL - WILL MOVE MOUSE/KEYBOARD\] grant (?:human|ai) control)\nType ([A-Z2-7]{6}) to approve once, or n to deny: `)

func (w *desktopDecisions) Write(p []byte) (int, error) {
	w.buffer += string(p)
	if strings.Contains(w.buffer, "E2E OpenCU entered") {
		w.entered.Store(true)
	}
	if strings.Contains(w.buffer, "E2E OpenCU cancelled") {
		w.cancelled.Store(true)
	}
	if match := desktopConsent.FindStringSubmatch(w.buffer); len(match) == 3 {
		w.buffer = ""
		if strings.HasPrefix(match[1], "[LIVE DISPLAY VIEW]") {
			w.views.Add(1)
		}
		if strings.HasPrefix(match[1], "[LIVE DISPLAY CONTROL") {
			w.controls.Add(1)
		}
		answer := match[2]
		if w.denyNext.Swap(false) {
			answer = "n"
		} else {
			w.allowed.Add(1)
		}
		if _, err := fmt.Fprintln(w.keyboard, answer); err != nil {
			return 0, err
		}
	}
	if len(w.buffer) > 8192 {
		w.buffer = w.buffer[len(w.buffer)-4096:]
	}
	return len(p), nil
}

type desktopAccounts struct {
	owner, guest, portal, limited, scoped string
	device                                delegation.Device
	controller                            string
}

func (s desktopAccounts) Resolve(token string) (string, bool) {
	switch token {
	case s.owner:
		return "lab", true
	case s.guest:
		return "guest", true
	case s.portal:
		return "portal", true
	}
	return "", false
}
func (s desktopAccounts) ResolveAccess(token string) (delegation.Access, bool) {
	if ns, ok := s.Resolve(token); ok {
		return delegation.Access{Namespace: ns}, true
	}
	a := delegation.Access{Namespace: "lab", CredentialID: "limited", Delegated: true, GrantID: "temporary", ExpiresAt: time.Now().Add(time.Minute), Devices: []delegation.Device{s.device}}
	switch token {
	case s.limited:
		a.ControllerFingerprint = s.controller
	case s.scoped:
		a.ExecOnly = "test"
	default:
		return delegation.Access{}, false
	}
	return a, true
}
func (s desktopAccounts) ACLGrant(caller, owner, device string) (relay.Grant, bool) {
	return relay.Grant{Manage: true}, caller == "guest" && owner == "lab" && device == s.device.ID
}

func testDesktopPath(t *testing.T, mode, bin, child, viewer, rust, trust string, priv ed25519.PrivateKey, fixture string) {
	display := fixture != "synthetic"
	agentDir, controllerDir := t.TempDir(), t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", agentDir)
	t.Setenv("WANCTL_PROFILE", "default")
	t.Setenv("WANCTL_TOKEN", "")
	t.Setenv("WANCTL_TELEMETRY", "off")
	t.Setenv("WANCTL_PROXY", "none")
	t.Setenv("WANCTL_LAN_DIRECT", "off")
	agentID, err := transport.LoadOrCreateIdentity()
	checkDesktop(t, err)
	device, err := transport.LoadOrCreateDeviceID()
	checkDesktop(t, err)
	agentPins, err := transport.OpenStore("known_clients.json")
	checkDesktop(t, err)
	pluginDir := filepath.Join(agentDir, "plugins")
	generation := installDesktop(t, pluginDir, child, trust, priv)
	t.Setenv("WANCTL_CONFIG_DIR", controllerDir)
	controllerID, err := transport.LoadOrCreateIdentity()
	checkDesktop(t, err)
	accounts := desktopAccounts{owner: rand.Text(), guest: rand.Text(), portal: rand.Text(), limited: "wfd_" + rand.Text(), scoped: "wcs_" + rand.Text(),
		device: delegation.Device{Namespace: "lab", ID: device, Fingerprint: agentID.Fingerprint}, controller: controllerID.Fingerprint}
	broker := relay.New(accounts)
	broker.SetACL(accounts)
	broker.SetPortalNS("portal")
	t.Cleanup(broker.Close)
	handler := broker.Handler()
	var dials, wrongCarrier atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dial" || r.URL.Path == "/h/dial" {
			dials.Add(1)
			if (mode == "http") != (r.URL.Path == "/h/dial") {
				wrongCarrier.Add(1)
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	env := func(dir string) []string {
		return buildIsolatedEnv(dir, dir, "WANCTL_RELAY="+base, "WANCTL_TRANSPORT="+mode, "WANCTL_LAN_DIRECT=off", "WANCTL_TELEMETRY=off", "WANCTL_PROXY=none")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 160*time.Second)
	t.Cleanup(cancel)
	tty, keyboard := desktopTTY(t)
	decisions := &desktopDecisions{keyboard: keyboard}
	agent := exec.CommandContext(ctx, bin, "agent", "--name", "studio", "--yes", "--mode", "bypass")
	agent.Env = append(env(agentDir), "WANCTL_TOKEN="+accounts.owner)
	if display {
		agent.Env = append(agent.Env, "WANCTL_DESKTOP_DISPLAY=1")
	} else {
		agent.Env = append(agent.Env, "WANCTL_DESKTOP_DISPLAY=0")
	}
	agent.Stdin = tty
	agent.Stdout = decisions
	checkDesktop(t, agent.Start())
	t.Cleanup(func() {
		if agent.ProcessState == nil {
			_ = agent.Process.Kill()
			_ = agent.Wait()
		}
	})
	target := accounts.device.Target()
	pins, err := transport.OpenStore("known_servers.json")
	checkDesktop(t, err)
	checkDesktop(t, pins.Pin(target, agentID.Fingerprint, false))
	checkDesktop(t, config.SaveToken(accounts.owner))
	c := client.NewWith(controllerID, pins, base, accounts.owner, mode)
	c.SetName("test-controller")
	for until := time.Now().Add(10 * time.Second); ; {
		devices, err := c.DesktopDevices(ctx)
		if err == nil && len(devices) == 1 && devices[0].Target == target && devices[0].Name == "studio" && devices[0].Display == display && devices[0].Synthetic {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("signed desktop advertisement: error=%t count=%d synthetic=%t display=%t", err != nil, len(devices), len(devices) == 1 && devices[0].Synthetic, len(devices) == 1 && devices[0].Display)
		}
		time.Sleep(25 * time.Millisecond)
	}
	denied := func(label string, identity *transport.Identity, token string) {
		t.Helper()
		test := client.NewWith(identity, pins, base, token, mode)
		conn, err := test.DialExtension(ctx, target)
		checkDesktop(t, err)
		m, err := pluginhost.NewMux(ctx, conn, true)
		if m != nil {
			m.Close()
		}
		if !errors.Is(err, pluginhost.ErrDenied) {
			t.Fatalf("%s: unexpected extension result %v", label, err)
		}
	}
	denied("unpaired", controllerID, accounts.owner)
	trusted, _, err := c.Pair(ctx, target)
	if err != nil || !trusted {
		t.Fatal("isolated controller did not pair")
	}
	for label, token := range map[string]string{"non-owner": accounts.guest, "portal": accounts.portal, "delegated": accounts.limited, "scoped": accounts.scoped} {
		denied(label, controllerID, token)
	}
	t.Log("unpaired, non-owner, Portal, scoped and delegated mTLS opens denied")
	refused := func(request pluginhost.OpenRequest) {
		t.Helper()
		request.Plugin, request.RequestID = "remote-desktop", protocol.DesktopNewID()
		request.Deadline = time.Now().Add(5 * time.Second)
		conn, err := c.DialExtension(ctx, target)
		checkDesktop(t, err)
		mux, err := pluginhost.NewMux(ctx, conn, true)
		checkDesktop(t, err)
		_, err = mux.Open(ctx, request)
		mux.Close()
		if !errors.Is(err, pluginhost.ErrDenied) {
			t.Fatal("expected explicit rejection before any credit", err)
		}
	}
	for _, request := range []pluginhost.OpenRequest{
		{Method: "view", Resource: "display"},
		{Method: "control", Resource: "synthetic/human/7"},
		{Method: "control", Resource: "synthetic/ai/7"},
	} {
		if !display || request.Resource != "display" {
			refused(request)
		}
	}
	// The agent has already registered a valid generation. Neither that
	// hint nor a previous successful verification is authority to run it.
	for _, file := range []string{"plugin.json.sig", "remote-desktop"} {
		path := filepath.Join(generation, file)
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		checkDesktop(t, err)
		var first [1]byte
		_, err = f.ReadAt(first[:], 0)
		checkDesktop(t, err)
		_, err = f.WriteAt([]byte{first[0] ^ 1}, 0)
		checkDesktop(t, err)
		refused(pluginhost.OpenRequest{Method: "view", Resource: "synthetic"})
		_, err = f.WriteAt(first[:], 0)
		checkDesktop(t, err)
		checkDesktop(t, f.Close())
	}
	t.Log("tampered detached signature and modified desktop artifact denied before launch")
	t.Log("caller-supplied human/AI epochs rejected before approval")
	baseDials := dials.Load()
	alternate := filepath.Join(controllerDir, "profiles", "alternate")
	checkDesktop(t, os.MkdirAll(alternate, 0700))
	for _, name := range []string{"token", "cert.pem", "key.pem", "known_servers.json"} {
		data, err := os.ReadFile(filepath.Join(controllerDir, name))
		checkDesktop(t, err)
		checkDesktop(t, os.WriteFile(filepath.Join(alternate, name), data, 0600))
	}
	sockets := map[string]string{}
	for name, dir := range map[string]string{"default": controllerDir, "alternate": alternate} {
		dir, err = localuser.CanonicalDir(dir)
		checkDesktop(t, err)
		sum := sha256.Sum256([]byte(dir + "\x00" + name))
		socketDir := fmt.Sprintf("/tmp/wanctl-%d-%x", os.Geteuid(), sum[:16])
		if _, err := os.Lstat(socketDir); !os.IsNotExist(err) {
			t.Fatal("unexpected existing socket")
		}
		sockets[name] = socketDir
		t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	}
	daemon := func(name string) *managedProc {
		keyPath := filepath.Join(sockets[name], "secret")
		previous, _ := os.Lstat(keyPath)
		p := startManagedProcess(t, "clientd", bin, env(controllerDir), "--profile", name, "clientd")
		for until := time.Now().Add(10 * time.Second); ; {
			if st, err := os.Lstat(keyPath); err == nil && (previous == nil || !os.SameFile(st, previous)) {
				if _, _, code := runCLI(t, bin, env(controllerDir), "--profile", name, "clientd", "ping"); code == 0 {
					break
				}
			}
			if time.Now().After(until) {
				t.Fatal("clientd not ready")
			}
			time.Sleep(25 * time.Millisecond)
		}
		return p
	}
	primary := daemon("default")
	daemon("alternate")
	shell := exec.CommandContext(ctx, viewer, "-test.run=^TestProductionViewer$", "-test.timeout=135s", "-test.v")
	shell.Env = append(env(controllerDir), "WANCTL_E2E_DESKTOP_DIR="+controllerDir, "WANCTL_E2E_BRIDGE="+rust)
	if display {
		shell.Env = append(shell.Env, "WANCTL_E2E_DISPLAY="+fixture)
	}
	input, err := shell.StdinPipe()
	checkDesktop(t, err)
	out, err := shell.StdoutPipe()
	checkDesktop(t, err)
	shell.Stderr = os.Stderr
	checkDesktop(t, shell.Start())
	defer func() {
		input.Close()
		if shell.ProcessState == nil {
			_ = shell.Process.Kill()
			_ = shell.Wait()
		}
	}()
	scan := bufio.NewScanner(out)
	events := 0
	interrupted := make(chan bool, 1)
	for scan.Scan() {
		line := scan.Text()
		event, ok := strings.CutPrefix(line, "E2E ")
		if !ok {
			if strings.Contains(line, ".go:") || strings.HasPrefix(line, "--- ") {
				t.Log(line)
			}
			continue
		}
		events++
		t.Log(event)
		switch event {
		case "switch":
			checkDesktop(t, os.WriteFile(filepath.Join(controllerDir, "active-profile"), []byte("alternate\n"), 0600))
		case "restore":
			checkDesktop(t, os.Remove(filepath.Join(controllerDir, "active-profile")))
		case "repin":
			checkDesktop(t, pins.Pin(target, controllerID.Fingerprint, true))
		case "unpin":
			checkDesktop(t, pins.Pin(target, agentID.Fingerprint, true))
		case "unpair":
			if !agentPins.CurrentlyTrusted("", controllerID.Fingerprint) {
				t.Fatal("controller already unpaired")
			}
			checkDesktop(t, agentPins.Remove(controllerID.Fingerprint))
		case "pair":
			ok, _, err := c.Pair(ctx, target)
			if err != nil || !ok {
				t.Fatal("failed to re-pair local test controller")
			}
		case "stale-rejected":
			if dials.Load() != baseDials || decisions.allowed.Load() != 0 {
				t.Fatal("stale handle negotiated")
			}
		case "deny-next":
			decisions.denyNext.Store(true)
		case "start-opencu":
			if fixture != "offscreen" {
				t.Fatal("mock OpenCU required")
			}
			go func() {
				res, err := c.Act(ctx, target, protocol.DesktopRequest{Tool: "synthetic", Arguments: json.RawMessage("{}")})
				interrupted <- err == nil && res != nil && res.Result.Status == "unknown"
			}()
			for until := time.Now().Add(5 * time.Second); !decisions.entered.Load(); {
				if time.Now().After(until) {
					t.Fatal("mock OpenCU action did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
		case "native":
			if fixture == "offscreen" {
				select {
				case ok := <-interrupted:
					if !ok || !decisions.cancelled.Load() {
						t.Fatal("takeover failed to cancel OpenCU")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("OpenCU action survived takeover")
				}
			}
			for _, request := range []protocol.DesktopRequest{
				{Tool: "synthetic", Arguments: json.RawMessage("{}")},
				{ScreenshotID: protocol.DesktopNewID(), Actions: []protocol.DesktopAction{{Type: "wait", Millis: 1}}},
			} {
				res, err := c.Act(ctx, target, request)
				if err != nil || res == nil || res.Result.Status != "rejected" || !strings.Contains(res.Result.Error, "desktop writer unavailable") {
					t.Fatal("native action not rejected by the shared writer", err)
				}
			}
		case "quiescent", "await-reap":
			// A successful close must already have joined the child.
			// Loss and timeout explicitly return an error, never an ack.
			// Also bound cleanup after those asynchronous cancellations.
			start := time.Now()
			for {
				entries, err := os.ReadDir(pluginDir)
				checkDesktop(t, err)
				live := false
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), "run-") {
						live = true
					}
				}
				if !live {
					break
				}
				if event == "quiescent" {
					t.Fatal("ack preceded child cleanup")
				}
				if time.Since(start) > time.Second {
					t.Fatal("child not reaped after interruption")
				}
				time.Sleep(10 * time.Millisecond)
			}
		case "kill-clientd":
			checkDesktop(t, primary.cmd.Process.Kill())
			<-primary.done
		case "restart-clientd":
			primary = daemon("default")
		case "kill-agent":
			checkDesktop(t, agent.Process.Kill())
			_ = agent.Wait()
		default:
			t.Fatal("unknown test action")
		}
		_, err := fmt.Fprintln(input, "ok")
		checkDesktop(t, err)
	}
	checkDesktop(t, scan.Err())
	if err := shell.Wait(); err != nil {
		t.Fatalf("viewer acceptance failed after %d actions, approvals=%d: %v", events, decisions.allowed.Load(), err)
	}
	// One dial for each approved session, one declined request, two
	// rejected native commands and the explicit re-pair. No hidden replay.
	if display {
		approvals, extra := int32(3), int32(4)
		if fixture == "unarmed" {
			approvals, extra = 2, 0
		}
		if decisions.views.Load() != 1 || decisions.controls.Load() != approvals-1 || decisions.allowed.Load() != approvals || wrongCarrier.Load() != 0 || dials.Load() != baseDials+approvals+extra {
			t.Fatalf("wrong display decisions or replays: views %d controls %d dials %d", decisions.views.Load(), decisions.controls.Load(), dials.Load()-baseDials)
		}
		t.Logf("%s display: %d local codes, %d dials, 0 wrong carriers", fixture, approvals, dials.Load()-baseDials)
		return
	}
	const approved = 11
	if events < 12 || wrongCarrier.Load() != 0 || decisions.allowed.Load() != approved || dials.Load() != baseDials+approved+4 {
		t.Fatal("incomplete scenario, extra dial or wrong carrier")
	}
	t.Logf("verified %d explicit local approvals, %d relay dials, 0 wrong-carrier dials", decisions.allowed.Load(), dials.Load())
}
