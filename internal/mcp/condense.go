package mcp

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// This file condenses command output for a model, under three rules taken from
// what makes a filter like this safe to run unattended:
//
//  1. Fail open. A producer this file does not recognise, and any line it does
//     not fully understand, is returned unchanged. Only the lossless pass —
//     dropping escape sequences a terminal acts on rather than shows — runs on
//     everything.
//  2. Only fold a producer's own grammar. Rows of passing tests are folded
//     only when the command says it is a test runner, the rows match that
//     runner's pass syntax, the tests have a result line to pair them with,
//     and the run failed. A log line that happens to start with PASS, or a
//     `=== RUN` whose test has not reported yet, is not a pass.
//  3. Say what was taken, and never cost more. Every fold is a line naming the
//     count, folds that would not make the text shorter are not made, and a
//     line that carries a failure word is never folded away at all.
//
// Nothing here is allowed to touch what wanctl itself appends to the output —
// the truncation notice and the device-copy note. Escape sequences that would
// span those notices (an OSC or DCS whose terminator was cut off by the byte
// cap) are refused by the pattern below, and the notices' own lines are
// protected from every fold.

// Named thresholds for output condensation:
//   - maxBoundedEscapePayload caps OSC/DCS/APC payloads so an unterminated
//     escape before a truncation boundary cannot swallow following output.
//   - minPassingTestsToFold avoids replacing a single passing test with a
//     longer placeholder line.
//   - minRepeatedLinesToFold avoids folding two identical lines where the fold
//     notice would add noise or bytes.
const (
	maxBoundedEscapePayload = 1000
	minPassingTestsToFold   = 2
	minRepeatedLinesToFold  = 3
)

// escapeSequence matches what a terminal acts on rather than shows: CSI
// (colour, cursor, erase), OSC (titles, hyperlinks), DCS/SOS/PM/APC strings,
// charset designations and the two-byte escapes. Every alternative stops at a
// newline and is length-bounded: a sequence cannot legitimately contain one,
// and one that appears to (its terminator fell past a truncation boundary) must
// not be allowed to swallow the notice printed after it.
var escapeSequence = regexp.MustCompile(fmt.Sprintf(
	`\x1b(?:\[[0-?]*[ -/]*[@-~]`+
		`|\][^\x07\x1b\n]{0,%d}(?:\x07|\x1b\\)`+
		`|[PX^_][^\x1b\n]{0,%d}\x1b\\`+
		`|[()][0-9A-Za-z]`+
		`|[78=>DEHMc])`,
	maxBoundedEscapePayload, maxBoundedEscapePayload))

// progressFrame matches a redrawn frame that reports progress and nothing else:
// a tqdm/rich bar, a `done/total` counter, an ffmpeg encode line.
var progressFrame = regexp.MustCompile(`\d{1,3}%|\b\d+/\d+\b|\[\d+:\d+<|\bframe=\s*\d+|\bit/s\b|\b[0-9.]+ ?[kKMGT]i?B/s\b`)

// signalWord marks a line or frame that carries a diagnosis. Such text is never
// dropped by any fold here: it is the reason the model ran the command.
var signalWord = regexp.MustCompile(`(?i)\b(?:errors?|fail(?:ed|s|ure)?|panics?|fatal|denied|refused|forbidden|traceback|assert(?:ion)?|exception|mismatch|corrupt(?:ed)?|invalid|unable|warnings?)\b`)

// protectedLine marks text wanctl itself appended, which no fold may touch.
var protectedLine = regexp.MustCompile(`(?i)wanctl truncated|output truncated: showing last|bytes skipped; poll with offset=|the device kept (?:only )?the first|the device could not keep|the device did not keep`)

// Producer grammars. Each pattern is the pass row a specified runner prints and
// nothing else; see the file comment for why bare PASS/ok/test prefixes are not
// enough.
var (
	goTestRunStart = regexp.MustCompile(`^=== RUN\s+(\S+)`)
	goTestControl  = regexp.MustCompile(`^=== (?:RUN|PAUSE|CONT)\s+(\S+)`)
	goTestResult   = regexp.MustCompile(`^\s*--- (PASS|FAIL|SKIP|BENCH): (\S+)`)
	goPackageOK    = regexp.MustCompile(`^ok\s+\S+\s+(?:\d+(?:\.\d+)?s|\(cached\))(?:\s|$)`)
	cargoTestOK    = regexp.MustCompile(`^test\s+.+\s\.\.\.\sok$`)
	jsTestPass     = regexp.MustCompile(`^(?:\(pass\)|✓|✔|√)\s`)
	pytestPassed   = regexp.MustCompile(`^\S+::\S+\s+PASSED\b`)
)

type producer int

const (
	prodUnknown producer = iota
	prodGoTest
	prodCargoTest
	prodJSTest
	prodPytest
)

// producerOf reads the command a caller ran, which is the one piece of context
// a generic output filter cannot have. Anything not named here is unknown and
// gets the lossless pass only.
//
// The patterns are anchored on a command boundary rather than matched as
// substrings: "cargo test" contains "go test", and reading it as Go's runner
// would fold cargo's rows by the wrong grammar.
var (
	goTestCommand = regexp.MustCompile(`(?:^|[\s;&|(])go\s+test\b|(?:^|\s)gotestsum\b`)
	cargoCommand  = regexp.MustCompile(`(?:^|[\s;&|(])cargo\s+(?:test|nextest)\b`)
	jsTestCommand = regexp.MustCompile(`(?:^|[\s;&|(])(?:npx\s+)?(?:vitest|jest|mocha)\b|(?:^|[\s;&|(])(?:bun|npm|pnpm|yarn)\s+(?:run\s+)?test\b|--test\b`)
	pytestCommand = regexp.MustCompile(`(?:^|[\s;&|(])(?:pytest|py\.test)\b|python[0-9.]*\s+-m\s+pytest\b`)
)

func producerOf(command string) producer {
	c := strings.ToLower(command)
	switch {
	case cargoCommand.MatchString(c):
		return prodCargoTest
	case jsTestCommand.MatchString(c):
		return prodJSTest
	case pytestCommand.MatchString(c):
		return prodPytest
	case goTestCommand.MatchString(c):
		return prodGoTest
	}
	return prodUnknown
}

// leanOutput is a command's output as the model receives it. Unless the
// operator set WANCTL_MCP_LEAN=1 that is exactly what the device sent; with it,
// the output is condensed first (see condenseOutput). The switch is read on
// every call, like WANCTL_MCP_ALLOW_UNSAFE_TRUST_SERVER.
//
// code is the command's exit status, and 0 for output of a command that is
// still running: there is no failure yet to read it for. command is what the
// caller ran — the one piece of context a generic output filter cannot have,
// and what decides whether a runner's pass rows may be folded at all.
func leanOutput(s string, code int, command string) string {
	if s == "" || os.Getenv("WANCTL_MCP_LEAN") != "1" {
		return s
	}
	return condenseOutput(s, code, command)
}

// condenseOutput returns a command's output with escape sequences removed and,
// when the output is long enough to be worth it and the command is one it knows,
// its noise folded away. Exit code and command are what decide whether folding
// is safe at all: a run that passed is left whole, because then what ran is the
// answer, and an unrecognised command is only ever stripped of escapes.
func condenseOutput(s string, code int, command string) string {
	if s == "" {
		return s
	}
	clean := escapeSequence.ReplaceAllString(s, "")
	if clean == "" {
		return clean
	}
	hadFinalNewline := strings.HasSuffix(clean, "\n")
	lines := collapseRedraws(strings.Split(strings.TrimSuffix(clean, "\n"), "\n"))
	lines = foldProducer(lines, code, producerOf(command))
	lines = collapseRepeats(lines, !hadFinalNewline)
	out := strings.Join(lines, "\n") + "\n"
	if !hadFinalNewline {
		out = strings.TrimSuffix(out, "\n")
	}
	// Never hand back something longer than the lossless pass: a fold that does
	// not pay for itself is not made.
	if len(out) > len(clean) {
		return clean
	}
	return out
}

// collapseRedraws replaces a line rewritten in place with a carriage return by
// what the terminal ended up showing, but keeps every frame when the frames are
// not all progress output or when any of them carries a diagnosis. A dropped
// frame's count is named, so the model can ask for the raw text.
func collapseRedraws(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if !strings.Contains(line, "\r") {
			out = append(out, line)
			continue
		}
		frames := strings.Split(line, "\r")
		kept := make([]string, 0, len(frames))
		for _, frame := range frames {
			if frame = strings.TrimRight(frame, " \t"); strings.TrimSpace(frame) != "" {
				kept = append(kept, frame)
			}
		}
		if len(kept) <= 1 {
			out = append(out, kept...)
			continue
		}
		// The last frame is what the terminal showed, so it always stays. The
		// frames before it are dropped only when every one of them is progress
		// output with no diagnosis or wanctl notice in it; anything else is
		// information, and is printed on its own line instead.
		last := kept[len(kept)-1]
		droppable := !protectedLine.MatchString(line)
		for _, frame := range kept[:len(kept)-1] {
			if !droppable {
				break
			}
			if !progressFrame.MatchString(frame) || signalWord.MatchString(frame) {
				droppable = false
				break
			}
		}
		if droppable {
			out = append(out, fmt.Sprintf("%s  (last of %d redraws)", last, len(kept)))
			continue
		}
		out = append(out, kept...)
	}
	return out
}

// foldProducer folds the rows a known runner prints for tests that passed.
// Only a failed run is folded: in a run that passed, the list of what ran is
// the result.
func foldProducer(lines []string, code int, p producer) []string {
	if code == 0 {
		return lines
	}
	switch p {
	case prodGoTest:
		return foldPassRows(foldGoTest(lines), goPackageOK)
	case prodCargoTest:
		return foldPassRows(lines, cargoTestOK)
	case prodJSTest:
		return foldPassRows(lines, jsTestPass)
	case prodPytest:
		return foldPassRows(lines, pytestPassed)
	}
	return lines
}

// foldGoTest pairs each `=== RUN name` with the result line that names the same
// test, and folds the pair only when the result says PASS. A test that has not
// reported, a FAIL or a SKIP, and any log line in between are kept verbatim —
// that is where a failing run's reason is.
func foldGoTest(lines []string) []string {
	out := make([]string, 0, len(lines))
	type block struct{ lines []string }
	var pending []block

	flush := func() {
		if len(pending) == 0 {
			return
		}
		if len(pending) >= minPassingTestsToFold {
			out = append(out, fmt.Sprintf("[... %d passing tests omitted ...]", len(pending)))
		} else {
			for _, b := range pending {
				out = append(out, b.lines...)
			}
		}
		pending = nil
	}

	for i := 0; i < len(lines); {
		if m := goTestRunStart.FindStringSubmatch(lines[i]); m != nil && !protectedLine.MatchString(lines[i]) {
			name, end, parentVerdict, subNonPass := m[1], i+1, "", false
			// A test's block runs strictly to the result line that names the
			// test itself. Subtest announcements and results in between belong
			// to it; any non-PASS subtest, protected wanctl notice, interleaved
			// parallel control line, or unrelated test result ends scanning so
			// nothing outside a clean passing test can ever be swallowed.
			for ; end < len(lines); end++ {
				if protectedLine.MatchString(lines[end]) {
					break
				}
				if r := goTestResult.FindStringSubmatch(lines[end]); r != nil {
					if r[2] == name {
						parentVerdict = r[1]
						end++
						break
					}
					if strings.HasPrefix(r[2], name+"/") {
						if r[1] != "PASS" {
							subNonPass = true
						}
						continue
					}
					break
				}
				if m2 := goTestControl.FindStringSubmatch(lines[end]); m2 != nil {
					if goTestRunStart.MatchString(lines[end]) && strings.HasPrefix(m2[1], name+"/") {
						continue
					}
					break // another test started or parallel PAUSE/CONT interleaved
				}
			}
			if parentVerdict == "PASS" && !subNonPass {
				pending = append(pending, block{lines: lines[i:end]})
				i = end
				continue
			}
			flush()
			out = append(out, lines[i:end]...)
			i = end
			continue
		}
		// A result line whose test did not announce itself: still a pass row.
		if m := goTestResult.FindStringSubmatch(lines[i]); m != nil && m[1] == "PASS" && !protectedLine.MatchString(lines[i]) {
			pending = append(pending, block{lines: lines[i : i+1]})
			i++
			continue
		}
		flush()
		out = append(out, lines[i])
		i++
	}
	flush()
	return out
}

// foldPassRows folds runs of a runner's pass row, leaving every other line —
// failures, logs, summaries — exactly where it was.
func foldPassRows(lines []string, pass *regexp.Regexp) []string {
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		if !pass.MatchString(strings.TrimSpace(lines[i])) || protectedLine.MatchString(lines[i]) {
			out = append(out, lines[i])
			i++
			continue
		}
		j := i
		for j < len(lines) && pass.MatchString(strings.TrimSpace(lines[j])) && !protectedLine.MatchString(lines[j]) {
			j++
		}
		if n := j - i; n >= minPassingTestsToFold {
			out = append(out, fmt.Sprintf("[... %d passing tests omitted ...]", n))
		} else {
			out = append(out, lines[i:j]...)
		}
		i = j
	}
	return out
}

// collapseRepeats folds a line printed over and over — a poll loop waiting for
// a port, a retry — but only when the replacement is actually shorter, and
// never the last line of a partial write: that line is still being written and
// its remainder arrives in the next poll.
func collapseRepeats(lines []string, endsMidLine bool) []string {
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		j := i + 1
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		n := j - i
		if n >= minRepeatedLinesToFold && strings.TrimSpace(lines[i]) != "" && !protectedLine.MatchString(lines[i]) &&
			!(endsMidLine && j == len(lines)) {
			block := strings.Join(lines[i:j], "\n")
			replacement := lines[i] + "\n" + fmt.Sprintf("[... previous line repeated %d more times ...]", n-1)
			if len(replacement) < len(block) {
				out = append(out, lines[i], fmt.Sprintf("[... previous line repeated %d more times ...]", n-1))
				i = j
				continue
			}
		}
		out = append(out, lines[i:j]...)
		i = j
	}
	return out
}
