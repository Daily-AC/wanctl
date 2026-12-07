package config

import "testing"

func TestRelayNodePrecedenceAndValidation(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_RELAY_NODE", "")

	if got := RelayNode(); got != DefaultRelayNode {
		t.Fatalf("default RelayNode() = %q, want %q", got, DefaultRelayNode)
	}
	if !KnownSetting("relay_node") {
		t.Fatal("KnownSetting(relay_node) = false")
	}

	if err := SaveSetting("relay_node", "ls"); err != nil {
		t.Fatalf("SaveSetting(relay_node): %v", err)
	}
	if got := RelayNode(); got != "ls" {
		t.Fatalf("stored RelayNode() = %q, want ls", got)
	}

	t.Setenv("WANCTL_RELAY_NODE", "tchk")
	if got := RelayNode(); got != "tchk" {
		t.Fatalf("env RelayNode() = %q, want tchk", got)
	}

	t.Setenv("WANCTL_RELAY_NODE", "")
	if err := RemoveSetting("relay_node"); err != nil {
		t.Fatalf("RemoveSetting(relay_node): %v", err)
	}
	if got := RelayNode(); got != DefaultRelayNode {
		t.Fatalf("after unset RelayNode() = %q, want %q", got, DefaultRelayNode)
	}

	for _, good := range []string{"auto", "AUTO", "ls", "hk-1", "cn_east_2"} {
		if err := ValidateRelayNode(good); err != nil {
			t.Errorf("ValidateRelayNode(%q) unexpected error: %v", good, err)
		}
	}
	for _, bad := range []string{"", " ", "-ls", "ls/1", "bad node"} {
		if err := ValidateRelayNode(bad); err == nil {
			t.Errorf("ValidateRelayNode(%q) expected error, got nil", bad)
		}
	}
}
