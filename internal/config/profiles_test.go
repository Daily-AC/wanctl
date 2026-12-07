package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"wanctl/internal/apppaths"
)

func TestCreateUseInspectRemoveProfileIsolation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", base)
	t.Setenv(apppaths.EnvProfile, "")
	t.Cleanup(func() { _ = apppaths.SetActiveProfile("") })
	_ = apppaths.SetActiveProfile("")

	// Seed default profile.
	if err := SaveSetting("relay", "https://default-relay.example"); err != nil {
		t.Fatal(err)
	}
	if err := SaveToken("tok-default-secret"); err != nil {
		t.Fatal(err)
	}

	// Create two separate provider profiles.
	workDir, err := CreateProfile("work", "https://work-relay.example", "https://work-portal.example", "ws")
	if err != nil {
		t.Fatalf("CreateProfile(work): %v", err)
	}
	if _, err := CreateProfile("work", "", "", ""); err == nil {
		t.Fatal("duplicate CreateProfile(work) succeeded, want error")
	}
	if _, err := CreateProfile("default", "", "", ""); err == nil {
		t.Fatal("CreateProfile(default) succeeded, want error")
	}
	personalDir, err := CreateProfile("personal", "https://personal-relay.example", "", "")
	if err != nil {
		t.Fatalf("CreateProfile(personal): %v", err)
	}

	list, err := ListProfiles()
	if err != nil || !slices.Equal(list, []string{"default", "personal", "work"}) {
		t.Fatalf("ListProfiles() = %v, %v", list, err)
	}

	// Switch to work and verify settings/tokens are strictly isolated.
	if err := UseProfile("work"); err != nil {
		t.Fatalf("UseProfile(work): %v", err)
	}
	if got := StoredToken(); got != "" {
		t.Fatalf("work profile inherited default token %q", got)
	}
	if got, _ := Setting("relay"); got != "https://work-relay.example" {
		t.Fatalf("work relay = %q, want https://work-relay.example", got)
	}
	if err := SaveToken("tok-work-secret"); err != nil {
		t.Fatal(err)
	}

	// Inspect default while work is active: default remains intact and untouched.
	defInfo, err := InspectProfile("default")
	if err != nil {
		t.Fatal(err)
	}
	if defInfo.Active || defInfo.Relay != "https://default-relay.example" || defInfo.Token != "tok-default-secret" {
		t.Fatalf("InspectProfile(default) = %+v", defInfo)
	}
	workInfo, err := InspectProfile("work")
	if err != nil {
		t.Fatal(err)
	}
	if !workInfo.Active || workInfo.Relay != "https://work-relay.example" || workInfo.Portal != "https://work-portal.example" || workInfo.Transport != "ws" || workInfo.Token != "tok-work-secret" {
		t.Fatalf("InspectProfile(work) = %+v", workInfo)
	}
	if workInfo.RelayNode != "auto" {
		t.Fatalf("default RelayNode = %q, want auto", workInfo.RelayNode)
	}
	if err := os.WriteFile(filepath.Join(workDir, "relay-node"), []byte("ls\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workInfo2, err := InspectProfile("work")
	if err != nil {
		t.Fatal(err)
	}
	if workInfo2.RelayNode != "ls" {
		t.Fatalf("workInfo2.RelayNode = %q, want ls", workInfo2.RelayNode)
	}
	personalInfo, err := InspectProfile("personal")
	if err != nil {
		t.Fatal(err)
	}
	if personalInfo.Dir != personalDir || personalInfo.LoggedIn || personalInfo.Relay != "https://personal-relay.example" {
		t.Fatalf("InspectProfile(personal) = %+v", personalInfo)
	}

	// Cannot remove default.
	if err := RemoveProfile("default"); err == nil {
		t.Fatal("RemoveProfile(default) succeeded, want error")
	}

	// Cannot remove a profile with a running agent lock.
	lock, err := AcquireAgentLock()
	if err != nil {
		t.Fatalf("AcquireAgentLock(work): %v", err)
	}
	if err := WritePID(4242); err != nil {
		t.Fatal(err)
	}
	if err := RemoveProfile("work"); err == nil || !strings.Contains(err.Error(), "running agent") {
		_ = lock.Close()
		t.Fatalf("RemoveProfile(work) with running agent = %v, want running agent error", err)
	}
	_ = lock.Close()

	// Once stopped, removing active profile resets active-profile to default.
	if err := RemoveProfile("work"); err != nil {
		t.Fatalf("RemoveProfile(work) after stop: %v", err)
	}
	if _, err := os.Stat(workDir); !os.IsNotExist(err) {
		t.Fatalf("work dir still exists: %v", err)
	}
	active, _, err := apppaths.ActiveProfile()
	if err != nil || active != apppaths.DefaultProfile {
		t.Fatalf("active profile after removing active = (%q, %v), want default", active, err)
	}
	if got := StoredToken(); got != "tok-default-secret" {
		t.Fatalf("default token after switching back = %q", got)
	}
	if _, err := os.Stat(filepath.Join(base, "token")); err != nil {
		t.Fatalf("default token file missing: %v", err)
	}
}
