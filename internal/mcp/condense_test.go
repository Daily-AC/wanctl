package mcp

import (
	"strings"
	"testing"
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
