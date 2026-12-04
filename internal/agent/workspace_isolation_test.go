package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/script"
	"wanctl/internal/server"
)

func TestWorkspaceCrossControllerIsolation(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	a, err := New(Options{RelayURL: "http://unused", Token: "wanctl_tok_isolation", Mode: policy.ModeBypass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	idA := seededIdentity(t, 0x11)
	idB := seededIdentity(t, 0x22)
	if idA.Fingerprint == idB.Fingerprint {
		t.Fatal("test setup produced identical controller fingerprints")
	}

	connA := pipeController(t, a, 0x11)
	connB := pipeController(t, a, 0x22)

	rootA := t.TempDir()
	rootB := t.TempDir()
	wsID := "w-" + strings.Repeat("a", 32)
	wsAbsent := "w-" + strings.Repeat("b", 32)

	// Controller A opens its workspace, writes a secret file, runs a completed
	// command, and starts an in-flight command so every workspace verb has live
	// state to protect.
	openReply := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      "open",
		WorkspaceID: wsID,
		Path:        rootA,
	})
	if openReply.Kind != protocol.KindWorkspace || openReply.Workspace == nil || openReply.Workspace.State != "open" {
		t.Fatalf("fpA open failed: %+v", openReply)
	}

	const secretText = "owner-only-workspace-secret"
	writeReply := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      protocol.KindFileWrite,
		WorkspaceID: wsID,
		Path:        "secret.txt",
		Content:     secretText,
	})
	if writeReply.Kind != protocol.KindFileResult {
		t.Fatalf("fpA file_write failed: %+v", writeReply)
	}

	doneReply := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      "exec",
		WorkspaceID: wsID,
		RequestID:   "req-done",
		Command:     "printf done-secret-output",
		WaitMillis:  1000,
	})
	if doneReply.Kind != protocol.KindWorkspace || doneReply.Workspace == nil {
		t.Fatalf("fpA exec req-done failed: %+v", doneReply)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !doneReply.Workspace.Done {
		if time.Now().After(deadline) {
			t.Fatalf("req-done did not finish: %+v", doneReply.Workspace)
		}
		time.Sleep(10 * time.Millisecond)
		doneReply = roundTrip(t, connA, protocol.Message{
			Kind:        protocol.KindWorkspace,
			Action:      "poll",
			WorkspaceID: wsID,
			RequestID:   "req-done",
		})
	}
	if !strings.Contains(doneReply.Workspace.Output, "done-secret-output") {
		t.Fatalf("req-done output = %q", doneReply.Workspace.Output)
	}

	runReply := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      "exec",
		WorkspaceID: wsID,
		RequestID:   "req-run",
		Command:     "sleep 30",
		WaitMillis:  0,
	})
	if runReply.Kind != protocol.KindWorkspace || runReply.Workspace == nil || runReply.Workspace.ActiveRequestID != "req-run" {
		t.Fatalf("fpA start req-run failed: %+v", runReply)
	}

	// Build a valid exec_script payload so fpB would execute if isolation failed.
	interp := script.POSIX
	interpName := "sh"
	if isPowerShell(server.DefaultShell()) {
		interp = script.PowerShell
		interpName = "powershell"
	}
	evilScript := "printf pwned > pwned-script.txt\n"
	encodedScript, err := script.Command(interp, []byte(evilScript))
	if err != nil {
		t.Fatalf("script.Command: %v", err)
	}

	assertNoLeak := func(t *testing.T, label string, msg protocol.Message) {
		t.Helper()
		if msg.Kind != protocol.KindError {
			t.Fatalf("%s: expected KindError, got %+v", label, msg)
		}
		if msg.Workspace != nil || msg.File != nil {
			t.Fatalf("%s: refused reply leaked payload: %+v", label, msg)
		}
		for _, forbidden := range []string{rootA, secretText, "done-secret-output", "req-run", "req-done", idA.Fingerprint} {
			if strings.Contains(msg.Reason, forbidden) {
				t.Fatalf("%s: error reason %q leaked %q", label, msg.Reason, forbidden)
			}
		}
	}

	// 1. fpB attempting open on fpA's workspace_id (both same root and different root).
	for name, root := range map[string]string{"same root": rootA, "different root": rootB} {
		reply := roundTrip(t, connB, protocol.Message{
			Kind:        protocol.KindWorkspace,
			Action:      "open",
			WorkspaceID: wsID,
			Path:        root,
		})
		assertNoLeak(t, "fpB open ("+name+")", reply)
	}

	// 2. For every non-open verb, compare fpB's response on fpA's real wsID against
	// a non-existent wsAbsent to prove neither existence nor state is leaked.
	attackCases := []struct {
		name string
		make func(id string) protocol.Message
	}{
		{
			name: "exec",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      "exec",
					WorkspaceID: id,
					RequestID:   "evil-exec",
					Command:     "printf pwned > pwned.txt",
					WaitMillis:  200,
				}
			},
		},
		{
			name: "exec_script",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      "exec_script",
					WorkspaceID: id,
					RequestID:   "evil-script",
					Command:     encodedScript,
					Script:      evilScript,
					Interp:      interpName,
					WaitMillis:  200,
				}
			},
		},
		{
			name: "status",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      "status",
					WorkspaceID: id,
				}
			},
		},
		{
			name: "poll",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      "poll",
					WorkspaceID: id,
					RequestID:   "req-done",
				}
			},
		},
		{
			name: "file_read",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      protocol.KindFileRead,
					WorkspaceID: id,
					Path:        "secret.txt",
				}
			},
		},
		{
			name: "file_write",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      protocol.KindFileWrite,
					WorkspaceID: id,
					Path:        "secret.txt",
					Content:     "corrupted-by-fpB",
				}
			},
		},
		{
			name: "file_edit",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      protocol.KindFileEdit,
					WorkspaceID: id,
					Path:        "secret.txt",
					Old:         secretText,
					New:         "hacked-by-fpB",
				}
			},
		},
		{
			name: "cancel",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      "cancel",
					WorkspaceID: id,
					RequestID:   "req-run",
				}
			},
		},
		{
			name: "close",
			make: func(id string) protocol.Message {
				return protocol.Message{
					Kind:        protocol.KindWorkspace,
					Action:      "close",
					WorkspaceID: id,
				}
			},
		},
	}

	for _, tc := range attackCases {
		t.Run("fpB_"+tc.name, func(t *testing.T) {
			absentReply := roundTrip(t, connB, tc.make(wsAbsent))
			targetReply := roundTrip(t, connB, tc.make(wsID))
			assertNoLeak(t, "fpB "+tc.name, targetReply)
			if targetReply.Kind != absentReply.Kind || targetReply.Reason != absentReply.Reason {
				t.Fatalf("fpB %s leaked existence/state:\n  target: %+v\n  absent: %+v", tc.name, targetReply, absentReply)
			}
		})
	}

	// Verify no side effects occurred on disk.
	if b, err := os.ReadFile(filepath.Join(rootA, "secret.txt")); err != nil || string(b) != secretText {
		t.Fatalf("secret.txt altered by fpB: err=%v content=%q", err, b)
	}
	for _, unexpected := range []string{"pwned.txt", "pwned-script.txt"} {
		if _, err := os.Stat(filepath.Join(rootA, unexpected)); !os.IsNotExist(err) {
			t.Fatalf("fpB created %s in fpA's workspace", unexpected)
		}
	}

	// Verify fpA's workspace, active job, files, and ledger are completely intact.
	statusA := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      "status",
		WorkspaceID: wsID,
	})
	if statusA.Kind != protocol.KindWorkspace || statusA.Workspace == nil || statusA.Workspace.State != "open" || statusA.Workspace.ActiveRequestID != "req-run" {
		t.Fatalf("fpA workspace harmed by fpB: %+v", statusA)
	}
	readA := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      protocol.KindFileRead,
		WorkspaceID: wsID,
		Path:        "secret.txt",
	})
	if readA.Kind != protocol.KindFileResult || readA.File == nil || readA.File.Content != secretText {
		t.Fatalf("fpA file_read after fpB attacks: %+v", readA)
	}
	cancelA := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      "cancel",
		WorkspaceID: wsID,
		RequestID:   "req-run",
	})
	if cancelA.Kind != protocol.KindWorkspace || cancelA.Workspace == nil || cancelA.Workspace.State != "invalid" {
		t.Fatalf("fpA cancel failed: %+v", cancelA)
	}
	closeA := roundTrip(t, connA, protocol.Message{
		Kind:        protocol.KindWorkspace,
		Action:      "close",
		WorkspaceID: wsID,
	})
	if closeA.Kind != protocol.KindWorkspace || closeA.Workspace == nil || closeA.Workspace.State != "closed" {
		t.Fatalf("fpA close failed: %+v", closeA)
	}
}

func TestOpenWorkspaceRejectsDifferentRootAndEnforcesMaxWorkspaces(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	a, err := New(Options{RelayURL: "http://unused", Token: "wanctl_tok_open", Mode: policy.ModeBypass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	root1 := t.TempDir()
	root2 := t.TempDir()
	fileNotDir := filepath.Join(root1, "plain.txt")
	if err := os.WriteFile(fileNotDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	wsID := func(i int) string {
		return fmt.Sprintf("w-%032x", i)
	}

	// Reject malformed IDs and bad roots before consuming slots.
	for name, m := range map[string]protocol.Message{
		"empty id":      {WorkspaceID: "", Path: root1},
		"short id":      {WorkspaceID: "w-1234", Path: root1},
		"uppercase hex": {WorkspaceID: "w-" + strings.Repeat("A", 32), Path: root1},
		"non-hex id":    {WorkspaceID: "w-" + strings.Repeat("z", 32), Path: root1},
		"relative root": {WorkspaceID: wsID(1), Path: "relative/dir"},
		"missing root":  {WorkspaceID: wsID(1), Path: filepath.Join(root1, "does-not-exist")},
		"file as root":  {WorkspaceID: wsID(1), Path: fileNotDir},
	} {
		if _, err := a.openWorkspace("fpA", m); err == nil {
			t.Errorf("openWorkspace accepted %s", name)
		}
	}

	// Open first workspace and verify idempotent reopen vs different-root refusal.
	w0, err := a.openWorkspace("fpA", protocol.Message{WorkspaceID: wsID(0), Path: root1})
	if err != nil {
		t.Fatalf("open w0: %v", err)
	}
	w0Again, err := a.openWorkspace("fpA", protocol.Message{WorkspaceID: wsID(0), Path: root1 + string(filepath.Separator) + "."})
	if err != nil {
		t.Fatalf("idempotent reopen failed: %v", err)
	}
	if w0Again != w0 {
		t.Fatal("idempotent reopen created a different workspace instance")
	}
	if _, err := a.openWorkspace("fpA", protocol.Message{WorkspaceID: wsID(0), Path: root2}); err == nil {
		t.Fatal("openWorkspace accepted same workspace_id with different root")
	}
	if w0.root != filepath.Clean(root1) {
		t.Fatalf("failed reopen mutated root to %q", w0.root)
	}

	// Fill remaining slots up to maxWorkspaces (16 total).
	for i := 1; i < maxWorkspaces; i++ {
		if _, err := a.openWorkspace("fpA", protocol.Message{WorkspaceID: wsID(i), Path: root1}); err != nil {
			t.Fatalf("open workspace %d/%d failed: %v", i+1, maxWorkspaces, err)
		}
	}

	// 17th workspace MUST be rejected for both same controller and another controller.
	for _, owner := range []string{"fpA", "fpB"} {
		_, err := a.openWorkspace(owner, protocol.Message{WorkspaceID: wsID(maxWorkspaces), Path: root1})
		if err == nil {
			t.Fatalf("openWorkspace accepted 17th workspace for %s (maxWorkspaces=%d)", owner, maxWorkspaces)
		}
		if !strings.Contains(err.Error(), "workspace limit reached") {
			t.Fatalf("unexpected 17th workspace error for %s: %v", owner, err)
		}
	}

	// Existing workspace can still be idempotently reopened while at the cap.
	if w, err := a.openWorkspace("fpA", protocol.Message{WorkspaceID: wsID(0), Path: root1}); err != nil || w != w0 {
		t.Fatalf("idempotent reopen at cap failed: w=%v err=%v", w, err)
	}

	// Explicitly closing one workspace frees a slot.
	w0.stop()
	a.workspaceMu.Lock()
	delete(a.workspaces, w0.id)
	a.workspaceMu.Unlock()
	if _, err := a.openWorkspace("fpB", protocol.Message{WorkspaceID: wsID(maxWorkspaces), Path: root2}); err != nil {
		t.Fatalf("open after freeing slot failed: %v", err)
	}
}

func TestWorkspaceReserveConflictOnAlteredInputs(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	a, err := New(Options{RelayURL: "http://unused", Token: "wanctl_tok_reserve", Mode: policy.ModeBypass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	w, err := a.openWorkspace("fpA", protocol.Message{WorkspaceID: "w-" + strings.Repeat("1", 32), Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	orig := protocol.Message{
		RequestID: "req-idem-1",
		Command:   "echo original",
		Cwd:       "subdir",
		Script:    "echo original\n",
		Interp:    "sh",
	}
	fresh, err := w.reserve(orig)
	if err != nil || !fresh {
		t.Fatalf("initial reserve: fresh=%v err=%v", fresh, err)
	}

	checkConflicts := func(phase string) {
		t.Helper()
		// Exact duplicate must deduplicate cleanly (fresh == false, err == nil).
		if dupFresh, err := w.reserve(orig); err != nil || dupFresh {
			t.Fatalf("%s exact duplicate: fresh=%v err=%v", phase, dupFresh, err)
		}
		mutations := []struct {
			field string
			mut   func(protocol.Message) protocol.Message
		}{
			{"Command", func(m protocol.Message) protocol.Message { m.Command = "echo tampered"; return m }},
			{"Cwd", func(m protocol.Message) protocol.Message { m.Cwd = "otherdir"; return m }},
			{"Script", func(m protocol.Message) protocol.Message { m.Script = "echo tampered\n"; return m }},
			{"Interp", func(m protocol.Message) protocol.Message { m.Interp = "powershell"; return m }},
		}
		for _, tc := range mutations {
			gotFresh, err := w.reserve(tc.mut(orig))
			if err == nil || gotFresh {
				t.Errorf("%s altered %s accepted: fresh=%v err=%v", phase, tc.field, gotFresh, err)
				continue
			}
			if !strings.Contains(err.Error(), "conflict") {
				t.Errorf("%s altered %s error = %v, want conflict", phase, tc.field, err)
			}
		}
		// Original ledger entry must remain unaltered.
		w.mu.Lock()
		j := w.jobs[orig.RequestID]
		w.mu.Unlock()
		if j == nil || j.command != orig.Command || j.cwd != orig.Cwd || j.script != orig.Script || j.interp != orig.Interp {
			t.Fatalf("%s ledger entry mutated: %+v", phase, j)
		}
	}

	checkConflicts("while-active")

	w.mu.Lock()
	w.finishLocked(orig.RequestID, 0, nil)
	w.mu.Unlock()

	checkConflicts("after-finished")
}

func TestWorkspaceReserveRejectsMaxWorkspaceInputOverflow(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	a, err := New(Options{RelayURL: "http://unused", Token: "wanctl_tok_input", Mode: policy.ModeBypass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	w, err := a.openWorkspace("fpA", protocol.Message{WorkspaceID: "w-" + strings.Repeat("2", 32), Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Single command exceeding maxWorkspaceInput (1 MiB + 1 byte) must fail without
	// consuming active slot or input budget.
	tooBig := protocol.Message{
		RequestID: "too-big",
		Command:   strings.Repeat("a", maxWorkspaceInput+1),
	}
	if fresh, err := w.reserve(tooBig); err == nil || fresh {
		t.Fatalf("reserve accepted single command over maxWorkspaceInput: fresh=%v err=%v", fresh, err)
	}
	w.mu.Lock()
	if w.active != "" || len(w.jobs) != 0 || w.inputBytes != 0 {
		w.mu.Unlock()
		t.Fatalf("failed oversized reserve dirtied state: active=%q jobs=%d inputBytes=%d", w.active, len(w.jobs), w.inputBytes)
	}
	w.mu.Unlock()

	// Fill to exact 1 MiB across Command + Cwd + Script over two requests.
	req1 := protocol.Message{
		RequestID: "fill-1",
		Command:   strings.Repeat("c", maxWorkspaceInput-200),
		Cwd:       strings.Repeat("d", 100),
	}
	if fresh, err := w.reserve(req1); err != nil || !fresh {
		t.Fatalf("reserve fill-1: fresh=%v err=%v", fresh, err)
	}
	w.mu.Lock()
	w.finishLocked(req1.RequestID, 0, nil)
	w.mu.Unlock()

	// Attempting 101 bytes (pushing total to maxWorkspaceInput+1) must fail across
	// each input contributor (Command, Cwd, Script).
	for name, msg := range map[string]protocol.Message{
		"command overflow": {RequestID: "over-cmd", Command: strings.Repeat("x", 101)},
		"cwd overflow":     {RequestID: "over-cwd", Command: "x", Cwd: strings.Repeat("y", 100)},
		"script overflow":  {RequestID: "over-scr", Command: "x", Script: strings.Repeat("z", 100)},
	} {
		if fresh, err := w.reserve(msg); err == nil || fresh {
			t.Errorf("%s accepted past 1 MiB cap: fresh=%v err=%v", name, fresh, err)
		}
	}

	// Exact remaining 100 bytes succeeds.
	req2 := protocol.Message{
		RequestID: "fill-2",
		Command:   strings.Repeat("e", 40),
		Cwd:       strings.Repeat("f", 20),
		Script:    strings.Repeat("g", 40),
	}
	if fresh, err := w.reserve(req2); err != nil || !fresh {
		t.Fatalf("reserve exact boundary fill-2: fresh=%v err=%v", fresh, err)
	}
	w.mu.Lock()
	w.finishLocked(req2.RequestID, 0, nil)
	gotBytes := w.inputBytes
	w.mu.Unlock()
	if gotBytes != maxWorkspaceInput {
		t.Fatalf("inputBytes = %d, want exact %d", gotBytes, maxWorkspaceInput)
	}

	// Any further 1-byte new command is rejected.
	if fresh, err := w.reserve(protocol.Message{RequestID: "one-more", Command: "x"}); err == nil || fresh {
		t.Fatalf("reserve accepted 1 byte past exact 1 MiB cap: fresh=%v err=%v", fresh, err)
	}

	// Deduplication of an already-recorded request still succeeds at cap.
	if fresh, err := w.reserve(req1); err != nil || fresh {
		t.Fatalf("full input ledger lost deduplication: fresh=%v err=%v", fresh, err)
	}
}
