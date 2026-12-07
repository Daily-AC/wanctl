package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTelemetryDefaultOffAndEnvOverride(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_TELEMETRY", "")

	if DefaultTelemetry != "off" {
		t.Fatalf("DefaultTelemetry = %q, want off", DefaultTelemetry)
	}
	if !KnownSetting("telemetry") {
		t.Fatal("KnownSetting(telemetry) = false")
	}
	if TelemetryEnabled() {
		t.Fatal("TelemetryEnabled() = true by default, want false")
	}
	enabled, src, ts := TelemetryEffective()
	if enabled || src != "build default" || !ts.IsZero() {
		t.Fatalf("TelemetryEffective() = (%v, %q, %v), want (false, build default, zero)", enabled, src, ts)
	}
	if v, s := Setting("telemetry"); v != "off" || s != "build default" {
		t.Fatalf("Setting(telemetry) = (%q, %q), want (off, build default)", v, s)
	}

	// SaveSetting("telemetry", "on") stamps updated_at and enables telemetry.
	if err := SaveSetting("telemetry", "on"); err != nil {
		t.Fatal(err)
	}
	if !TelemetryEnabled() {
		t.Fatal("TelemetryEnabled() = false after SaveSetting on")
	}
	enabled, src, ts = TelemetryEffective()
	if !enabled || src != "config file" || ts.IsZero() {
		t.Fatalf("TelemetryEffective() after save = (%v, %q, %v)", enabled, src, ts)
	}

	// WANCTL_TELEMETRY=off overrides stored "on".
	t.Setenv("WANCTL_TELEMETRY", "off")
	if TelemetryEnabled() {
		t.Fatal("WANCTL_TELEMETRY=off did not override stored on")
	}
	enabled, src, ts = TelemetryEffective()
	if enabled || src != "env WANCTL_TELEMETRY" || !ts.IsZero() {
		t.Fatalf("TelemetryEffective() with env=off = (%v, %q, %v)", enabled, src, ts)
	}

	// Unrecognized WANCTL_TELEMETRY fails closed to off.
	t.Setenv("WANCTL_TELEMETRY", "yes")
	if TelemetryEnabled() {
		t.Fatal("WANCTL_TELEMETRY=yes unexpectedly enabled telemetry (must be strictly 'on')")
	}

	// RemoveSetting("telemetry") clears both files and reverts to default off.
	t.Setenv("WANCTL_TELEMETRY", "")
	if err := RemoveSetting("telemetry"); err != nil {
		t.Fatal(err)
	}
	if TelemetryEnabled() {
		t.Fatal("TelemetryEnabled() = true after RemoveSetting")
	}
	if _, ok := StoredTelemetryPref(); ok {
		t.Fatal("StoredTelemetryPref() still present after RemoveSetting")
	}
}

func TestTelemetryTimestampReconciliation(t *testing.T) {
	t.Run("Portal OFF overrides older CLI ON", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")

		t1 := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		t2 := t1.Add(10 * time.Second)
		if err := SaveTelemetryPref(true, t1); err != nil {
			t.Fatal(err)
		}
		if !TelemetryEnabled() {
			t.Fatal("expected CLI ON at t1")
		}

		pref, pushRemote, err := ReconcileTelemetryPref(false, t2)
		if err != nil {
			t.Fatal(err)
		}
		if pref.Enabled || !pref.UpdatedAt.Equal(t2) || pushRemote {
			t.Fatalf("reconcile = (%+v, push=%v), want (false, %v, false)", pref, pushRemote, t2)
		}
		if TelemetryEnabled() {
			t.Fatal("Portal OFF at t2 did not override older CLI ON at t1")
		}
	})

	t.Run("Newer offline CLI ON beats older Portal OFF and requests push", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "")

		t1 := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		t2 := t1.Add(30 * time.Second)
		if err := SaveTelemetryPref(true, t2); err != nil {
			t.Fatal(err)
		}

		pref, pushRemote, err := ReconcileTelemetryPref(false, t1)
		if err != nil {
			t.Fatal(err)
		}
		if !pref.Enabled || !pref.UpdatedAt.Equal(t2) || !pushRemote {
			t.Fatalf("reconcile = (%+v, push=%v), want (true, %v, true)", pref, pushRemote, t2)
		}
		if !TelemetryEnabled() {
			t.Fatal("newer local ON was overwritten by older Portal OFF")
		}
	})

	t.Run("Legacy plain telemetry file without timestamp is overridden by stamped Portal OFF", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("WANCTL_CONFIG_DIR", dir)
		t.Setenv("WANCTL_TELEMETRY", "")

		if err := os.WriteFile(filepath.Join(dir, "telemetry"), []byte("on\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stored, ok := StoredTelemetryPref()
		if !ok || !stored.Enabled || !stored.UpdatedAt.IsZero() {
			t.Fatalf("legacy StoredTelemetryPref = (%+v, %v)", stored, ok)
		}

		tRemote := time.Date(2026, 12, 7, 8, 5, 0, 0, time.UTC)
		pref, pushRemote, err := ReconcileTelemetryPref(false, tRemote)
		if err != nil {
			t.Fatal(err)
		}
		if pref.Enabled || pushRemote || TelemetryEnabled() {
			t.Fatalf("expected Portal OFF to override legacy plain file: %+v push=%v", pref, pushRemote)
		}
	})

	t.Run("JSON telemetry file format compatibility", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("WANCTL_CONFIG_DIR", dir)
		t.Setenv("WANCTL_TELEMETRY", "")

		if err := os.WriteFile(filepath.Join(dir, "telemetry"), []byte(`{"enabled":true,"updated_at":"2026-12-07T08:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if !TelemetryEnabled() {
			t.Fatal("expected JSON telemetry=true to enable")
		}
		if v := StoredSetting("telemetry"); v != "on" {
			t.Fatalf("StoredSetting(telemetry) = %q, want on", v)
		}
	})

	t.Run("WANCTL_TELEMETRY env prevents reconcile from mutating local file", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		t.Setenv("WANCTL_TELEMETRY", "off")

		tRemote := time.Date(2026, 12, 7, 8, 20, 0, 0, time.UTC)
		pref, pushRemote, err := ReconcileTelemetryPref(true, tRemote)
		if err != nil {
			t.Fatal(err)
		}
		if pref.Enabled || pushRemote {
			t.Fatalf("unexpected reconcile result under WANCTL_TELEMETRY=off: %+v push=%v", pref, pushRemote)
		}
		if _, ok := StoredTelemetryPref(); ok {
			t.Fatal("ReconcileTelemetryPref mutated local config while WANCTL_TELEMETRY was set")
		}
	})
}
