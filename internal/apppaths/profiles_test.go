package apppaths

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestValidateProfileName(t *testing.T) {
	for _, valid := range []string{"default", "a", "work", "prod-us-1", "team_01", strings.Repeat("a", 32)} {
		if err := ValidateProfileName(valid); err != nil {
			t.Errorf("ValidateProfileName(%q) failed: %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "Default", "WORK", "-lead", "_lead", "../etc", "a/b", `a\b`, "a b", "a.b", strings.Repeat("a", 33)} {
		if err := ValidateProfileName(invalid); err == nil {
			t.Errorf("ValidateProfileName(%q) succeeded, want error", invalid)
		}
	}
	if err := ValidateNewProfileName("default"); err == nil {
		t.Fatal("ValidateNewProfileName(default) succeeded, want reserved error")
	}
	if err := ValidateNewProfileName("work"); err != nil {
		t.Fatalf("ValidateNewProfileName(work) failed: %v", err)
	}
}

func TestProfilePrecedenceAndConfigDirIsolation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)
	t.Setenv(EnvProfile, "")
	t.Cleanup(func() { _ = SetActiveProfile("") })
	_ = SetActiveProfile("")

	// Legacy default maps directly to BaseDir.
	gotBase, err := BaseDir()
	if err != nil || gotBase != base {
		t.Fatalf("BaseDir() = %q, %v; want %q", gotBase, err, base)
	}
	gotCfg, err := ConfigDir()
	if err != nil || gotCfg != base {
		t.Fatalf("default ConfigDir() = %q, %v; want %q", gotCfg, err, base)
	}
	name, src, err := ActiveProfile()
	if err != nil || name != DefaultProfile || src != "default" {
		t.Fatalf("ActiveProfile() = (%q, %q, %v), want (default, default, nil)", name, src, err)
	}

	// Create two profiles and switch via active-profile file.
	workDir := filepath.Join(base, "profiles", "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := SaveActiveProfile("work"); err != nil {
		t.Fatalf("SaveActiveProfile(work): %v", err)
	}
	name, src, err = ActiveProfile()
	if err != nil || name != "work" || src != activeProfileFile {
		t.Fatalf("ActiveProfile() = (%q, %q, %v), want (work, active-profile, nil)", name, src, err)
	}
	gotCfg, err = ConfigDir()
	if err != nil || gotCfg != workDir {
		t.Fatalf("work ConfigDir() = %q, %v; want %q", gotCfg, err, workDir)
	}

	// WANCTL_PROFILE overrides active-profile file.
	t.Setenv(EnvProfile, "personal")
	name, src, err = ActiveProfile()
	if err != nil || name != "personal" || src != "env WANCTL_PROFILE" {
		t.Fatalf("ActiveProfile() with env = (%q, %q, %v)", name, src, err)
	}
	personalDir := filepath.Join(base, "profiles", "personal")
	gotCfg, err = ConfigDir()
	if err != nil || gotCfg != personalDir {
		t.Fatalf("personal ConfigDir() = %q, %v; want %q", gotCfg, err, personalDir)
	}
	if info, err := os.Stat(personalDir); err != nil || !info.IsDir() {
		t.Fatalf("personal profile dir not created: %v", err)
	}

	// SetActiveProfile overrides WANCTL_PROFILE and active-profile.
	if err := SetActiveProfile("default"); err != nil {
		t.Fatalf("SetActiveProfile(default): %v", err)
	}
	name, src, err = ActiveProfile()
	if err != nil || name != "default" || src != "flag --profile" {
		t.Fatalf("ActiveProfile() with flag = (%q, %q, %v)", name, src, err)
	}
	gotCfg, err = ConfigDir()
	if err != nil || gotCfg != base {
		t.Fatalf("flag default ConfigDir() = %q, %v; want %q", gotCfg, err, base)
	}
}

func TestListProfilesAndSaveValidation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)

	profiles, err := ListProfiles()
	if err != nil || !slices.Equal(profiles, []string{"default"}) {
		t.Fatalf("initial ListProfiles() = %v, %v", profiles, err)
	}

	if err := SaveActiveProfile("missing"); err == nil {
		t.Fatal("SaveActiveProfile(missing) succeeded, want error")
	}

	for _, n := range []string{"zeta", "alpha"} {
		if err := os.MkdirAll(filepath.Join(base, "profiles", n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Invalid directory names under profiles/ should be ignored.
	if err := os.MkdirAll(filepath.Join(base, "profiles", "InvalidName"), 0o700); err != nil {
		t.Fatal(err)
	}

	profiles, err = ListProfiles()
	want := []string{"default", "alpha", "zeta"}
	if err != nil || !slices.Equal(profiles, want) {
		t.Fatalf("ListProfiles() = %v, %v; want %v", profiles, err, want)
	}
}

func TestInvalidEnvOrActiveProfileFails(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)
	t.Cleanup(func() { _ = SetActiveProfile("") })
	_ = SetActiveProfile("")

	t.Setenv(EnvProfile, "../escape")
	if _, err := ConfigDir(); err == nil {
		t.Fatal("ConfigDir() accepted invalid WANCTL_PROFILE")
	}

	t.Setenv(EnvProfile, "")
	if err := os.WriteFile(filepath.Join(base, activeProfileFile), []byte("../escape\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfigDir(); err == nil {
		t.Fatal("ConfigDir() accepted invalid active-profile file")
	}
}
