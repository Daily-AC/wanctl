//go:build !slimagent

package main

import (
	"log"
	"strings"
	"testing"
)

func TestRelayMCPSeedValidation(t *testing.T) {
	prevOut := log.Writer()
	prevFlags := log.Flags()
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	setRelayEnv := func(t *testing.T, seed string) {
		t.Helper()
		t.Setenv("WANCTL_ADMIN_SECRET", "")
		t.Setenv("DATABASE_URL", "")
		t.Setenv("WANCTL_TOKENS", "test-token:alice")
		t.Setenv("WANCTL_UPSTREAM_RELAY", "")
		t.Setenv("WANCTL_PORTAL_NS", "")
		t.Setenv("WANCTL_PUBLIC_ORIGIN", "")
		t.Setenv("WANCTL_PORTAL", "")
		t.Setenv("WANCTL_WEBFETCH_SEED", "")
		t.Setenv("WANCTL_MCP_SEED", seed)
	}

	// Pass an invalid TCP port (>65535) so a valid seed fails synchronously at
	// ListenAndServe instead of binding a socket or blocking.
	relayArgs := []string{"-addr", "127.0.0.1:99999"}

	t.Run("rejects short hex seed", func(t *testing.T) {
		setRelayEnv(t, "deadbeef")
		err := cmdRelay(relayArgs)
		if err == nil {
			t.Fatal("cmdRelay succeeded with 4-byte WANCTL_MCP_SEED, want error")
		}
		msg := err.Error()
		for _, want := range []string{"WANCTL_MCP_SEED", "32 bytes", "64 hex", "got 4 bytes"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error %q does not contain %q", msg, want)
			}
		}
		if strings.Contains(msg, "invalid port") {
			t.Fatalf("cmdRelay reached ListenAndServe instead of failing fast: %v", err)
		}
	})

	t.Run("rejects boundary 31-byte hex seed", func(t *testing.T) {
		seed := strings.Repeat("ab", 31)
		if len(seed) != 62 {
			t.Fatalf("seed hex length = %d, want 62", len(seed))
		}
		setRelayEnv(t, seed)
		err := cmdRelay(relayArgs)
		if err == nil {
			t.Fatal("cmdRelay succeeded with 31-byte WANCTL_MCP_SEED, want error")
		}
		msg := err.Error()
		for _, want := range []string{"WANCTL_MCP_SEED", "32 bytes", "64 hex", "got 31 bytes"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error %q does not contain %q", msg, want)
			}
		}
		if strings.Contains(msg, "invalid port") {
			t.Fatalf("cmdRelay reached ListenAndServe instead of failing fast: %v", err)
		}
	})

	t.Run("rejects invalid non-hex seed", func(t *testing.T) {
		for _, bad := range []struct {
			name string
			seed string
		}{
			{name: "non-hex characters", seed: strings.Repeat("zz", 32)},
			{name: "odd-length hex", seed: strings.Repeat("a", 65)},
		} {
			t.Run(bad.name, func(t *testing.T) {
				setRelayEnv(t, bad.seed)
				err := cmdRelay(relayArgs)
				if err == nil {
					t.Fatalf("cmdRelay succeeded with invalid seed %q, want error", bad.seed)
				}
				msg := err.Error()
				for _, want := range []string{"WANCTL_MCP_SEED", "hex-encoded"} {
					if !strings.Contains(msg, want) {
						t.Errorf("error %q does not contain %q", msg, want)
					}
				}
				if strings.Contains(msg, "invalid port") {
					t.Fatalf("cmdRelay reached ListenAndServe instead of failing fast: %v", err)
				}
			})
		}
	})

	t.Run("accepts valid 32-byte hex seed", func(t *testing.T) {
		for _, good := range []struct {
			name string
			seed string
		}{
			{name: "32 bytes lowercase", seed: strings.Repeat("ab", 32)},
			{name: "32 bytes uppercase", seed: strings.Repeat("CD", 32)},
			{name: "33 bytes", seed: strings.Repeat("ef", 33)},
		} {
			t.Run(good.name, func(t *testing.T) {
				setRelayEnv(t, good.seed)
				err := cmdRelay(relayArgs)
				if err == nil {
					t.Fatal("expected ListenAndServe invalid port error, got nil")
				}
				msg := err.Error()
				if strings.Contains(msg, "WANCTL_MCP_SEED") || strings.Contains(msg, "32 bytes") || strings.Contains(msg, "hex-encoded") {
					t.Fatalf("valid seed failed seed validation: %v", err)
				}
				if !strings.Contains(msg, "invalid port") {
					t.Fatalf("expected cmdRelay to reach ListenAndServe (invalid port), got: %v", err)
				}
			})
		}
	})
}
