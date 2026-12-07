package main

import (
	"testing"

	"wanctl/internal/config"
)

func TestConfigSetLANDirect(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_LAN_DIRECT", "")

	if err := configSet([]string{"lan_direct=off"}); err != nil {
		t.Fatalf("configSet lan_direct=off: %v", err)
	}
	if config.LANDirectEnabled() {
		t.Fatal("expected LANDirectEnabled() = false after config set lan_direct=off")
	}
	if err := configSet([]string{"lan_direct=auto"}); err != nil {
		t.Fatalf("configSet lan_direct=auto: %v", err)
	}
	if !config.LANDirectEnabled() {
		t.Fatal("expected LANDirectEnabled() = true after config set lan_direct=auto")
	}
	if err := configSet([]string{"lan_direct=always"}); err == nil {
		t.Fatal("expected error for invalid lan_direct=always")
	}
	if err := configUnset([]string{"lan_direct"}); err != nil {
		t.Fatalf("configUnset lan_direct: %v", err)
	}
}
