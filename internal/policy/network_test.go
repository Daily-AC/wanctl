package policy

import (
	"os"
	"testing"
)

func TestNetworkConnectRequiresExactLiveDeviceRules(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	open := func() *Engine {
		e, err := Open("rules.json", ModeBypass)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	agent, cli := open(), open()
	const name, addr = "db.example:443", "192.0.2.10:443"
	if err := agent.Add(Rule{Kind: KindExec, Pattern: "*", Scope: ScopeGlobal}); err != nil {
		t.Fatal(err)
	}
	if agent.Bypasses(KindNetworkConnect, true) || agent.NetworkAllowed(addr) || agent.NetworkAllowed() {
		t.Fatal("bypass or exec supplied network permission")
	}
	for _, r := range []Rule{
		{Kind: KindNetworkConnect, Pattern: "*:443", Scope: ScopeGlobal},
		{Kind: KindNetworkConnect, Pattern: "db.example:*", Scope: ScopeGlobal},
		{Kind: KindNetworkConnect, Pattern: addr, Scope: ScopeDir},
		{Kind: KindNetworkConnect, Pattern: addr, Scope: ScopeGlobal, Dir: "/lab"},
	} {
		if cli.Add(r) == nil {
			t.Fatal("accepted inexact rule")
		}
	}
	add := func(addr string) {
		t.Helper()
		if err := cli.Add(Rule{Kind: KindNetworkConnect, Pattern: addr, Scope: ScopeGlobal}); err != nil {
			t.Fatal(err)
		}
	}
	add(name)
	if !agent.NetworkAllowed(name) || agent.NetworkAllowed(name, addr) {
		t.Fatal("name alone permitted a resolution")
	}
	add(addr)
	if !agent.NetworkAllowed(name, addr) || agent.NetworkAllowed(name, "192.0.2.11:443") ||
		agent.NetworkAllowed(name, "192.0.2.10:80") || agent.NetworkAllowed("other.example:443", addr) {
		t.Fatal("did not check both exact destinations")
	}
	if len(agent.List()) != 3 {
		t.Fatal("CLI and agent overwrote each other's changes")
	}
	if err := cli.Remove(2); err != nil {
		t.Fatal(err)
	}
	if err := agent.Add(Rule{Kind: KindLogs, Pattern: "*", Scope: ScopeGlobal}); err != nil {
		t.Fatal(err)
	}
	if agent.NetworkAllowed(name, addr) || cli.Remove(2) == nil {
		t.Fatal("stale writer restored a revoked rule or removed a different rule")
	}
	if err := os.WriteFile(agent.path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if agent.NetworkAllowed(name) {
		t.Fatal("malformed file left stale permission active")
	}
}
