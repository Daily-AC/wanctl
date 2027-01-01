package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/protocol"
)

// Every test in this file is one of the ways a lossy filter can hide the thing
// the model needed. They are regression tests in the literal sense: each one
// reproduced a real wrong answer before the rule it now pins existed.
func TestCondenseKeepsAFailedRedraw(t *testing.T) {
	in := "ERROR: checksum mismatch\rretrying\r100%\n"
	got := condenseOutput(in, 1, "make verify")
	for _, want := range []string{"ERROR: checksum mismatch", "retrying", "100%"} {
		if !strings.Contains(got, want) {
			t.Errorf("dropped %q from a failed redraw: %q", want, got)
		}
	}
}

func TestCondenseFoldsOnlyAProgressRedraw(t *testing.T) {
	in := "embedding:   0%|          | 0/400 [00:00<?, ?it/s]\r" +
		"embedding:  50%|#####     | 200/400 [00:02<00:02, 82.00it/s]\r" +
		"embedding: 100%|##########| 400/400 [00:04<00:00, 82.42it/s]\r\n"
	got := condenseOutput(in, 0, "python train.py")
	if !strings.Contains(got, "100%") || !strings.Contains(got, "last of 3 redraws") {
		t.Fatalf("progress bar not folded with a count: %q", got)
	}
	if strings.Count(got, "embedding:") != 1 {
		t.Fatalf("earlier progress frames survived: %q", got)
	}
}

// A log line that starts with PASS is not a jest result. The command says the
// producer is a test runner; the row still has to match the grammar.
func TestCondenseKeepsALogLineThatStartsWithPass(t *testing.T) {
	in := strings.Repeat("PASS quota check: ERROR missing policy\n", 8) + "FAILED\n"
	got := condenseOutput(in, 1, "go test ./...")
	// The row is a log line, not a jest result, so no test fold may claim it...
	if strings.Contains(got, "passing tests omitted") {
		t.Fatalf("an error log line was folded as a passing test: %q", got)
	}
	// ...and the only fold allowed is the one that names the line and its count.
	for _, want := range []string{"PASS quota check: ERROR missing policy", "repeated 7 more times", "FAILED"} {
		if !strings.Contains(got, want) {
			t.Errorf("dropped %q: %q", want, got)
		}
	}
}

// `=== RUN` is a test starting, not a test passing: its verdict arrives on the
// result line that names it. Go prints RUN for a test whose output follows, and
// for the parallel tests whose lines are interleaved.
func TestCondenseKeepsGoRunLinesWithoutAPassVerdict(t *testing.T) {
	in := "=== RUN   TestA\n=== PAUSE TestA\n=== CONT  TestA\n=== RUN   TestB\n" +
		"    b_test.go:12: setup failed\n--- FAIL: TestB (0.01s)\nFAIL\n"
	got := condenseOutput(in, 1, "go test -v ./...")
	if strings.Contains(got, "omitted") {
		t.Fatalf("unfinished or failing tests were folded: %q", got)
	}
	for _, want := range []string{"=== RUN   TestA", "=== RUN   TestB", "b_test.go:12: setup failed", "--- FAIL: TestB"} {
		if !strings.Contains(got, want) {
			t.Errorf("dropped %q: %q", want, got)
		}
	}
}

func TestCondenseFoldsPassingGoTestsOnly(t *testing.T) {
	in := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n" +
		"=== RUN   TestB\n    b_test.go:9: log for B\n--- PASS: TestB (0.00s)\n" +
		"=== RUN   TestC\n    c_test.go:3: want 1, got 2\n--- FAIL: TestC (0.00s)\n" +
		"FAIL\nFAIL\tpkg\t0.02s\n"
	got := condenseOutput(in, 1, "go test -v ./pkg")

	for _, gone := range []string{"TestA", "log for B"} {
		if strings.Contains(got, gone) {
			t.Errorf("passing test %q survived folding: %q", gone, got)
		}
	}
	if !strings.Contains(got, "[... 2 passing tests omitted ...]") {
		t.Errorf("fold did not say how many tests it took: %q", got)
	}
	for _, kept := range []string{"=== RUN   TestC", "c_test.go:3: want 1, got 2", "--- FAIL: TestC", "FAIL\tpkg\t0.02s"} {
		if !strings.Contains(got, kept) {
			t.Errorf("dropped the failing test's %q: %q", kept, got)
		}
	}
}

// A run that passed is the answer to "what ran": it is never folded.
func TestCondenseLeavesAPassingRunWhole(t *testing.T) {
	in := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestB\n--- PASS: TestB (0.00s)\nPASS\nok  \tpkg\t0.02s\n"
	if got := condenseOutput(in, 0, "go test -v ./pkg"); got != in {
		t.Fatalf("a passing run was condensed:\n%q\nwant\n%q", got, in)
	}
}

// A control sequence whose terminator fell past a truncation boundary must not
// be allowed to run on into what wanctl printed after it.
func TestCondenseKeepsTheNoticesAwkwardEscapesWouldEat(t *testing.T) {
	for _, opener := range []string{"\x1b]0;npm install", "\x1bP1;2|", "\x1b[38;5;196"} {
		for _, closer := range []string{"\x07", "\x1b\\", "m"} {
			in := "building..." + opener + "\n" +
				"[output truncated: showing last 49152 of 98304 bytes; full output at /tmp/spill.log on the device, kept for 1h — read it with wanctl_read or grep it with wanctl_exec]\n" +
				"line one\n" + closer + "line two\ndone\n"
			got := condenseOutput(in, 0, "npm install")
			for _, want := range []string{"[output truncated: showing last 49152 of 98304 bytes", "/tmp/spill.log", "line one", "line two"} {
				if !strings.Contains(got, want) {
					t.Errorf("opener %q closer %q: dropped %q from %q", opener, closer, want, got)
				}
			}
		}
	}
}

// The last line of a poll page is a write in progress; its remainder arrives in
// the next page. Folding it would answer with a line that never existed.
func TestCondenseKeepsAPartialLastLine(t *testing.T) {
	in := strings.Repeat("chunk-a\n", 5) + "chunk-a"
	if got := condenseOutput(in, 0, ""); got != in {
		t.Fatalf("a partial last line was folded:\n%q\nwant\n%q", got, in)
	}
}

// A fold that costs more than it saves is not a fold.
func TestCondenseNeverGrowsOutput(t *testing.T) {
	for _, in := range []string{
		"ok\nok\nok\nok\n",
		"ok\nok\nok\n",
		"x\nx\nx\nx\nx\n",
		"a\nb\nc\n",
		"",
		"\n",
		"one line",
	} {
		if got := condenseOutput(in, 0, ""); len(got) > len(in) {
			t.Errorf("%q grew from %d to %d bytes: %q", in, len(in), len(got), got)
		}
	}
}

// An unrecognised producer gets the lossless pass and nothing else: an agent
// that cannot tell what wrote the output cannot fold it.
func TestCondenseFailsOpenOnAnUnknownCommand(t *testing.T) {
	in := "=== RUN   TestA\n--- PASS: TestA (0.00s)\nwaiting\nwaiting\nwaiting\nwaiting\n"
	got := condenseOutput(in, 1, "make test")
	if !strings.Contains(got, "=== RUN   TestA") || !strings.Contains(got, "--- PASS: TestA") {
		t.Fatalf("an unknown producer was folded: %q", got)
	}
}

func TestCondenseStripsColourEverywhere(t *testing.T) {
	in := "\x1b[32mPASS\x1b[0m\n\x1b[2m0.6s\x1b[22m\n"
	got := condenseOutput(in, 0, "")
	if !strings.Contains(got, "PASS") || strings.Contains(got, "\x1b") {
		t.Fatalf("colour did not come off cleanly: %q", got)
	}
}

func TestCondenseFoldsCargoAndJsPassRows(t *testing.T) {
	cargo := "running 4 tests\ntest a ... ok\ntest b ... ok\ntest c ... ok\ntest d ... FAILED\n\ntest result: FAILED. 3 passed; 1 failed\n"
	got := condenseOutput(cargo, 101, "cargo test")
	if !strings.Contains(got, "[... 3 passing tests omitted ...]") || !strings.Contains(got, "test d ... FAILED") ||
		!strings.Contains(got, "test result: FAILED. 3 passed; 1 failed") {
		t.Fatalf("cargo folding lost or kept the wrong rows: %q", got)
	}

	js := "(pass) adds one [0.1ms]\n(pass) adds two [0.1ms]\n(pass) adds three [0.1ms]\n(fail) divides by zero [0.2ms]\n\n 3 pass\n 1 fail\n"
	got = condenseOutput(js, 1, "bun test")
	if !strings.Contains(got, "[... 3 passing tests omitted ...]") || !strings.Contains(got, "(fail) divides by zero") ||
		!strings.Contains(got, "1 fail") {
		t.Fatalf("js folding lost or kept the wrong rows: %q", got)
	}
}

func TestCondenseFoldsARepeatedPollLine(t *testing.T) {
	in := strings.Repeat("waiting for 127.0.0.1:59999 ...\n", 30) + "gave up after 30 tries\n"
	got := condenseOutput(in, 1, "./wait-for-port")
	if !strings.Contains(got, "[... previous line repeated 29 more times ...]") {
		t.Fatalf("a poll loop was not folded with a count: %q", got)
	}
	if !strings.Contains(got, "gave up after 30 tries") {
		t.Fatalf("the line after the loop was lost: %q", got)
	}
	if len(got) > 200 {
		t.Fatalf("poll loop still costs %d bytes", len(got))
	}
}

func TestProducerOf(t *testing.T) {
	for command, want := range map[string]producer{
		"go test -v ./internal/server/": prodGoTest,
		"cd x && go test ./...":         prodGoTest,
		"cargo test --all":              prodCargoTest,
		"bun test":                      prodJSTest,
		"npx vitest run":                prodJSTest,
		"python -m pytest -q":           prodPytest,
		"make verify":                   prodUnknown,
		"./scripts/wait-for-port":       prodUnknown,
	} {
		if got := producerOf(command); got != want {
			t.Errorf("producerOf(%q) = %v, want %v", command, got, want)
		}
	}
}

func TestCondenseIsIdempotentEnough(t *testing.T) {
	in := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestB\n--- PASS: TestB (0.00s)\n=== RUN   TestC\n--- FAIL: TestC (0.00s)\n"
	once := condenseOutput(in, 1, "go test -v ./pkg")
	twice := condenseOutput(once, 1, "go test -v ./pkg")
	if once != twice {
		t.Fatalf("second pass changed the output:\n%q\n%q", once, twice)
	}
	if !strings.Contains(once, "--- FAIL: TestC") {
		t.Fatalf("failure lost: %q", once)
	}
}

// The notice is written by the keeper that truncates the stream, and it sits
// between the kept head and the kept tail. A control sequence left open at the
// truncation boundary — its terminator arrives in the tail — is the one case
// where a condenser can delete the sentence that says how to read the rest.
func TestCondenseKeepsTheKeepersTruncationNotice(t *testing.T) {
	for _, tc := range []struct{ name, opener, closer string }{
		{"OSC", "\x1b]0;build", "\x07"},
		{"DCS", "\x1bP1;2|", "\x1b\\"},
		{"CSI", "\x1b[38;5;196", "m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload strings.Builder
			payload.WriteString(strings.Repeat("h", clampHead-len(tc.opener)))
			payload.WriteString(tc.opener)
			for payload.Len() < 200<<10 {
				payload.WriteString("line of build output\n")
			}
			payload.WriteString(tc.closer)
			payload.WriteString("after the gap\n")

			k := keepEnds()
			k.Write([]byte(payload.String()))
			text := k.clampText()
			if !strings.Contains(text, "wanctl truncated") {
				t.Fatal("the keeper did not truncate; the fixture is wrong")
			}
			got := condenseOutput(text, 1, "npm install")
			for _, want := range []string{"wanctl truncated", "Re-run with a tighter filter", "after the gap"} {
				if !strings.Contains(got, want) {
					t.Fatalf("dropped %q from a truncated stream", want)
				}
			}
		})
	}
}

// Regression tests for foldGoTest: a passing test's closing result line ends
// its block immediately, so an interleaved parallel failure, a trailing panic,
// or an unfinished parent with a passing subtest is never folded away.
func TestCondenseGoTestNeverSwallowsSubsequentFailureOrPanic(t *testing.T) {
	t.Run("interleaved parallel failure after passing test", func(t *testing.T) {
		in := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n--- FAIL: TestOther (0.01s)\nFAIL\n"
		got := condenseOutput(in, 1, "go test -v ./...")
		if !strings.Contains(got, "--- FAIL: TestOther (0.01s)") {
			t.Fatalf("swallowed interleaved failure line: %q", got)
		}
	})

	t.Run("panic and FAIL summary after passing tests", func(t *testing.T) {
		in := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n" +
			"=== RUN   TestB\n--- PASS: TestB (0.00s)\n" +
			"panic: runtime error: nil pointer dereference\n" +
			"goroutine 1 [running]:\n" +
			"FAIL\twanctl/internal/mcp\t0.10s\n"
		got := condenseOutput(in, 2, "go test -v ./internal/mcp")
		for _, want := range []string{
			"[... 2 passing tests omitted ...]",
			"panic: runtime error: nil pointer dereference",
			"goroutine 1 [running]:",
			"FAIL\twanctl/internal/mcp\t0.10s",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q from output: %q", want, got)
			}
		}
	})

	t.Run("passing subtest does not fold unfinished parent that panics", func(t *testing.T) {
		in := "=== RUN   TestPrev\n--- PASS: TestPrev (0.00s)\n" +
			"=== RUN   TestParent\n" +
			"=== RUN   TestParent/sub1\n" +
			"--- PASS: TestParent/sub1 (0.00s)\n" +
			"=== RUN   TestParent/sub2\n" +
			"panic: boom in sub2\n" +
			"FAIL\twanctl/internal/mcp\t0.05s\n"
		got := condenseOutput(in, 2, "go test -v ./internal/mcp")
		if strings.Contains(got, "passing tests omitted") {
			t.Fatalf("folded unfinished parent test: %q", got)
		}
		for _, want := range []string{"=== RUN   TestParent", "=== RUN   TestParent/sub2", "panic: boom in sub2"} {
			if !strings.Contains(got, want) {
				t.Fatalf("dropped %q: %q", want, got)
			}
		}
	})
}

func TestCondenseGoTestKeepsSkippedSubtestAndProtectedNotice(t *testing.T) {
	t.Run("passing parent with skipped subtest keeps skip reason", func(t *testing.T) {
		in := "=== RUN   TestA\n" +
			"=== RUN   TestA/sub1\n" +
			"    a_test.go:5: skipped on darwin\n" +
			"--- SKIP: TestA/sub1 (0.00s)\n" +
			"--- PASS: TestA (0.00s)\n" +
			"=== RUN   TestB\n--- PASS: TestB (0.00s)\n" +
			"=== RUN   TestC\n--- FAIL: TestC (0.00s)\n"
		got := condenseOutput(in, 1, "go test -v ./...")
		for _, want := range []string{"skipped on darwin", "--- SKIP: TestA/sub1", "--- FAIL: TestC"} {
			if !strings.Contains(got, want) {
				t.Fatalf("dropped %q: %q", want, got)
			}
		}
	})

	t.Run("truncation notice inside a RUN block is never folded", func(t *testing.T) {
		in := "=== RUN   TestA\n" +
			"[... wanctl truncated 50000 bytes (99152 total); showing first 8192 + last 40960. Re-run with a tighter filter ...]\n" +
			"--- PASS: TestA (0.00s)\n" +
			"=== RUN   TestB\n--- PASS: TestB (0.00s)\n" +
			"=== RUN   TestC\n--- FAIL: TestC (0.00s)\n"
		got := condenseOutput(in, 1, "go test -v ./...")
		if !strings.Contains(got, "wanctl truncated 50000 bytes") {
			t.Fatalf("dropped wanctl truncation notice inside RUN block: %q", got)
		}
	})
}

func TestCondenseGoPackageOKDoesNotFoldArbitraryOKLogs(t *testing.T) {
	logs := "ok step one\nok step two\nok step three\nFAIL\twanctl/pkg\t0.05s\n"
	got := condenseOutput(logs, 1, "go test ./...")
	if strings.Contains(got, "passing tests omitted") {
		t.Fatalf("arbitrary log lines starting with ok were folded as passing packages: %q", got)
	}
	for _, want := range []string{"ok step one", "ok step two", "ok step three", "FAIL\twanctl/pkg\t0.05s"} {
		if !strings.Contains(got, want) {
			t.Fatalf("dropped %q: %q", want, got)
		}
	}

	pkgs := "ok  \twanctl/internal/a\t0.012s\nok  \twanctl/internal/b\t(cached)\nFAIL\twanctl/internal/c\t0.045s\n"
	got = condenseOutput(pkgs, 1, "go test ./...")
	if !strings.Contains(got, "[... 2 passing tests omitted ...]") || !strings.Contains(got, "FAIL\twanctl/internal/c\t0.045s") {
		t.Fatalf("real go package ok lines were not folded properly: %q", got)
	}
}

func TestCondenseKeepsTailAndWorkspaceTruncationNotices(t *testing.T) {
	k := keepTail()
	payload := strings.Repeat("\x1b[32mline of noisy build output\x1b[0m\n", 4000) + "ERROR: build failed\n"
	k.Write([]byte(payload))
	tail := k.tailText(client.ExecOutcome{
		SpillPath:  "/tmp/wanctl-spill.log",
		SpillBytes: int64(len(payload)),
		SpillKept:  65536,
	})
	got := condenseOutput(tail, 1, "go test ./...")
	for _, want := range []string{
		"output truncated: showing last",
		"the device kept the FIRST 65536 bytes",
		"/tmp/wanctl-spill.log",
		"ERROR: build failed",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("tailText notice lost %q: %q", want, got)
		}
	}

	wsSkip := "head\x1b]0;unterminated\n" +
		"[... 12345 bytes skipped; poll with offset=8192 to read from there ...]\n" +
		"[... 12345 bytes skipped; poll with offset=8192 to read from there ...]\n" +
		"[... 12345 bytes skipped; poll with offset=8192 to read from there ...]\n" +
		"the device kept only the first 1000 of 5000 output bytes\n" +
		"the device kept only the first 1000 of 5000 output bytes\n" +
		"the device kept only the first 1000 of 5000 output bytes\n" +
		"\x07tail\n"
	got = condenseOutput(wsSkip, 1, "")
	if strings.Count(got, "12345 bytes skipped; poll with offset=8192") != 3 {
		t.Fatalf("workspace skip notice was folded or stripped: %q", got)
	}
	if strings.Count(got, "the device kept only the first 1000 of 5000 output bytes") != 3 {
		t.Fatalf("workspace truncated notice was folded or stripped: %q", got)
	}
}

func TestCondenseKeepsTailSplitCSISequenceSafe(t *testing.T) {
	// A CSI sequence split at the tailText cut leaves trailing parameters at the
	// start of the kept tail; condensing must fail open without eating real text
	// or the truncation notice.
	k := keepTail()
	var payload strings.Builder
	for payload.Len() < maxExecStream+1024 {
		payload.WriteString("\x1b[38;5;196mprogress 50%\rprogress 75%\n")
	}
	payload.WriteString("\x1b[31mFATAL: test crashed\x1b[0m\n")
	raw := payload.String()
	k.Write([]byte(raw))
	tail := k.tailText(client.ExecOutcome{SpillPath: "/tmp/tail.log", SpillBytes: int64(len(raw))})
	got := condenseOutput(tail, 1, "make test")
	for _, want := range []string{"output truncated: showing last", "/tmp/tail.log", "FATAL: test crashed"} {
		if !strings.Contains(got, want) {
			t.Fatalf("tail-split CSI lost %q", want)
		}
	}
	if strings.Contains(got, "\x1b[31m") {
		t.Fatalf("intact CSI after tail split was not stripped")
	}
}

func TestLeanOutputIsOptIn(t *testing.T) {
	const in = "\x1b[31mred\x1b[0m\n"
	for _, v := range []string{"", "0", "true", "yes"} {
		t.Setenv("WANCTL_MCP_LEAN", v)
		if got := leanOutput(in, 1, "go test ./..."); got != in {
			t.Errorf("WANCTL_MCP_LEAN=%q: leanOutput = %q, want output untouched", v, got)
		}
	}
	t.Setenv("WANCTL_MCP_LEAN", "1")
	if got := leanOutput(in, 1, "go test ./..."); got != "red\n" {
		t.Errorf("WANCTL_MCP_LEAN=1: leanOutput = %q, want %q", got, "red\n")
	}
}

// Every way a command's output reaches the model is condensed under
// WANCTL_MCP_LEAN=1 — exec, a background job's poll, and a workspace command —
// while wanctl_read stays byte-exact. Without the switch the output is
// byte-identical to main.
func TestLeanOutputOnEveryExecPath(t *testing.T) {
	h, access, target := hostedDevice(t)
	sid := openSession(t, h, access)
	dir := t.TempDir()
	script := filepath.Join(dir, "noisy.sh")
	if err := os.WriteFile(script, []byte(`printf '\033[1;32mbuilding\033[0m\n'
for i in 1 2 3 4 5 6; do
  echo "=== RUN   TestOK$i"
  echo "--- PASS: TestOK$i (0.00s)"
done
echo "=== RUN   TestBroken"
echo "    broken_test.go:9: want 1, got 2"
echo "--- FAIL: TestBroken (0.00s)"
for i in 1 2 3 4 5 6; do echo "waiting for 127.0.0.1:5432 ..."; done
printf '10%%\r60%%\r100%%\n'
exit 1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	rawFile := filepath.Join(dir, "raw.txt")
	const rawContent = "\x1b[31mkeep me\x1b[0m\n10%\r100%\n"
	if err := os.WriteFile(rawFile, []byte(rawContent), 0o644); err != nil {
		t.Fatal(err)
	}
	command := "sh " + script + " # go test ./..."
	run := func() map[string]string {
		t.Helper()
		got := map[string]string{}
		got["wanctl_exec"], _ = toolCall(t, h, access, sid, "wanctl_exec", map[string]any{"target": target, "command": command, "oneshot": true})

		const pollTimeout = 30 * time.Second
		text, isErr := toolCall(t, h, access, sid, "wanctl_exec_async", map[string]any{"target": target, "command": command})
		if isErr {
			t.Fatalf("wanctl_exec_async failed: %s", text)
		}
		job := unquoteMetadata(t, strings.TrimSpace(strings.TrimPrefix(text, "job_id: ")))
		for deadline := time.Now().Add(pollTimeout); !strings.HasPrefix(text, "state: done"); {
			if time.Now().After(deadline) {
				t.Fatalf("background job did not finish; last poll: %q", text)
			}
			text, _ = toolCall(t, h, access, sid, "wanctl_exec_poll", map[string]any{"target": target, "job_id": job})
		}
		got["wanctl_exec_poll"] = text

		text, bad := toolCall(t, h, access, sid, "wanctl_workspace", map[string]any{"action": "enter", "target": target, "root": dir})
		if bad {
			t.Fatal(text)
		}
		ref := parseWorkspaceText(t, text)["workspace"].(string)
		defer toolCall(t, h, access, sid, "wanctl_workspace", map[string]any{"action": "exit", "workspace": ref})
		text, _ = toolCall(t, h, access, sid, "wanctl_exec", map[string]any{"workspace": ref, "command": command})
		for deadline := time.Now().Add(pollTimeout); parseWorkspaceText(t, text)["done"] != true; {
			if time.Now().After(deadline) {
				t.Fatalf("workspace command did not finish; last poll: %q", text)
			}
			text, _ = toolCall(t, h, access, sid, "wanctl_exec_poll", map[string]any{"workspace": ref, "job_id": parseWorkspaceText(t, text)["request_id"]})
		}
		got["workspace"] = text
		got["wanctl_read"], _ = toolCall(t, h, access, sid, "wanctl_read", map[string]any{"target": target, "path": rawFile})
		return got
	}

	t.Setenv("WANCTL_MCP_LEAN", "")
	for path, text := range run() {
		if path == "wanctl_read" {
			if !strings.Contains(text, rawContent) {
				t.Errorf("wanctl_read without lean = %q, want raw content", text)
			}
			continue
		}
		for _, want := range []string{`\x1b[1;32mbuilding`, "--- PASS: TestOK1 (0.00s)", strings.Repeat("waiting for 127.0.0.1:5432 ...\n", 6), "10%\r60%\r100%\n"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s without WANCTL_MCP_LEAN = %q, want raw %q", path, text, want)
			}
		}
	}

	t.Setenv("WANCTL_MCP_LEAN", "1")
	got := run()
	if !strings.Contains(got["wanctl_read"], rawContent) {
		t.Errorf("wanctl_read was modified under WANCTL_MCP_LEAN=1: %q", got["wanctl_read"])
	}
	for _, path := range []string{"wanctl_exec", "wanctl_exec_poll", "workspace"} {
		text := got[path]
		if strings.Contains(text, `\x1b`) {
			t.Errorf("%s leaked ANSI escape under WANCTL_MCP_LEAN=1: %q", path, text)
		}
		for _, want := range []string{
			"building\n",
			"--- FAIL: TestBroken (0.00s)",
			"broken_test.go:9: want 1, got 2",
			"waiting for 127.0.0.1:5432 ...\n[... previous line repeated 5 more times ...]",
			"100%  (last of 3 redraws)",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s with WANCTL_MCP_LEAN=1 missing %q in:\n%s", path, want, text)
			}
		}
	}
	// wanctl_exec and workspace exec know the command is go test, so passing tests fold.
	for _, path := range []string{"wanctl_exec", "workspace"} {
		text := got[path]
		if !strings.Contains(text, "[... 6 passing tests omitted ...]") || strings.Contains(text, "TestOK1") {
			t.Errorf("%s did not fold go test passing rows under WANCTL_MCP_LEAN=1:\n%s", path, text)
		}
	}
	// wanctl_exec_poll has no command name, so it fails open on test rows.
	if !strings.Contains(got["wanctl_exec_poll"], "--- PASS: TestOK1 (0.00s)") {
		t.Errorf("wanctl_exec_poll folded test rows without knowing the producer:\n%s", got["wanctl_exec_poll"])
	}
}

func TestCondenseConcurrentSafety(t *testing.T) {
	t.Setenv("WANCTL_MCP_LEAN", "1")
	cases := []struct {
		in   string
		code int
		cmd  string
	}{
		{"\x1b[32m=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestB\n--- PASS: TestB (0.00s)\n=== RUN   TestC\n--- FAIL: TestC (0.00s)\n\x1b[0m", 1, "go test -v ./..."},
		{"test a ... ok\ntest b ... ok\ntest c ... FAILED\n", 101, "cargo test"},
		{"0%\r50%\r100%\n" + strings.Repeat("polling...\n", 12), 0, "python run.py"},
		{"a::t1 PASSED\na::t2 PASSED\na::t3 FAILED\n", 1, "pytest -v"},
		{"(pass) one\n(pass) two\n(fail) three\n", 1, "bun test"},
		{string([]byte{0xff, 0xfe}) + "\x1b]0;open\n[... wanctl truncated 10 bytes ...]\n\x07done\n", 1, "make build"},
	}
	expected := make([]string, len(cases))
	for i, tc := range cases {
		expected[i] = condenseOutput(tc.in, tc.code, tc.cmd)
	}

	const workers = 32
	const iters = 100
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				idx := (id + i) % len(cases)
				tc := cases[idx]
				got := leanOutput(tc.in, tc.code, tc.cmd)
				if got != expected[idx] {
					t.Errorf("concurrent mismatch for case %d: got %q, want %q", idx, got, expected[idx])
					return
				}
			}
		}(w)
	}
	wg.Wait()
	// Also verify workspaceText remains safe with nil/empty outputs.
	ref := client.WorkspaceRef{Target: "dev", ID: "w-1"}
	if got := workspaceText(ref, &protocol.WorkspaceResult{RequestID: "r-1", Done: true, Code: 0, Output: "\x1b[0m"}); got == "" {
		t.Fatal("workspaceText returned empty string")
	}
}
