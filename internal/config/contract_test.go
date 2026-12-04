package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPortalAdminsRemoveEdgeCases(t *testing.T) {
	t.Run("leading and trailing whitespace deletes existing admin", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		fp1, fp2 := configTestFP(10), configTestFP(20)
		admins, err := OpenPortalAdmins()
		if err != nil {
			t.Fatal(err)
		}
		if err := admins.Add(fp1, fp2); err != nil {
			t.Fatal(err)
		}

		if err := admins.Remove(" " + fp1 + " "); err != nil {
			t.Fatalf("Remove with surrounding spaces: %v", err)
		}
		if admins.Contains(fp1) {
			t.Fatalf("Remove(%q) did not remove %q; remaining=%v", " "+fp1+" ", fp1, admins.List())
		}
		if !admins.Contains(fp2) {
			t.Fatalf("Remove removed sibling %q", fp2)
		}

		// Removing the last remaining admin with whitespace must hit ErrLastPortalAdmin.
		if err := admins.Remove("\t" + fp2 + "\n"); !errors.Is(err, ErrLastPortalAdmin) {
			t.Fatalf("Remove last admin with whitespace = %v, want ErrLastPortalAdmin", err)
		}
		if !admins.Contains(fp2) {
			t.Fatal("last admin was removed despite ErrLastPortalAdmin")
		}

		reopened, err := OpenPortalAdmins()
		if err != nil {
			t.Fatal(err)
		}
		got := reopened.List()
		if len(got) != 1 || got[0] != fp2 {
			t.Fatalf("persisted list after whitespace remove = %v, want [%s]", got, fp2)
		}
	})

	t.Run("empty string and whitespace-only rejected", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		admins, err := OpenPortalAdmins()
		if err != nil {
			t.Fatal(err)
		}
		if err := admins.Add(configTestFP(1), configTestFP(2)); err != nil {
			t.Fatal(err)
		}
		for _, empty := range []string{"", "   ", "\t\n"} {
			if err := admins.Remove(empty); err == nil {
				t.Errorf("Remove(%q) unexpectedly succeeded", empty)
			}
		}
		if len(admins.List()) != 2 {
			t.Fatalf("failed Remove altered list: %v", admins.List())
		}
	})

	t.Run("comma-separated list rejected without mutating store", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		fp1, fp2, fp3 := configTestFP(1), configTestFP(2), configTestFP(3)
		admins, err := OpenPortalAdmins()
		if err != nil {
			t.Fatal(err)
		}
		if err := admins.Add(fp1, fp2, fp3); err != nil {
			t.Fatal(err)
		}
		if err := admins.Remove(fp1 + "," + fp2); err == nil {
			t.Fatal("Remove accepted comma-separated list of two fingerprints")
		}
		if !admins.Contains(fp1) || !admins.Contains(fp2) || !admins.Contains(fp3) {
			t.Fatalf("comma-list rejection mutated set: %v", admins.List())
		}
	})

	t.Run("unknown fingerprint is a no-op", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		fp1, fpUnknown := configTestFP(1), configTestFP(99)
		admins, err := OpenPortalAdmins()
		if err != nil {
			t.Fatal(err)
		}
		if err := admins.Add(fp1); err != nil {
			t.Fatal(err)
		}
		// Unknown fp must not trigger ErrLastPortalAdmin or alter the existing admin.
		if err := admins.Remove(fpUnknown); err != nil {
			t.Fatalf("Remove(unknown) = %v, want nil", err)
		}
		if got := admins.List(); len(got) != 1 || got[0] != fp1 {
			t.Fatalf("list after unknown remove = %v, want [%s]", got, fp1)
		}
	})
}

func TestPortalAdminsCorruptJSONAndUnsupportedVersionFailClosed(t *testing.T) {
	cases := map[string]string{
		"corrupt json":              `{"version": 1, "fingerprints": [`,
		"truncated file":            `{`,
		"version 0":                 `{"version": 0, "fingerprints": ["` + configTestFP(1) + `"]}`,
		"version 2":                 `{"version": 2, "fingerprints": ["` + configTestFP(1) + `"]}`,
		"negative version":          `{"version": -1, "fingerprints": []}`,
		"invalid fingerprint entry": `{"version": 1, "fingerprints": ["SHA256:not-32-bytes"]}`,
	}
	for name, body := range cases {
		t.Run("open_"+name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("WANCTL_CONFIG_DIR", dir)
			if err := os.WriteFile(filepath.Join(dir, "portal_admins.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			admins, err := OpenPortalAdmins()
			if err == nil || admins != nil {
				t.Fatalf("OpenPortalAdmins accepted %s: admins=%v err=%v", name, admins, err)
			}
		})
	}

	t.Run("mutations fail closed if file corrupted on disk after open", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("WANCTL_CONFIG_DIR", dir)
		fp1, fp2 := configTestFP(1), configTestFP(2)
		admins, err := OpenPortalAdmins()
		if err != nil {
			t.Fatal(err)
		}
		if err := admins.Add(fp1, fp2); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "portal_admins.json"), []byte(`{"version":99,"fingerprints":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := admins.Add(configTestFP(3)); err == nil {
			t.Fatal("Add succeeded on unsupported config version")
		}
		if err := admins.Remove(fp1); err == nil {
			t.Fatal("Remove succeeded on unsupported config version")
		}
	})
}

func TestAutoUpdateEnabledMatrixAndPrecedence(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{"", true},
		{"on", true},
		{"off", false},
		{"OFF", true},
		{"false", true},
		{"of", true},
	}

	for _, tc := range cases {
		t.Run("env_"+tc.value, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_AUTO_UPDATE", tc.value)
			if got := AutoUpdateEnabled(); got != tc.want {
				t.Fatalf("AutoUpdateEnabled() with env %q = %v, want %v", tc.value, got, tc.want)
			}
		})

		if tc.value != "" {
			t.Run("stored_"+tc.value, func(t *testing.T) {
				t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
				t.Setenv("WANCTL_AUTO_UPDATE", "")
				if err := SaveSetting("auto_update", tc.value); err != nil {
					t.Fatal(err)
				}
				if got := AutoUpdateEnabled(); got != tc.want {
					t.Fatalf("AutoUpdateEnabled() with stored %q = %v, want %v", tc.value, got, tc.want)
				}
			})
		}
	}

	t.Run("env overrides stored setting", func(t *testing.T) {
		t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
		if err := SaveSetting("auto_update", "off"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WANCTL_AUTO_UPDATE", "")
		if AutoUpdateEnabled() {
			t.Fatal("expected false with stored off")
		}
		t.Setenv("WANCTL_AUTO_UPDATE", "on")
		if !AutoUpdateEnabled() {
			t.Fatal("expected env=on to override stored=off")
		}
		if err := SaveSetting("auto_update", "on"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("WANCTL_AUTO_UPDATE", "off")
		if AutoUpdateEnabled() {
			t.Fatal("expected env=off to override stored=on")
		}
	})
}

func TestReleaseBasePrecedence(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_RELEASE_BASE", "")
	old := DefaultReleaseBase
	DefaultReleaseBase = ""
	t.Cleanup(func() { DefaultReleaseBase = old })

	if got := ReleaseBase(); got != "" {
		t.Fatalf("unset ReleaseBase() = %q, want empty", got)
	}
	if v, src := Setting("release_base"); v != "" || src != "" {
		t.Fatalf("unset Setting(release_base) = (%q, %q)", v, src)
	}

	DefaultReleaseBase = "https://built.releases.example/dl"
	if got := ReleaseBase(); got != DefaultReleaseBase {
		t.Fatalf("build default ReleaseBase() = %q, want %q", got, DefaultReleaseBase)
	}
	if v, src := Setting("release_base"); v != DefaultReleaseBase || src != "build default" {
		t.Fatalf("build default Setting = (%q, %q)", v, src)
	}

	if err := SaveSetting("release_base", "https://file.releases.example/dl"); err != nil {
		t.Fatal(err)
	}
	if got := ReleaseBase(); got != "https://file.releases.example/dl" {
		t.Fatalf("stored ReleaseBase() = %q", got)
	}
	if v, src := Setting("release_base"); v != "https://file.releases.example/dl" || src != "config file" {
		t.Fatalf("stored Setting = (%q, %q)", v, src)
	}

	t.Setenv("WANCTL_RELEASE_BASE", "https://env.releases.example/dl")
	if got := ReleaseBase(); got != "https://env.releases.example/dl" {
		t.Fatalf("env ReleaseBase() = %q", got)
	}
	if v, src := Setting("release_base"); v != "https://env.releases.example/dl" || src != "env WANCTL_RELEASE_BASE" {
		t.Fatalf("env Setting = (%q, %q)", v, src)
	}

	t.Setenv("WANCTL_RELEASE_BASE", "")
	if err := RemoveSetting("release_base"); err != nil {
		t.Fatal(err)
	}
	if got := ReleaseBase(); got != DefaultReleaseBase {
		t.Fatalf("after remove ReleaseBase() = %q, want %q", got, DefaultReleaseBase)
	}
}

func TestPortalFingerprintsEnvPrecedence(t *testing.T) {
	fpSingle := configTestFP(1)
	fpMulti := configTestFP(2) + "," + configTestFP(3)

	t.Run("both unset", func(t *testing.T) {
		t.Setenv("WANCTL_PORTAL_FPS", "")
		t.Setenv("WANCTL_PORTAL_FP", "")
		if got := PortalFingerprintsEnv(); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("only WANCTL_PORTAL_FP set", func(t *testing.T) {
		t.Setenv("WANCTL_PORTAL_FPS", "")
		t.Setenv("WANCTL_PORTAL_FP", fpSingle)
		if got := PortalFingerprintsEnv(); got != fpSingle {
			t.Fatalf("got %q, want %q", got, fpSingle)
		}
	})

	t.Run("only WANCTL_PORTAL_FPS set", func(t *testing.T) {
		t.Setenv("WANCTL_PORTAL_FPS", fpMulti)
		t.Setenv("WANCTL_PORTAL_FP", "")
		if got := PortalFingerprintsEnv(); got != fpMulti {
			t.Fatalf("got %q, want %q", got, fpMulti)
		}
	})

	t.Run("WANCTL_PORTAL_FPS takes precedence over WANCTL_PORTAL_FP", func(t *testing.T) {
		t.Setenv("WANCTL_PORTAL_FPS", fpMulti)
		t.Setenv("WANCTL_PORTAL_FP", fpSingle)
		if got := PortalFingerprintsEnv(); got != fpMulti {
			t.Fatalf("got %q, want WANCTL_PORTAL_FPS %q", got, fpMulti)
		}
	})
}

func TestSaveAndClearTokenPermissionsAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", dir)

	if got := StoredToken(); got != "" {
		t.Fatalf("fresh config dir returned token %q", got)
	}

	const tok1 = "wanctl_example_token_001"
	if err := SaveToken("  " + tok1 + "\n"); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	if got := StoredToken(); got != tok1 {
		t.Fatalf("StoredToken() = %q, want %q", got, tok1)
	}

	tokenPath, err := TokenPath()
	if err != nil {
		t.Fatalf("TokenPath: %v", err)
	}
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", tokenPath, err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("token file mode = %#o, want 0600", perm)
		}
	}

	const tok2 = "wanctl_example_token_002"
	if err := SaveToken(tok2); err != nil {
		t.Fatalf("SaveToken overwrite: %v", err)
	}
	if got := StoredToken(); got != tok2 {
		t.Fatalf("StoredToken() after overwrite = %q, want %q", got, tok2)
	}

	if err := ClearToken(); err != nil {
		t.Fatalf("ClearToken: %v", err)
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("token file still exists after ClearToken: %v", err)
	}
	if got := StoredToken(); got != "" {
		t.Fatalf("StoredToken() after ClearToken = %q, want empty", got)
	}

	// Clearing an already-absent token is idempotent.
	if err := ClearToken(); err != nil {
		t.Fatalf("second ClearToken: %v", err)
	}
}
