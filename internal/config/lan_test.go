package config

import "testing"

func TestLANDirectSettingAndPrecedence(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "")

	if !KnownSetting("lan_direct") {
		t.Fatal("KnownSetting(lan_direct) = false, want true")
	}
	v, src := Setting("lan_direct")
	if v != "auto" || src != "build default" {
		t.Fatalf("default Setting(lan_direct) = (%q, %q), want (auto, build default)", v, src)
	}
	if !LANDirectEnabled() {
		t.Fatal("LANDirectEnabled() = false by default, want true")
	}

	if err := ValidateLANDirect("off"); err != nil {
		t.Fatalf("ValidateLANDirect(off): %v", err)
	}
	if err := ValidateLANDirect("auto"); err != nil {
		t.Fatalf("ValidateLANDirect(auto): %v", err)
	}
	for _, bad := range []string{"", "on", "true", "yes", "1"} {
		if err := ValidateLANDirect(bad); err == nil {
			t.Errorf("ValidateLANDirect(%q) succeeded, want error", bad)
		}
	}

	if err := SaveSetting("lan_direct", "off"); err != nil {
		t.Fatalf("SaveSetting(lan_direct, off): %v", err)
	}
	if LANDirectEnabled() {
		t.Fatal("LANDirectEnabled() = true after SaveSetting(off), want false")
	}
	v, src = Setting("lan_direct")
	if v != "off" || src != "config file" {
		t.Fatalf("Setting(lan_direct) = (%q, %q), want (off, config file)", v, src)
	}

	t.Setenv("WANCTL_LAN_DIRECT", "auto")
	if !LANDirectEnabled() {
		t.Fatal("WANCTL_LAN_DIRECT=auto did not override config off")
	}

	t.Setenv("WANCTL_LAN_DIRECT", "off")
	if LANDirectEnabled() {
		t.Fatal("WANCTL_LAN_DIRECT=off did not disable")
	}
}
