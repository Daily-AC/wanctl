package protocol

import (
	"encoding/json"
	"testing"
)

func TestValidNodeID(t *testing.T) {
	valid := []string{"ls", "tchk", "node-1", "cn_east_02", "a"}
	for _, id := range valid {
		if !ValidNodeID(id) {
			t.Errorf("ValidNodeID(%q) = false, want true", id)
		}
	}
	invalid := []string{"", "-ls", "_ls", "LS", "node/1", "node 1", "node.1", string(make([]byte, 65))}
	for _, id := range invalid {
		if ValidNodeID(id) {
			t.Errorf("ValidNodeID(%q) = true, want false", id)
		}
	}
}

func TestNormalizeNodeID(t *testing.T) {
	if got, ok := NormalizeNodeID("  LS-01 "); !ok || got != "ls-01" {
		t.Fatalf("NormalizeNodeID = %q, %v", got, ok)
	}
	if _, ok := NormalizeNodeID("../bad"); ok {
		t.Fatal("expected invalid node ID to be rejected")
	}
}

func TestNodeDirectoryJSONRoundTrip(t *testing.T) {
	in := NodeDirectory{
		DefaultNode: "tchk",
		Nodes: []RelayNode{
			{ID: "tchk", URL: "https://relay.example.com", Region: "hk", Primary: true, Healthy: true, Load: 3},
			{ID: "ls", URL: "https://ls.example.com", Region: "cn", Primary: false, Healthy: false},
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out NodeDirectory
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.DefaultNode != "tchk" || len(out.Nodes) != 2 {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
	if !out.Nodes[0].Primary || !out.Nodes[0].Healthy || out.Nodes[1].Healthy {
		t.Fatalf("node flags lost: %+v", out.Nodes)
	}
}
