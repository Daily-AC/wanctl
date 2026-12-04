package policy

import (
	"math/rand/v2"
	"testing"
)

// TestPBT_PolicyShellOperatorSafety enforces the core security invariant from
// docs/architecture.zh.md: a single-command prefix rule (e.g. "git status" or
// "ls *") MUST NEVER authorize compound shell commands carrying operators,
// subshells, pipes, or redirections.
func TestPBT_PolicyShellOperatorSafety(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", dir)
	e, err := Open("rules.json", ModeNormal)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := e.Add(Rule{Kind: KindExec, Pattern: "git status", Scope: ScopeGlobal}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := e.Add(Rule{Kind: KindExec, Pattern: "ls *", Scope: ScopeGlobal}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	operators := []string{
		"; rm -rf /",
		"&& id",
		"|| whoami",
		"| sh",
		"$(id)",
		"`whoami`",
		"> /tmp/pwn",
		"< /etc/passwd",
		"\nid",
	}
	prefixes := []string{"git status", "ls", "ls -la"}
	rng := rand.New(rand.NewPCG(20261205, 31))
	for i := 0; i < 200; i++ {
		prefix := prefixes[rng.IntN(len(prefixes))]
		op := operators[rng.IntN(len(operators))]
		cmd := prefix + " " + op
		if e.Allowed(Request{Kind: KindExec, Cmd: cmd, Cwd: dir}) {
			t.Fatalf("SECURITY INVARIANT BROKEN: prefix rule authorized compound command %q", cmd)
		}
		// Elevated execution MUST NEVER be authorized by an ordinary exec rule.
		if e.Allowed(Request{Kind: KindExecElevated, Cmd: prefix, Cwd: dir}) {
			t.Fatalf("SECURITY INVARIANT BROKEN: exec rule authorized elevated command %q", prefix)
		}
	}
}

func FuzzPolicyShellOperatorSafety(f *testing.F) {
	f.Add("git status", "; id")
	f.Add("ls", "&& cat /etc/shadow")
	f.Add("git status", "$(whoami)")
	f.Add("ls", "| sh")
	f.Fuzz(func(t *testing.T, base, suffix string) {
		e := &Engine{
			mode: ModeNormal,
			rules: []Rule{
				{Kind: KindExec, Pattern: "git status", Scope: ScopeGlobal},
				{Kind: KindExec, Pattern: "ls *", Scope: ScopeGlobal},
			},
		}
		// Compound separator appended after a matching base must never match a prefix rule.
		for _, sep := range []string{"; ", " && ", " || ", " | ", " > "} {
			cmd := "git status" + sep + "id" + suffix
			if e.Allowed(Request{Kind: KindExec, Cmd: cmd}) {
				t.Fatalf("prefix rule matched compound command %q", cmd)
			}
		}
		_ = base
	})
}
