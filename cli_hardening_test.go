package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/relay"
)

func captureStdio(t *testing.T, fn func() error) (stdout, stderr string, err error) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	outR, outW, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	errR, errW, pipeErr := os.Pipe()
	if pipeErr != nil {
		outR.Close()
		outW.Close()
		t.Fatal(pipeErr)
	}
	os.Stdout = outW
	os.Stderr = errW

	var outBuf, errBuf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&outBuf, outR)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(&errBuf, errR)
	}()

	defer func() {
		os.Stdout = origOut
		os.Stderr = origErr
		outR.Close()
		errR.Close()
	}()

	err = fn()
	outW.Close()
	errW.Close()
	wg.Wait()
	return outBuf.String(), errBuf.String(), err
}

func TestScopedToken_CreateStdoutOnlyAndStderrGuidance(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	const ownerToken = "wanctl_owner_test_token_0000000000000000000001"
	const issuedToken = "wcs_synthetic_scoped_token_0123456789abcdef01"
	t.Setenv("WANCTL_TOKEN", ownerToken)

	exp := time.Now().AddDate(0, 0, 30).UTC().Truncate(time.Second)
	var sawAuth string
	var sawBody struct {
		Device  string `json:"device"`
		Command string `json:"command"`
		Label   string `json:"label"`
		Days    int    `json:"days"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/u/scoped-tokens" {
			http.Error(w, "unexpected route", http.StatusNotFound)
			return
		}
		sawAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&sawBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": issuedToken,
			"info": relay.ScopedToken{
				ID:        12,
				Device:    sawBody.Device,
				Command:   sawBody.Command,
				Label:     sawBody.Label,
				CreatedAt: time.Now().UTC(),
				ExpiresAt: exp,
			},
		})
	}))
	defer srv.Close()
	t.Setenv("WANCTL_RELAY", srv.URL)

	stdout, stderr, err := captureStdio(t, func() error {
		return cmdScopedToken(context.Background(), []string{
			"create", "--device", "home-pc", "--command", "systemctl restart app", "--days", "30", "--label", "ci",
		})
	})
	if err != nil {
		t.Fatalf("cmdScopedToken create error = %v (stderr=%q)", err, stderr)
	}
	if sawAuth != "Bearer "+ownerToken {
		t.Fatalf("Authorization = %q, want Bearer %s", sawAuth, ownerToken)
	}
	if sawBody.Device != "home-pc" || sawBody.Command != "systemctl restart app" || sawBody.Days != 30 || sawBody.Label != "ci" {
		t.Fatalf("request body = %+v", sawBody)
	}

	// Contract (docs/scoped-token.md): stdout carries ONLY the raw token so
	// `T=$(wanctl scoped-token create ...)` captures just the token.
	if stdout != issuedToken+"\n" {
		t.Fatalf("stdout = %q, want exact raw token %q", stdout, issuedToken+"\n")
	}
	// Guidance goes to stderr and must NOT repeat the secret token.
	for _, want := range []string{"Scoped token #12", "home-pc", "systemctl restart app", "wanctl scoped-token revoke 12", "--oneshot"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, issuedToken) {
		t.Fatalf("stderr leaked raw scoped token:\n%s", stderr)
	}
}

func TestScopedToken_ListRendersActiveRevokedExpired(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TOKEN", "wanctl_owner_test_token_0000000000000000000002")

	now := time.Now().UTC()
	futureExp := now.AddDate(0, 0, 15)
	pastExp := now.AddDate(0, 0, -2)
	revokedAt := now.Add(-time.Hour)

	tokens := []relay.ScopedToken{
		{ID: 1, Device: "box-a", Command: "echo active", Label: "deploy", ExpiresAt: futureExp},
		{ID: 2, Device: "box-b", Command: "echo revoked", ExpiresAt: futureExp, RevokedAt: &revokedAt},
		{ID: 3, Device: "box-c", Command: "echo expired", Label: "old", ExpiresAt: pastExp},
	}

	empty := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/u/scoped-tokens" {
			http.Error(w, "unexpected route", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if empty {
			_ = json.NewEncoder(w).Encode(map[string]any{"tokens": []relay.ScopedToken{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": tokens})
	}))
	defer srv.Close()
	t.Setenv("WANCTL_RELAY", srv.URL)

	stdout, _, err := captureStdio(t, func() error {
		return cmdScopedToken(context.Background(), []string{"list"})
	})
	if err != nil {
		t.Fatalf("cmdScopedToken list error = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 rendered token lines, got %d:\n%s", len(lines), stdout)
	}
	wantDate := "valid until " + futureExp.Local().Format("2006-01-02")
	if !strings.Contains(lines[0], "#1") || !strings.Contains(lines[0], wantDate) || !strings.Contains(lines[0], "[deploy]") {
		t.Errorf("active line = %q, want #1, %q, [deploy]", lines[0], wantDate)
	}
	if !strings.Contains(lines[1], "#2") || !strings.Contains(lines[1], "revoked") {
		t.Errorf("revoked line = %q, want #2 and revoked", lines[1])
	}
	if !strings.Contains(lines[2], "#3") || !strings.Contains(lines[2], "expired") || !strings.Contains(lines[2], "[old]") {
		t.Errorf("expired line = %q, want #3, expired, [old]", lines[2])
	}

	empty = true
	stdout, _, err = captureStdio(t, func() error {
		return cmdScopedToken(context.Background(), []string{"list"})
	})
	if err != nil || strings.TrimSpace(stdout) != "(no scoped tokens)" {
		t.Fatalf("empty list = %q, err=%v; want (no scoped tokens)", stdout, err)
	}
}

func TestScopedToken_RevokeSuccessAndFriendly404(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TOKEN", "wanctl_owner_test_token_0000000000000000000003")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/u/scoped-tokens/revoke" {
			http.Error(w, "unexpected route", http.StatusNotFound)
			return
		}
		var body struct {
			ID int `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if body.ID == 42 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not-found"))
	}))
	defer srv.Close()
	t.Setenv("WANCTL_RELAY", srv.URL)

	stdout, _, err := captureStdio(t, func() error {
		return cmdScopedToken(context.Background(), []string{"revoke", "42"})
	})
	if err != nil {
		t.Fatalf("revoke 42 error = %v", err)
	}
	if !strings.Contains(stdout, "Revoked scoped token #42") {
		t.Fatalf("revoke 42 stdout = %q", stdout)
	}

	_, _, err = captureStdio(t, func() error {
		return cmdScopedToken(context.Background(), []string{"revoke", "99"})
	})
	if err == nil {
		t.Fatal("revoke 99 succeeded, want friendly 404 error")
	}
	if !strings.Contains(err.Error(), "no live scoped token #99 of yours") {
		t.Fatalf("revoke 99 error = %q, want friendly not-found message", err.Error())
	}

	// Usage validation errors.
	for _, badArgs := range [][]string{
		{"revoke"},
		{"revoke", "0"},
		{"revoke", "not-a-number"},
		{"create", "--device", "box"},
		{"list", "extra"},
		{"bogus"},
	} {
		if err := cmdScopedToken(context.Background(), badArgs); err == nil {
			t.Errorf("cmdScopedToken(%v) succeeded, want error", badArgs)
		}
	}
}

func TestLogout_StopsRunningAgentAndClearsStoredToken(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	if err := config.SaveToken("wanctl_logout_stored_token_000000000000000001"); err != nil {
		t.Fatal(err)
	}
	if config.StoredToken() == "" {
		t.Fatal("token was not saved before logout")
	}

	lock, err := config.AcquireAgentLock()
	if err != nil {
		t.Fatalf("AcquireAgentLock: %v", err)
	}
	defer func() {
		if lock != nil {
			_ = lock.Close()
		}
	}()
	const fakeAgentPID = 54321
	if err := config.WritePID(fakeAgentPID); err != nil {
		t.Fatal(err)
	}

	origTerminate := terminateAgent
	origTimeout := agentStopTimeout
	origPoll := agentStopPoll
	t.Cleanup(func() {
		terminateAgent = origTerminate
		agentStopTimeout = origTimeout
		agentStopPoll = origPoll
	})
	agentStopTimeout = time.Second
	agentStopPoll = 10 * time.Millisecond

	var signalledPID int
	terminateAgent = func(pid int) error {
		signalledPID = pid
		// Simulate the real agent shutting down cleanly and releasing its lock.
		if lock != nil {
			_ = lock.Close()
			lock = nil
		}
		return nil
	}

	stdout, _, err := captureStdio(t, cmdLogout)
	if err != nil {
		t.Fatalf("cmdLogout error = %v", err)
	}
	if signalledPID != fakeAgentPID {
		t.Fatalf("cmdLogout signalled pid %d, want %d", signalledPID, fakeAgentPID)
	}
	if _, running := config.AgentRunning(); running {
		t.Fatal("agent lock still held after cmdLogout")
	}
	if pid := config.ReadPID(); pid != 0 {
		t.Fatalf("agent.pid still present after cmdLogout: %d", pid)
	}
	if tok := config.StoredToken(); tok != "" {
		t.Fatalf("stored token survived cmdLogout: %q", tok)
	}
	if !strings.Contains(stdout, "已登出") {
		t.Fatalf("cmdLogout stdout = %q", stdout)
	}

	// Second logout with no running agent and no token must remain a clean no-op.
	if _, _, err := captureStdio(t, cmdLogout); err != nil {
		t.Fatalf("idempotent second cmdLogout error = %v", err)
	}
}

func TestIsShellExit_EmptyAndWhitespaceMustNotPanic(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"empty", "", false},
		{"spaces", "   ", false},
		{"tabs_and_newlines", "\t\n  \r", false},
		{"exit", "exit", true},
		{"exit_with_code", "exit 0", true},
		{"logout", "logout", true},
		{"padded_exit", "  exit  ", true},
		{"too_many_words", "exit 0 extra", false},
		{"echo_exit", "echo exit", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("isShellExit(%q) panicked: %v", tc.in, r)
				}
			}()
			if got := isShellExit(tc.in); got != tc.want {
				t.Errorf("isShellExit(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestSystemdArgs_NewlineInjectionAndPercentSpecifierSafety verifies that
// arguments rendered into a systemd ExecStart= unit line cannot break out onto
// a new directive line (newline/CR injection) and cannot trigger unintended
// systemd specifier expansion (%h, %u, %n, %20 -> must be escaped as %%).
func TestSystemdArgs_NewlineInjectionAndPercentSpecifierSafety(t *testing.T) {
	t.Run("newline_injection_blocked_in_systemdArgs", func(t *testing.T) {
		for _, bad := range []string{
			"lab\nExecStartPost=/bin/sh -c id",
			"lab\r\nUser=root",
			"https://relay.example.org\nExecStartPre=/tmp/pwn",
		} {
			got := systemdArgs([]string{"--name", bad})
			if strings.ContainsAny(got, "\r\n") {
				t.Errorf("systemdArgs(%q) emitted raw newline/CR into ExecStart line: %q", bad, got)
			}
		}
	})

	t.Run("percent_specifiers_escaped_in_systemdArgs", func(t *testing.T) {
		got := systemdArgs([]string{"--name", "box%h%u", "--relay", "https://relay.example.org/p%20q"})
		// In systemd unit syntax, literal '%' must be doubled to '%%' so
		// specifiers like %h / %u / %2 are not expanded by systemd.
		if !strings.Contains(got, "box%%h%%u") {
			t.Errorf("systemdArgs did not escape %% specifiers in --name: got %q, want box%%%%h%%%%u", got)
		}
		if !strings.Contains(got, "p%%20q") {
			t.Errorf("systemdArgs did not escape %% in --relay: got %q, want p%%%%20q", got)
		}
		stripped := strings.ReplaceAll(got, "%%", "")
		if strings.Contains(stripped, "%") {
			t.Errorf("systemdArgs left unescaped %% in %q", got)
		}
	})

	t.Run("serviceAgentArgs_rejects_newline_and_cr", func(t *testing.T) {
		cases := []struct {
			desc  string
			name  string
			relay string
		}{
			{"lf_in_name", "box\nExecStartPost=/tmp/evil", "https://relay.example.org"},
			{"cr_in_name", "box\rUser=root", "https://relay.example.org"},
			{"lf_in_relay", "box", "https://relay.example.org\nExecStartPost=/tmp/evil"},
			{"cr_in_relay", "box", "https://relay.example.org\rUser=root"},
		}
		for _, tc := range cases {
			t.Run(tc.desc, func(t *testing.T) {
				if extra, err := serviceAgentArgs(tc.name, "", "", tc.relay, "http"); err == nil {
					t.Errorf("serviceAgentArgs(name=%q, relay=%q) accepted control/newline chars and returned %v; want error", tc.name, tc.relay, extra)
				}
			})
		}
	})
}
