package policy

import (
	"encoding/base64"
	"math/rand/v2"
	"strings"
	"testing"

	"wanctl/internal/script"
)

func TestWithinEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		dir  string
		path string
		want bool
	}{
		// Root directory must contain every absolute path.
		{"root_contains_etc_passwd", "/", "/etc/passwd", true},
		{"root_contains_root", "/", "/", true},
		{"root_contains_top_level", "/", "/a", true},
		{"root_multi_slash_contains_file", "///", "/etc/passwd", true},

		// Empty dir allows anything.
		{"empty_dir_abs", "", "/etc/passwd", true},
		{"empty_dir_rel", "", "relative/file", true},

		// Trailing slashes normalize identically.
		{"trailing_slash_on_dir", "/app/", "/app/file.txt", true},
		{"trailing_slash_on_dir_exact", "/app/", "/app", true},
		{"trailing_slash_on_path", "/app", "/app/", true},
		{"multi_trailing_slash", "/app///", "/app/sub/file.txt", true},

		// Dot-dot traversal must be resolved before prefix check.
		{"dotdot_escape_parent", "/app", "/app/../etc/passwd", false},
		{"dotdot_escape_deep", "/app", "/app/sub/../../etc/passwd", false},
		{"dotdot_escape_to_root", "/app", "/app/..", false},
		{"dotdot_stays_within", "/app", "/app/sub/../ok.txt", true},
		{"dotdot_in_dir_normalized", "/app/sub/..", "/app/ok.txt", true},

		// Relative vs absolute mismatch must never allow.
		{"abs_dir_rel_path", "/app", "app/file.txt", false},
		{"rel_dir_abs_path", "app", "/app/file.txt", false},
		{"rel_dir_rel_child", "app", "app/file.txt", true},
		{"rel_dir_rel_exact", "app", "app", true},
		{"rel_dir_dotdot_escape", "app", "app/../secret", false},
		{"rel_dir_sibling_prefix", "app", "app2/file.txt", false},

		// Sibling directory prefix must never match.
		{"sibling_exact", "/app", "/app2", false},
		{"sibling_child", "/app", "/app2/file.txt", false},
		{"sibling_dash", "/app", "/app-prod/file.txt", false},
		{"sibling_word", "/app", "/application/bin", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Within(tc.dir, tc.path); got != tc.want {
				t.Errorf("Within(%q, %q) = %v, want %v", tc.dir, tc.path, got, tc.want)
			}
		})
	}
}

func TestPBT_PowerShellEvalBypassSafety(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 71))

	rules := []struct {
		pattern string
		base    string
	}{
		{"ping *", "ping"},
		{"ping", "ping"},
		{"Get-Process *", "Get-Process"},
		{"git status", "git status"},
		{"echo *", "echo"},
	}

	evalPayloads := []string{
		"@(Remove-Item x)",
		"$(whoami)",
		"&{calc.exe}",
		".{malicious}",
		"${env:WANCTL_TOKEN}",
		"`nWrite-Host pwn",
		"`0",
		"; Remove-Item x",
		"| Invoke-Expression",
		"& calc.exe",
	}

	wrappers := []func(string) string{
		func(s string) string { return s },
		func(s string) string { return `"` + s + `"` },
		func(s string) string { return `'` + s + `'` },
		func(s string) string { return `--arg=` + s },
		func(s string) string { return `prefix` + s + `suffix` },
	}

	eng := &Engine{
		mode: ModeNormal,
		rules: []Rule{
			{Kind: KindExec, Pattern: "ping *", Scope: ScopeGlobal},
			{Kind: KindExec, Pattern: "Get-Process *", Scope: ScopeGlobal},
			{Kind: KindExec, Pattern: "git status", Scope: ScopeGlobal},
			{Kind: KindExecElevated, Pattern: "ping *", Scope: ScopeGlobal},
		},
	}
	eng.SetPowerShell(true)

	for i := 0; i < 500; i++ {
		r := rules[rng.IntN(len(rules))]
		ev := evalPayloads[rng.IntN(len(evalPayloads))]
		wrap := wrappers[rng.IntN(len(wrappers))]
		cmd := r.base + " " + wrap(ev)

		if matchCommand(r.pattern, cmd, true) {
			t.Fatalf("case %d: PowerShell prefix rule %q authorized eval-bearing command %q", i, r.pattern, cmd)
		}
		if eng.Allowed(Request{Kind: KindExec, Cmd: cmd}) {
			t.Fatalf("case %d: Engine(psShell=true) allowed KindExec %q", i, cmd)
		}
		if eng.Allowed(Request{Kind: KindExecElevated, Cmd: cmd}) {
			t.Fatalf("case %d: Engine(psShell=true) allowed KindExecElevated %q", i, cmd)
		}
		// Exact rules remain explicitly allowed to match themselves.
		if !matchCommand(cmd, cmd, true) {
			t.Fatalf("case %d: exact rule failed to match its own command %q", i, cmd)
		}
	}

	// Positive sanity check: benign PowerShell commands must still match prefix rules.
	benign := []string{
		"ping example.com",
		"Get-Process -Name explorer",
		"git status --short",
	}
	for _, cmd := range benign {
		if !eng.Allowed(Request{Kind: KindExec, Cmd: cmd}) {
			t.Errorf("Engine(psShell=true) rejected benign command %q", cmd)
		}
	}
}

func FuzzPolicyPowerShellEvalSafety(f *testing.F) {
	f.Add("host", "arg")
	f.Add("-n 1", "1.1.1.1")
	f.Add(`"safe"`, "tail")

	evalSeqs := []string{"@(", "$(", "&{", ".{", "${", "`", ";", "|", "&"}
	f.Fuzz(func(t *testing.T, left, right string) {
		for _, seq := range evalSeqs {
			cmd := "ping " + left + seq + right
			if matchCommand("ping *", cmd, true) {
				t.Fatalf("PowerShell prefix rule 'ping *' authorized %q", cmd)
			}
			if matchCommand("ping", cmd, true) {
				t.Fatalf("PowerShell prefix rule 'ping' authorized %q", cmd)
			}
		}
	})
}

func TestPBT_ScriptCanonicalTokenSmuggling(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261205, 72))
	const alpha = "abcdefghijklmnopqrstuvwxyz0123456789 _-/"
	randBody := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = alpha[rng.IntN(len(alpha))]
		}
		return append([]byte("echo "), b...)
	}

	interps := []script.Interp{script.POSIX, script.PowerShell}

	for i := 0; i < 300; i++ {
		interp := interps[i%len(interps)]
		otherInterp := interps[(i+1)%len(interps)]
		body := randBody(8 + rng.IntN(48))

		cmd, err := script.Command(interp, body)
		if err != nil {
			t.Fatalf("case %d: script.Command: %v", i, err)
		}
		tok, ok := script.Canonical(cmd)
		if !ok {
			t.Fatalf("case %d: script.Canonical failed on generated command", i)
		}

		// Positive: canonical rule matches its own command in both POSIX and PowerShell modes.
		if !MatchCommand(tok, cmd) || !matchCommand(tok, cmd, true) {
			t.Fatalf("case %d: canonical token %q failed to match its own script", i, tok)
		}

		// Mutate 1 byte of the script body to produce a distinct script with a different digest.
		mutBody := append([]byte(nil), body...)
		mutBody[len(mutBody)-1] ^= 0x01
		if mutBody[len(mutBody)-1] == 0 {
			mutBody[len(mutBody)-1] = 'x'
		}
		mutCmd, err := script.Command(interp, mutBody)
		if err != nil {
			t.Fatalf("case %d: mutated script.Command: %v", i, err)
		}
		crossInterpCmd, err := script.Command(otherInterp, body)
		if err != nil {
			t.Fatalf("case %d: cross-interp script.Command: %v", i, err)
		}

		smuggled := []string{
			tok,
			tok + " --extra",
			tok + "; id",
			tok + "\nid",
			tok + " && whoami",
			tok + " | sh",
			"script:sh:" + strings.Repeat("a", 64) + "; id",
			"script:sh:" + strings.Repeat("a", 64) + "\nid",
			script.Short(tok),
			cmd + "; id",
			cmd + "\nid",
			cmd + " && id",
			"id; " + cmd,
			mutCmd,
			crossInterpCmd,
			"printf %s '!!!not-base64!!!' | base64 -d | sh",
			"printf %s '" + base64.StdEncoding.EncodeToString(body) + "' ; id # ' | base64 -d | sh",
		}

		for _, evil := range smuggled {
			if MatchCommand(tok, evil) || matchCommand(tok, evil, true) {
				t.Fatalf("case %d: script rule %q unexpectedly authorized smuggled command %q", i, tok, evil)
			}
			// Any smuggled string starting with script: must NOT be truncated by CommandLabel.
			if strings.HasPrefix(evil, script.CanonicalPrefix) {
				if got := CommandLabel(evil); got != evil {
					t.Fatalf("case %d: CommandLabel truncated non-script spoof %q -> %q", i, evil, got)
				}
			}
		}
	}
}

func FuzzPolicyScriptTokenSmuggling(f *testing.F) {
	baseCmd, err := script.Command(script.POSIX, []byte("echo approved\n"))
	if err != nil {
		f.Fatal(err)
	}
	tok, ok := script.Canonical(baseCmd)
	if !ok {
		f.Fatal("Canonical failed on seed script")
	}

	f.Add(tok)
	f.Add(tok + "; id")
	f.Add(tok + "\nid")
	f.Add("script:sh:0123456789abcdef; id")
	f.Add(baseCmd + "; id")
	f.Add(baseCmd + "\nwhoami")
	f.Add(baseCmd)

	f.Fuzz(func(t *testing.T, cmd string) {
		gotCanonical, isCanonical := script.Canonical(cmd)
		wantMatch := isCanonical && gotCanonical == tok
		if got := MatchCommand(tok, cmd); got != wantMatch {
			t.Fatalf("MatchCommand(%q, %q) = %v, want %v (canonical=%q ok=%v)", tok, cmd, got, wantMatch, gotCanonical, isCanonical)
		}
		if got := matchCommand(tok, cmd, true); got != wantMatch {
			t.Fatalf("matchCommand(%q, %q, ps=true) = %v, want %v", tok, cmd, got, wantMatch)
		}
		if !isCanonical && strings.HasPrefix(strings.TrimSpace(cmd), script.CanonicalPrefix) {
			if label := CommandLabel(cmd); label != strings.TrimSpace(cmd) {
				t.Fatalf("CommandLabel(%q) = %q, must not abbreviate non-canonical script-shaped command", cmd, label)
			}
		}
	})
}

func TestKindAsymmetryAndExhaustiveBypassesStateTable(t *testing.T) {
	t.Run("rule_kind_vs_request_kind_asymmetry", func(t *testing.T) {
		allKinds := []Kind{KindExec, KindExecElevated, KindRead, KindWrite, KindLogs}
		reqFor := func(k Kind) Request {
			switch k {
			case KindExec, KindExecElevated:
				return Request{Kind: k, Cmd: "id", Cwd: "/work"}
			case KindRead, KindWrite:
				return Request{Kind: k, Path: "/work/file.txt"}
			case KindLogs:
				return Request{Kind: k, Peer: "controller"}
			default:
				return Request{Kind: k}
			}
		}
		ruleFor := func(k Kind) Rule {
			switch k {
			case KindExec, KindExecElevated:
				return Rule{Kind: k, Pattern: "id", Scope: ScopeGlobal}
			case KindRead, KindWrite:
				return Rule{Kind: k, Pattern: "/work", Scope: ScopeDir}
			case KindLogs:
				return Rule{Kind: k, Pattern: "*", Scope: ScopeGlobal}
			default:
				return Rule{Kind: k, Pattern: "*", Scope: ScopeGlobal}
			}
		}

		// Expected allow matrix: ruleKind -> requestKind -> allowed.
		expected := map[Kind]map[Kind]bool{
			KindExec:         {KindExec: true},
			KindExecElevated: {KindExecElevated: true},
			KindRead:         {KindRead: true},
			KindWrite:        {KindRead: true, KindWrite: true}, // Write implies Read, never vice versa.
			KindLogs:         {KindLogs: true},
		}

		for _, rk := range allKinds {
			eng := &Engine{mode: ModeNormal, rules: []Rule{ruleFor(rk)}}
			for _, qk := range append(append([]Kind(nil), allKinds...), Kind("unknown")) {
				req := reqFor(qk)
				want := expected[rk][qk]
				if got := eng.Allowed(req); got != want {
					t.Errorf("rule(%s) vs req(%s): Allowed = %v, want %v", rk, qk, got, want)
				}
				root, ok := eng.AllowedFileRoot(req)
				wantFileRoot := want && (qk == KindRead || qk == KindWrite)
				if ok != wantFileRoot {
					t.Errorf("rule(%s) vs req(%s): AllowedFileRoot ok = %v, want %v", rk, qk, ok, wantFileRoot)
				}
				if wantFileRoot && root != "/work" {
					t.Errorf("rule(%s) vs req(%s): AllowedFileRoot root = %q, want /work", rk, qk, root)
				}
			}
		}

		// KindLogs requires ScopeGlobal; a dir-scoped logs rule must not authorize logs.
		dirLogsEng := &Engine{mode: ModeNormal, rules: []Rule{{Kind: KindLogs, Pattern: "*", Scope: ScopeDir, Dir: "/work"}}}
		if dirLogsEng.Allowed(Request{Kind: KindLogs, Cwd: "/work"}) {
			t.Error("dir-scoped KindLogs rule unexpectedly allowed KindLogs")
		}
	})

	t.Run("bypasses_exhaustive_state_table", func(t *testing.T) {
		modes := []Mode{ModeNormal, ModeBypass, Mode(""), Mode("invalid")}
		kinds := []Kind{KindExec, KindExecElevated, KindRead, KindWrite, KindLogs}
		elevations := []bool{false, true}

		for _, m := range modes {
			e := &Engine{mode: m}
			for _, k := range kinds {
				for _, elev := range elevations {
					want := false
					if m == ModeBypass {
						if k == KindExecElevated {
							want = elev
						} else {
							want = true
						}
					}
					if got := e.Bypasses(k, elev); got != want {
						t.Errorf("Bypasses(mode=%q, kind=%q, elev=%v) = %v, want %v", m, k, elev, got, want)
					}
				}
			}
		}
	})
}
