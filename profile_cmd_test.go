package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"wanctl/internal/apppaths"
	"wanctl/internal/config"
	"wanctl/internal/policy"
	"wanctl/internal/relayhttp"
	"wanctl/internal/transport"
)

func TestExtractProfileFlag(t *testing.T) {
	cases := []struct {
		name         string
		args         []string
		wantProfile  string
		wantExplicit bool
		wantRest     []string
		wantErr      bool
	}{
		{
			name:         "before subcommand space",
			args:         []string{"--profile", "work", "status"},
			wantProfile:  "work",
			wantExplicit: true,
			wantRest:     []string{"status"},
		},
		{
			name:         "before subcommand equals",
			args:         []string{"--profile=work", "peers"},
			wantProfile:  "work",
			wantExplicit: true,
			wantRest:     []string{"peers"},
		},
		{
			name:         "single dash after subcommand",
			args:         []string{"status", "-profile", "work"},
			wantProfile:  "work",
			wantExplicit: true,
			wantRest:     []string{"status"},
		},
		{
			name:         "exec preserves remote --profile after --",
			args:         []string{"exec", "box", "--", "ls", "--profile", "foo"},
			wantProfile:  "",
			wantExplicit: false,
			wantRest:     []string{"exec", "box", "--", "ls", "--profile", "foo"},
		},
		{
			name:         "exec preserves remote --profile after positional",
			args:         []string{"exec", "box", "ls", "--profile", "foo"},
			wantProfile:  "",
			wantExplicit: false,
			wantRest:     []string{"exec", "box", "ls", "--profile", "foo"},
		},
		{
			name:         "exec preserves quoted command string",
			args:         []string{"--profile", "work", "exec", "box", "cmd --profile foo"},
			wantProfile:  "work",
			wantExplicit: true,
			wantRest:     []string{"exec", "box", "cmd --profile foo"},
		},
		{
			name:         "exec consumes --profile before positional and preserves remote after --",
			args:         []string{"exec", "--target", "box", "--oneshot", "--profile", "work", "--", "ls", "--profile", "foo"},
			wantProfile:  "work",
			wantExplicit: true,
			wantRest:     []string{"exec", "--target", "box", "--oneshot", "--", "ls", "--profile", "foo"},
		},
		{
			name:         "non-exec stops at --",
			args:         []string{"read", "/etc/hosts", "--profile", "work", "--", "--profile", "ignored"},
			wantProfile:  "work",
			wantExplicit: true,
			wantRest:     []string{"read", "/etc/hosts", "--", "--profile", "ignored"},
		},
		{
			name:    "missing value at end",
			args:    []string{"--profile"},
			wantErr: true,
		},
		{
			name:    "missing value before --",
			args:    []string{"--profile", "--", "status"},
			wantErr: true,
		},
		{
			name:    "empty value after equals",
			args:    []string{"--profile=", "status"},
			wantErr: true,
		},
		{
			name:    "invalid profile name",
			args:    []string{"--profile", "../escape", "status"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prof, explicit, rest, err := extractProfileFlag(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("extractProfileFlag(%v) err = %v, wantErr %v", tc.args, err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if prof != tc.wantProfile || explicit != tc.wantExplicit || !slices.Equal(rest, tc.wantRest) {
				t.Fatalf("extractProfileFlag(%v) = (%q, %v, %v), want (%q, %v, %v)",
					tc.args, prof, explicit, rest, tc.wantProfile, tc.wantExplicit, tc.wantRest)
			}
		})
	}
}

func TestProfileCommandLifecycleAndStrictIsolation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)
	t.Setenv(apppaths.EnvProfile, "")
	t.Cleanup(func() { _ = apppaths.SetActiveProfile("") })
	_ = apppaths.SetActiveProfile("")

	// Create two profiles (`create` and `add` alias).
	if _, _, err := captureStdio(t, func() error {
		return cmdProfile([]string{"create", "work", "--relay", "https://work-relay.example", "--portal", "https://work-portal.example", "--transport", "ws"})
	}); err != nil {
		t.Fatalf("profile create work: %v", err)
	}
	if _, _, err := captureStdio(t, func() error {
		return cmdProfile([]string{"add", "staging", "--relay", "https://staging-relay.example", "--use"})
	}); err != nil {
		t.Fatalf("profile add staging: %v", err)
	}

	// Verify active profile switched to staging via --use.
	active, _, err := apppaths.ActiveProfile()
	if err != nil || active != "staging" {
		t.Fatalf("active profile = (%q, %v), want staging", active, err)
	}

	// Store distinct identity, known_servers, policy rules, and token per profile.
	if err := config.SaveToken("tok-staging-secret"); err != nil {
		t.Fatal(err)
	}
	stagingID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	stagingKnown, err := transport.OpenStore("known_servers.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := stagingKnown.Pin("staging/box", mainTestFP(7), false); err != nil {
		t.Fatal(err)
	}
	stagingPolicy, err := policy.Open("rules.json", policy.ModeNormal)
	if err != nil {
		t.Fatal(err)
	}
	if err := stagingPolicy.Add(policy.Rule{Kind: policy.KindExec, Pattern: "echo *", Scope: policy.ScopeGlobal}); err != nil {
		t.Fatal(err)
	}

	// Switch to work.
	if _, _, err := captureStdio(t, func() error {
		return cmdProfile([]string{"use", "work"})
	}); err != nil {
		t.Fatalf("profile use work: %v", err)
	}
	if got := config.StoredToken(); got != "" {
		t.Fatalf("work profile leaked staging token %q", got)
	}
	workID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if workID.Fingerprint == stagingID.Fingerprint {
		t.Fatalf("work and staging shared identical fingerprint %s", workID.Fingerprint)
	}
	workKnown, err := transport.OpenStore("known_servers.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := workKnown.GetByName("staging/box"); ok {
		t.Fatal("work known_servers leaked staging/box")
	}
	workPolicy, err := policy.Open("rules.json", policy.ModeNormal)
	if err != nil {
		t.Fatal(err)
	}
	if len(workPolicy.List()) != 0 {
		t.Fatalf("work rules leaked staging rules: %+v", workPolicy.List())
	}

	// profile show --json must never include raw token.
	if err := config.SaveToken("tok-work-super-secret"); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := captureStdio(t, func() error {
		return cmdProfile([]string{"show", "--json"})
	})
	if err != nil {
		t.Fatalf("profile show --json: %v", err)
	}
	if strings.Contains(stdout, "tok-work-super-secret") {
		t.Fatalf("profile show --json leaked raw token:\n%s", stdout)
	}
	var shown config.ProfileInfo
	if err := json.Unmarshal([]byte(stdout), &shown); err != nil {
		t.Fatalf("unmarshal profile show --json: %v", err)
	}
	if shown.Name != "work" || !shown.LoggedIn || shown.Relay != "https://work-relay.example" {
		t.Fatalf("unexpected profile show json: %+v", shown)
	}

	// profile list marks active profile.
	listOut, _, err := captureStdio(t, func() error {
		return cmdProfile([]string{"list"})
	})
	if err != nil {
		t.Fatalf("profile list: %v", err)
	}
	if !strings.Contains(listOut, "* work") || !strings.Contains(listOut, "staging") || !strings.Contains(listOut, "default") {
		t.Fatalf("profile list output missing expected profiles:\n%s", listOut)
	}

	// Cannot remove default or missing profile.
	if err := cmdProfile([]string{"remove", "default"}); err == nil {
		t.Fatal("profile remove default succeeded")
	}
	if err := cmdProfile([]string{"remove", "missing"}); err == nil {
		t.Fatal("profile remove missing succeeded")
	}

	// Cannot remove a profile while its agent lock is held.
	lock, err := config.AcquireAgentLock()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdProfile([]string{"remove", "work"}); err == nil || !strings.Contains(err.Error(), "running agent") {
		_ = lock.Close()
		t.Fatalf("profile remove work while agent running = %v", err)
	}
	_ = lock.Close()

	// Removing staging succeeds and leaves work intact.
	if _, _, err := captureStdio(t, func() error {
		return cmdProfile([]string{"remove", "staging"})
	}); err != nil {
		t.Fatalf("profile remove staging: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "profiles", "staging")); !os.IsNotExist(err) {
		t.Fatalf("staging dir still present: %v", err)
	}
}

func TestPeersAndStatusAllProfiles(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)
	t.Setenv(apppaths.EnvProfile, "")
	t.Setenv("WANCTL_TOKEN", "")
	t.Setenv("WANCTL_RELAY", "")
	t.Cleanup(func() { _ = apppaths.SetActiveProfile("") })
	_ = apppaths.SetActiveProfile("")

	defSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-def" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"namespace": "personal-ns",
			"devices":   []string{"home-mac"},
			"aliases":   map[string]string{"home-mac": "Home Mac"},
		})
	}))
	defer defSrv.Close()

	workSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-work" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"namespace": "corp-ns",
			"devices":   []string{"prod-gpu"},
			"aliases":   map[string]string{"prod-gpu": "Prod GPU"},
			"shared": []map[string]any{
				{"owner": "ops", "device": "db-01", "label": "DB", "target": "ops/db-01", "online": true},
			},
		})
	}))
	defer workSrv.Close()

	if err := config.SaveSetting("relay", defSrv.URL); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveToken("tok-def"); err != nil {
		t.Fatal(err)
	}
	if _, err := config.CreateProfile("work", workSrv.URL, "", "http"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "profiles", "work", "token"), []byte("tok-work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.CreateProfile("empty", "https://empty-relay.example", "", ""); err != nil {
		t.Fatal(err)
	}

	peersOut, _, err := captureStdio(t, func() error {
		return cmdPeers(context.Background(), []string{"--all-profiles"})
	})
	if err != nil {
		t.Fatalf("cmdPeers --all-profiles: %v", err)
	}
	for _, want := range []string{
		"[profile: default]",
		"home-mac  (Home Mac)",
		"[profile: empty]",
		"(not logged in)",
		"[profile: work]",
		"prod-gpu  (Prod GPU)",
		"ops/db-01  (DB)",
	} {
		if !strings.Contains(peersOut, want) {
			t.Errorf("peers --all-profiles missing %q:\n%s", want, peersOut)
		}
	}

	statusOut, _, err := captureStdio(t, func() error {
		return cmdStatus(context.Background(), []string{"--all-profiles"})
	})
	if err != nil {
		t.Fatalf("cmdStatus --all-profiles: %v", err)
	}
	for _, want := range []string{"[profile: default] (active)", "[profile: empty]", "[profile: work]", defSrv.URL, workSrv.URL} {
		if !strings.Contains(statusOut, want) {
			t.Errorf("status --all-profiles missing %q:\n%s", want, statusOut)
		}
	}

	// Reject incompatible flag combinations.
	if err := cmdStatus(context.Background(), []string{"--all-profiles", "--target", "box"}); err == nil {
		t.Fatal("status --all-profiles --target succeeded, want error")
	}
	_ = apppaths.SetActiveProfile("work")
	if err := cmdPeers(context.Background(), []string{"--all-profiles"}); err == nil {
		t.Fatal("peers --all-profiles with explicit --profile succeeded, want error")
	}
	if err := cmdStatus(context.Background(), []string{"--all-profiles"}); err == nil {
		t.Fatal("status --all-profiles with explicit --profile succeeded, want error")
	}
}

func TestAgentStartCommandForwardsNonDefaultProfile(t *testing.T) {
	t.Setenv(apppaths.EnvProfile, "work")
	defCmd := agentStartCommand("/usr/local/bin/wanctl", apppaths.DefaultProfile)
	if !slices.Equal(defCmd.Args[1:], []string{"agent", "--profile", "default"}) {
		t.Fatalf("default profile agentStartCommand args = %v", defCmd.Args[1:])
	}
	defEnvCount := 0
	for _, kv := range defCmd.Env {
		if strings.HasPrefix(kv, apppaths.EnvProfile+"=") {
			defEnvCount++
			if kv != apppaths.EnvProfile+"=default" {
				t.Fatalf("unexpected %s in default env: %q", apppaths.EnvProfile, kv)
			}
		}
	}
	if defEnvCount != 1 {
		t.Fatalf("expected exactly 1 %s entry in default env, got %d", apppaths.EnvProfile, defEnvCount)
	}

	t.Setenv(apppaths.EnvProfile, "stale-env")
	workCmd := agentStartCommand("/usr/local/bin/wanctl", "work")
	if !slices.Equal(workCmd.Args[1:], []string{"agent", "--profile", "work"}) {
		t.Fatalf("work profile agentStartCommand args = %v", workCmd.Args[1:])
	}
	foundProfileEnv := 0
	for _, kv := range workCmd.Env {
		if strings.HasPrefix(kv, apppaths.EnvProfile+"=") {
			foundProfileEnv++
			if kv != apppaths.EnvProfile+"=work" {
				t.Fatalf("unexpected %s in env: %q", apppaths.EnvProfile, kv)
			}
		}
	}
	if foundProfileEnv != 1 {
		t.Fatalf("expected exactly 1 %s entry in env, got %d", apppaths.EnvProfile, foundProfileEnv)
	}
}

func TestServiceInstallPinsProfileAcrossPlatforms(t *testing.T) {
	extra, err := serviceAgentArgs("box", "", "", "https://relay.example.org", "http")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("systemd", func(t *testing.T) {
		body, err := systemdUnitBodyWithProfile("/usr/local/bin/wanctl", extra, "", "work")
		if err != nil {
			t.Fatalf("systemdUnitBodyWithProfile: %v", err)
		}
		if !strings.Contains(body, "--profile work") {
			t.Fatalf("systemd unit missing --profile work:\n%s", body)
		}
		if !strings.Contains(body, `Environment="WANCTL_PROFILE=work"`) {
			t.Fatalf("systemd unit missing WANCTL_PROFILE=work:\n%s", body)
		}
	})

	t.Run("launchd", func(t *testing.T) {
		plist, err := macPlistBodyWithProfile("/usr/local/bin/wanctl", extra, "/tmp/work/agent.log", "http://127.0.0.1:7890", "work")
		if err != nil {
			t.Fatalf("macPlistBodyWithProfile: %v", err)
		}
		for _, want := range []string{
			"<string>--profile</string>",
			"<string>work</string>",
			"<key>WANCTL_PROXY</key>",
			"<key>WANCTL_PROFILE</key>",
		} {
			if !strings.Contains(plist, want) {
				t.Fatalf("launchd plist missing %q:\n%s", want, plist)
			}
		}
		var doc any
		if err := xml.NewDecoder(strings.NewReader(plist)).Decode(&doc); err != nil {
			t.Fatalf("launchd plist XML invalid: %v\n%s", err, plist)
		}
	})

	t.Run("windows_task", func(t *testing.T) {
		doc, err := winTaskXMLWithProfile(`LAB\alice`, `C:\Windows\System32\conhost.exe`, `C:\wanctl\wanctl.exe`, extra, "work")
		if err != nil {
			t.Fatalf("winTaskXMLWithProfile: %v", err)
		}
		dec := xml.NewDecoder(strings.NewReader(doc))
		dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
		var parsed struct {
			Arguments string `xml:"Actions>Exec>Arguments"`
		}
		if err := dec.Decode(&parsed); err != nil {
			t.Fatalf("winTaskXML decode: %v", err)
		}
		if !strings.Contains(parsed.Arguments, `"--profile" "work"`) {
			t.Fatalf("windows task arguments missing --profile work: %q", parsed.Arguments)
		}
	})

	t.Run("rejects_invalid_profile", func(t *testing.T) {
		if _, err := serviceAgentArgsWithProfile(extra, "../bad"); err == nil {
			t.Fatal("accepted invalid profile")
		}
	})
}

func TestPeersAllProfilesIsolatesPerProfileProxy(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)
	t.Setenv(apppaths.EnvProfile, "")
	t.Setenv("WANCTL_TOKEN", "")
	t.Setenv("WANCTL_RELAY", "")
	t.Setenv("WANCTL_PROXY", "")
	t.Cleanup(func() {
		_ = apppaths.SetActiveProfile("")
		relayhttp.SetDefaultProxyFunc(nil)
	})
	_ = apppaths.SetActiveProfile("")

	// Obtain a guaranteed-closed port for default profile's dead proxy.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadProxyAddr := ln.Addr().String()
	_ = ln.Close()

	p1Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-p1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"namespace": "p1-ns",
			"devices":   []string{"p1-box"},
		})
	}))
	defer p1Srv.Close()

	defSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"namespace": "def-ns",
			"devices":   []string{"def-box"},
		})
	}))
	defer defSrv.Close()

	if err := config.SaveSetting("relay", defSrv.URL); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSetting("proxy", "http://"+deadProxyAddr); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveToken("tok-def"); err != nil {
		t.Fatal(err)
	}
	// Simulate active profile's proxy wired into relayhttp.Shared().
	relayhttp.SetDefaultProxyFunc(config.ProxyFunc())

	if _, err := config.CreateProfile("p1", p1Srv.URL, "", "http"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "profiles", "p1", "token"), []byte("tok-p1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "profiles", "p1", "proxy"), []byte("none\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out, _, err := captureStdio(t, func() error {
		return cmdPeers(context.Background(), []string{"--all-profiles"})
	})
	if err != nil {
		t.Fatalf("cmdPeers --all-profiles: %v", err)
	}
	if !strings.Contains(out, "[profile: default]\n  error:") {
		t.Fatalf("expected default profile to fail via dead proxy, got:\n%s", out)
	}
	if !strings.Contains(out, "[profile: p1]\n  p1-box") {
		t.Fatalf("expected p1 (proxy=none) to succeed independently of default's dead proxy, got:\n%s", out)
	}
}

func TestUpdateAndSuccessorPreserveProfileContext(t *testing.T) {
	t.Setenv(apppaths.EnvProfile, "stale")
	cmd := managedRestartCommand("/usr/local/bin/wanctl", 4321, "work")
	if !slices.Equal(cmd.Args[1:], []string{"__restart-managed", "--profile", "work", "4321"}) {
		t.Fatalf("managedRestartCommand args = %v", cmd.Args[1:])
	}
	foundEnv := false
	for _, kv := range cmd.Env {
		if kv == apppaths.EnvProfile+"=work" {
			foundEnv = true
		}
	}
	if !foundEnv {
		t.Fatalf("managedRestartCommand env missing %s=work: %v", apppaths.EnvProfile, cmd.Env)
	}

	for _, tc := range []struct {
		name   string
		osArgs []string
		want   []string
	}{
		{
			name:   "profile before agent with space",
			osArgs: []string{"wanctl", "--profile", "work", "agent", "--relay", "https://r.example"},
			want:   []string{"--profile", "work", "--relay", "https://r.example"},
		},
		{
			name:   "profile before agent with equals",
			osArgs: []string{"wanctl", "--profile=work", "agent", "--managed"},
			want:   []string{"--profile=work", "--managed"},
		},
		{
			name:   "profile named agent",
			osArgs: []string{"wanctl", "--profile", "agent", "agent", "--relay", "https://r.example"},
			want:   []string{"--profile", "agent", "--relay", "https://r.example"},
		},
		{
			name:   "profile after agent",
			osArgs: []string{"wanctl", "agent", "--profile", "work", "--relay", "https://r.example"},
			want:   []string{"--profile", "work", "--relay", "https://r.example"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := successorArgs(tc.osArgs); !slices.Equal(got, tc.want) {
				t.Fatalf("successorArgs(%q) = %q, want %q", tc.osArgs, got, tc.want)
			}
		})
	}
}

func TestProfileCLISubprocessEndToEnd(t *testing.T) {
	t.Parallel()
	bin := buildWanctl(t)
	base := filepath.Join(t.TempDir(), "cfg")

	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "WANCTL_CONFIG_DIR="+base, "WANCTL_RELAY=", "WANCTL_PORTAL=", "WANCTL_TOKEN=", "WANCTL_PROFILE=")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := run("profile", "create", "p1", "--relay", "https://r1.example", "--portal", "https://p1.example"); err != nil {
		t.Fatalf("profile create p1: %v\n%s", err, out)
	}
	if out, err := run("profile", "create", "p2", "--relay", "https://r2.example", "--portal", "https://p2.example"); err != nil {
		t.Fatalf("profile create p2: %v\n%s", err, out)
	}
	// Bare wanctl with --profile p1 prints p1's relay in Defaults without touching default.
	out, err := run("--profile", "p1")
	if err != nil {
		t.Fatalf("wanctl --profile p1: %v\n%s", err, out)
	}
	if !strings.Contains(out, "https://r1.example") || !strings.Contains(out, "本机 [p1]:") {
		t.Fatalf("wanctl --profile p1 output unexpected:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(base, "relay")); !os.IsNotExist(err) {
		t.Fatalf("default relay created unexpectedly: %v", err)
	}

	// peers --all-profiles succeeds even when default has no relay configured.
	if err := os.WriteFile(filepath.Join(base, "profiles", "p1", "token"), []byte("tok1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Querying an unlogged-in + unreachable p1 prints grouped output for all profiles.
	if out, err := run("peers", "--all-profiles"); err != nil {
		t.Fatalf("wanctl peers --all-profiles: %v\n%s", err, out)
	} else if !strings.Contains(out, "[profile: default]") || !strings.Contains(out, "[profile: p1]") || !strings.Contains(out, "[profile: p2]") {
		t.Fatalf("peers --all-profiles missing profile headers:\n%s", out)
	}
}
