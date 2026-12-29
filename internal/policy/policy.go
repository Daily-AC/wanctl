// Package policy implements the device-side permission engine: a Claude-Code-style
// allow-list of command rules and file roots, with per-directory or global scope
// and a normal/bypass mode. Rules are JSON-persisted in the agent config dir and
// only ever live on the controlled device.
package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"wanctl/internal/apppaths"
	"wanctl/internal/localuser"
	"wanctl/internal/protocol"
	"wanctl/internal/script"
)

// Mode controls what happens on a rule miss.
type Mode = protocol.PolicyMode

const (
	ModeNormal Mode = protocol.PolicyModeNormal // prompt for approval on a miss
	ModeBypass Mode = protocol.PolicyModeBypass // auto-allow everything (dangerous)
)

// Scope is how broadly a remembered rule applies.
type Scope string

const (
	ScopeDir    Scope = "dir"    // only within a specific directory
	ScopeGlobal Scope = "global" // anywhere
)

// Kind is the operation being authorized.
type Kind string

const (
	KindExec           Kind = "exec"
	KindRead           Kind = "read"
	KindWrite          Kind = "write"
	KindLogs           Kind = "logs"
	KindNetworkConnect Kind = protocol.NetworkConnect

	// KindExecElevated runs through an elevation channel (root/adbd); kept distinct
	// from KindExec so plain rules never authorize elevated runs and bypass requires
	// elevation to be enabled as a second opt-in switch (issue #71).
	KindExecElevated Kind = "exec-elevated"
)

// Request is an operation awaiting an authorization decision.
type Request struct {
	Kind Kind
	Cmd  string // exec: the command line
	Path string // file ops: target path
	Cwd  string // exec: working directory (may be "")
	Peer string // peer fingerprint/name (for logging)
	Via  string // requested elevation channel (display only; never part of rule matching)
}

// Rule is one persisted allow-list entry.
type Rule struct {
	Kind    Kind      `json:"kind"`
	Pattern string    `json:"pattern"` // exec: command (single-command arg prefix, trailing * ok); file: directory ("" = any)
	Dir     string    `json:"dir,omitempty"`
	Scope   Scope     `json:"scope"`
	Added   time.Time `json:"added"`
}

// Decision is an approver's verdict.
type Decision struct {
	Allow    bool
	Remember bool
	Scope    Scope
}

// Engine holds the rule set and mode for a device.
type Engine struct {
	mu       sync.Mutex
	rules    []Rule
	mode     Mode
	path     string
	modePath string
	// psShell is true when this device's session shell is PowerShell, whose
	// argument binding eagerly evaluates @(...), .{...}, &{...} and backtick
	// sequences the POSIX command parser cannot see. A prefix rule must not
	// authorize a command carrying one (audit 2026-08-28, SEC-D1-02).
	psShell bool
}

// SetPowerShell records whether the device runs a PowerShell session shell, so
// prefix rules are matched conservatively against PowerShell's own evaluation
// syntax. The agent calls it once at startup from its resolved shell.
func (e *Engine) SetPowerShell(v bool) {
	e.mu.Lock()
	e.psShell = v
	e.mu.Unlock()
}

// Open loads (or initializes) the named rule file in the config dir. The mode
// argument is the requested mode: a non-empty value (an explicit --mode flag)
// wins and is remembered; an empty value falls back to the persisted mode from a
// previous run, then to ModeNormal. This is why a `bypass` set at runtime (or via
// an explicit flag) survives an agent restart instead of silently reverting.
func Open(name string, mode Mode) (*Engine, error) {
	dir, err := apppaths.ConfigDir()
	if err != nil {
		return nil, err
	}
	e := &Engine{path: filepath.Join(dir, name), modePath: filepath.Join(dir, "mode")}

	explicit := mode != ""
	if !explicit {
		mode = e.loadMode() // "" if no/invalid persisted file
	}
	if mode == "" {
		mode = ModeNormal
	}
	e.mode = mode
	if explicit {
		// An explicit --mode is a deliberate choice; record it so the next
		// flag-less restart (e.g. a keeper/service launch) keeps it.
		_ = e.saveMode()
	}

	if e.rules, err = readRules(e.path); err != nil {
		return nil, err
	}
	return e, nil
}

func readRules(path string) ([]Rule, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rules []Rule
	if err := json.Unmarshal(data, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// NetworkAllowed consults committed device rules on every check. Both a DNS
// name and its selected numeric endpoint must have independent exact rules.
// A missing or malformed file immediately invalidates existing authorizations.
func (e *Engine) NetworkAllowed(targets ...string) bool {
	return e.NetworkAllowedSince(time.Time{}, targets...)
}

// NetworkAllowedSince also rejects replacement rules, including a delete
// and re-add of the same destination between two authorization checks.
func (e *Engine) NetworkAllowedSince(since time.Time, targets ...string) bool {
	if len(targets) == 0 {
		return false
	}
	rules, err := readRules(e.path)
	if err != nil {
		return false
	}
	for _, target := range targets {
		if _, _, err := protocol.ParseTunnelTarget(target); err != nil {
			return false
		}
		ok := false
		for _, r := range rules {
			if r.Kind == KindNetworkConnect && r.Scope == ScopeGlobal && r.Dir == "" && r.Pattern == target &&
				(since.IsZero() || !r.Added.After(since)) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// loadMode reads the persisted mode, returning "" if absent or invalid.
func (e *Engine) loadMode() Mode {
	b, err := os.ReadFile(e.modePath)
	if err != nil {
		return ""
	}
	switch m := Mode(strings.TrimSpace(string(b))); m {
	case ModeNormal, ModeBypass:
		return m
	default:
		return ""
	}
}

// saveMode persists the current mode so it survives a restart.
func (e *Engine) saveMode() error {
	if e.modePath == "" {
		return nil
	}
	return os.WriteFile(e.modePath, []byte(string(e.Mode())+"\n"), 0o600)
}

// Mode reports the current mode.
func (e *Engine) Mode() Mode {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.mode
}

// SetMode changes the mode and persists it, so a runtime switch to bypass (e.g.
// from the portal toggle) outlives an agent restart.
func (e *Engine) SetMode(m Mode) {
	e.mu.Lock()
	e.mode = m
	e.mu.Unlock()
	_ = e.saveMode()
}

// Allowed reports whether a request is already permitted by some rule.
func (e *Engine) Allowed(req Request) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.rules {
		if ruleMatchesShell(r, req, e.psShell) {
			return true
		}
	}
	return false
}

// AllowedFileRoot reports the directory rule that authorizes a file request.
// The caller must bind the actual filesystem open to this root; a boolean
// policy decision followed by an unrestricted open would permit symlink escape.
func (e *Engine) AllowedFileRoot(req Request) (string, bool) {
	if req.Kind != KindRead && req.Kind != KindWrite {
		return "", false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.rules {
		if ruleMatchesShell(r, req, e.psShell) {
			return r.Pattern, true
		}
	}
	return "", false
}

// Bypasses reports whether bypass mode authorizes kind. KindExecElevated
// additionally requires elevationEnabled (two independent opt-ins).
func (e *Engine) Bypasses(kind Kind, elevationEnabled bool) bool {
	if kind == KindNetworkConnect || e.Mode() != ModeBypass {
		return false
	}
	if kind == KindExecElevated {
		return elevationEnabled
	}
	return true
}

func ruleMatches(r Rule, req Request) bool { return ruleMatchesShell(r, req, false) }

func ruleMatchesShell(r Rule, req Request, psShell bool) bool {
	switch req.Kind {
	case KindExec, KindExecElevated:
		// The rule's kind must equal the request's: an exec rule never covers
		// an elevated command, and an elevated rule never covers a plain one
		// (it would be a wider grant than the command needs).
		if r.Kind != req.Kind || !matchCommand(r.Pattern, req.Cmd, psShell) {
			return false
		}
		return r.Scope == ScopeGlobal || (r.Scope == ScopeDir && r.Dir == req.Cwd && req.Cwd != "")
	case KindRead:
		// A read is satisfied by a read OR write rule covering the path.
		return (r.Kind == KindRead || r.Kind == KindWrite) && Within(r.Pattern, req.Path)
	case KindWrite:
		return r.Kind == KindWrite && Within(r.Pattern, req.Path)
	case KindLogs:
		return r.Kind == KindLogs && r.Scope == ScopeGlobal
	}
	return false
}

// MatchCommand reports whether command c matches pattern p. Exact rules may
// contain shell operators. Prefix rules only extend a single simple command,
// so an argv prefix cannot authorize another command, a command substitution,
// or a redirection. A trailing " *" explicitly matches any argument suffix.
func MatchCommand(p, c string) bool { return matchCommand(p, c, false) }

func matchCommand(p, c string, psShell bool) bool {
	p = strings.TrimSpace(p)
	c = strings.TrimSpace(c)
	// Decide script:<interp>:<digest> rules before exact string equality so a
	// literal command named like a token cannot satisfy a script rule (#108).
	if strings.HasPrefix(p, script.CanonicalPrefix) {
		tok, ok := script.Canonical(c)
		return ok && tok == p
	}
	if c == p || p == "*" {
		return true
	}
	if !isSingleSimpleCommand(c) {
		return false
	}
	// Prefix rules never match PowerShell evaluation syntax (SEC-D1-02); exact rules still can.
	if psShell && hasPowerShellEval(c) {
		return false
	}
	if strings.HasSuffix(p, " *") {
		return strings.HasPrefix(c, p[:len(p)-1]) // keep the space before *
	}
	return strings.HasPrefix(c, p+" ")
}

// hasPowerShellEval reports whether c contains a PowerShell construct that
// evaluates code during argument binding: a subexpression @(...) or $(...), a
// call/dot-source scriptblock &{...} / .{...}, a backtick escape, or a
// statement separator inside what the POSIX parser took for one argument.
func hasPowerShellEval(c string) bool {
	for _, seq := range []string{"@(", "$(", "&{", ".{", "${", "`", ";", "|", "&"} {
		if strings.Contains(c, seq) {
			return true
		}
	}
	return false
}

func isSingleSimpleCommand(command string) bool {
	f, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(f.Stmts) != 1 {
		return false
	}
	stmt := f.Stmts[0]
	if stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown ||
		stmt.Semicolon.IsValid() || len(stmt.Redirs) != 0 {
		return false
	}
	if _, ok := stmt.Cmd.(*syntax.CallExpr); !ok {
		return false
	}
	safe := true
	syntax.Walk(stmt, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			safe = false
			return false
		}
		return safe
	})
	return safe
}

// Within reports whether path is dir or under dir. An empty dir matches any path.
func Within(dir, path string) bool {
	if dir == "" {
		return true
	}
	dir = filepath.Clean(dir)
	path = filepath.Clean(path)
	if path == dir {
		return true
	}
	prefix := dir
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(path, prefix)
}

// RuleFor builds the rule to remember for a request at the given scope.
func RuleFor(req Request, scope Scope) Rule {
	r := Rule{Kind: req.Kind, Scope: scope, Added: time.Now()}
	switch req.Kind {
	case KindExec, KindExecElevated:
		r.Pattern = CommandPattern(req.Cmd)
		if scope == ScopeDir && req.Cwd != "" {
			r.Dir = req.Cwd
		} else {
			r.Scope = ScopeGlobal // dir scope is meaningless without a cwd
		}
	case KindRead, KindWrite:
		if scope == ScopeDir {
			r.Pattern = filepath.Dir(req.Path)
		} else {
			r.Pattern = "" // any path
		}
	case KindLogs:
		r.Pattern = "*"
		r.Scope = ScopeGlobal
	}
	return r
}

// CommandPattern returns the persisted rule pattern: canonical script digest
// for -script payloads, or trimmed cmd otherwise.
func CommandPattern(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if tok, ok := script.Canonical(cmd); ok {
		return tok
	}
	return cmd
}

// CommandLabel returns the human display label (abbreviated canonical token
// derived strictly via script.Canonical, never caller text directly; #108).
func CommandLabel(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if tok, ok := script.Canonical(cmd); ok {
		return script.Short(tok)
	}
	return cmd
}

// Add appends a rule and persists.
func (e *Engine) Add(r Rule) error {
	if r.Kind == KindNetworkConnect {
		if _, _, err := protocol.ParseTunnelTarget(r.Pattern); err != nil || r.Dir != "" || r.Scope != ScopeGlobal {
			return protocol.ErrTunnelTarget
		}
	}
	if r.Kind == KindNetworkConnect || r.Added.IsZero() {
		r.Added = time.Now()
	}
	return e.update(func(rules []Rule) ([]Rule, error) { return append(rules, r), nil })
}

// List returns a copy of the rules.
func (e *Engine) List() []Rule {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.path != "" {
		if fresh, err := readRules(e.path); err == nil {
			e.rules = fresh
		}
	}
	out := make([]Rule, len(e.rules))
	copy(out, e.rules)
	return out
}

// Remove deletes the rule at a 0-based index and persists.
func (e *Engine) Remove(i int) error {
	return e.update(func(rules []Rule) ([]Rule, error) {
		if i < 0 || i >= len(rules) || i >= len(e.rules) || !sameRule(rules[i], e.rules[i]) {
			return nil, os.ErrInvalid
		}
		return append(rules[:i], rules[i+1:]...), nil
	})
}

func sameRule(a, b Rule) bool {
	return a.Kind == b.Kind && a.Pattern == b.Pattern && a.Dir == b.Dir && a.Scope == b.Scope && a.Added.Equal(b.Added)
}

// Reload while holding a cross-process lock. Otherwise an unrelated approval
// in a long-running agent could silently restore a rule removed by the CLI.
func (e *Engine) update(change func([]Rule) ([]Rule, error)) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	lock, err := os.OpenFile(e.path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := localuser.TryLockFile(lock); err != nil {
		return err
	}
	current, err := readRules(e.path)
	if err != nil {
		return err
	}
	rules, err := change(current)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(e.path), ".rules-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), e.path); err != nil {
		return err
	}
	e.rules = rules
	return nil
}
