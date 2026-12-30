package agent

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"wanctl/internal/localuser"
	"wanctl/internal/policy"
)

type promptOutput chan string

func (o promptOutput) Write(b []byte) (int, error) {
	o <- string(b)
	return len(b), nil
}

func testTerminal(t *testing.T) (*Agent, *os.File, promptOutput) {
	t.Helper()
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary user")
	}
	a := newOptsAgent(t, Options{})
	a.console.SetPendingHook(nil)
	d := &a.extensions.desktop
	d.prompts = make(chan desktopPrompt)
	d.ctx, d.stop = context.WithCancel(a.shutdown())
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { read.Close(); write.Close() })
	out := make(promptOutput, 32)
	a.spawn(func() { a.runConsolePromptIO(a.shutdown(), read, out) })
	return a, write, out
}

func requestDesktopPrompt(d *desktopExtensions, ctx context.Context) <-chan bool {
	result := make(chan bool, 1)
	go func() { result <- d.confirm(ctx, "fixture", "view synthetic video") }()
	return result
}

func promptCode(t *testing.T, out promptOutput) string {
	t.Helper()
	select {
	case prompt := <-out:
		match := regexp.MustCompile(`Type ([A-Z2-7]{6}) to approve once`).FindStringSubmatch(prompt)
		if len(match) != 2 {
			t.Fatal("unexpected terminal prompt")
		}
		return match[1]
	case <-time.After(500 * time.Millisecond):
		t.Fatal("terminal did not present the next approval")
	}
	return ""
}

func expectDecision(t *testing.T, decision <-chan bool, want bool) {
	t.Helper()
	select {
	case got := <-decision:
		if got != want {
			t.Fatalf("approval = %t, want %t", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("pending approval did not terminate")
	}
}

func TestDesktopPromptCancellationAndShutdown(t *testing.T) {
	for _, kind := range []string{"cancel", "timeout", "shutdown"} {
		t.Run(kind, func(t *testing.T) {
			a, keyboard, out := testTerminal(t)
			d := &a.extensions.desktop
			ctx, cancel := context.WithCancel(t.Context())
			if kind == "timeout" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 150*time.Millisecond)
			}
			defer cancel()
			first := requestDesktopPrompt(d, ctx)
			code := promptCode(t, out)
			if kind != "shutdown" {
				if kind == "cancel" {
					cancel()
				}
				expectDecision(t, first, false)
				// No newline has been sent to the first prompt. Its expired
				// code must neither approve nor deny the next prompt.
				second := requestDesktopPrompt(d, t.Context())
				next := promptCode(t, out)
				if code == next {
					t.Fatal("stale approval identifier reused")
				}
				answer := next
				if kind == "timeout" {
					answer = "n"
				}
				if _, err := fmt.Fprintf(keyboard, "%s\n%s\n", code, answer); err != nil {
					t.Fatal(err)
				}
				expectDecision(t, second, kind == "cancel")
				first = requestDesktopPrompt(d, t.Context())
				_ = promptCode(t, out)
			}
			// Neither the test nor Close should have to close stdin to
			// release the single terminal loop and the unanswered request.
			closed := make(chan struct{})
			go func() { a.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("Agent.Close blocked on terminal input")
			}
			expectDecision(t, first, false)
			if _, err := keyboard.Stat(); err != nil {
				t.Fatal("agent closed the caller's input")
			}
		})
	}
}

func TestDesktopPromptPreemptsAnUnansweredConsoleQuestion(t *testing.T) {
	a, keyboard, out := testTerminal(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Synchronize with the terminal loop before issuing the ordinary request.
	ready := requestDesktopPrompt(&a.extensions.desktop, ctx)
	_ = promptCode(t, out)
	_, _ = fmt.Fprintln(keyboard, "n")
	expectDecision(t, ready, false)
	ordinary := make(chan policy.Decision, 1)
	go func() { ordinary <- a.console.AskContext(ctx, policy.Request{Kind: policy.KindExec, Cmd: "act"}) }()
	select {
	case prompt := <-out:
		if !strings.Contains(prompt, "act") {
			t.Fatal("unexpected console request")
		}
	case <-time.After(time.Second):
		t.Fatal("no console prompt")
	}
	human := requestDesktopPrompt(&a.extensions.desktop, t.Context())
	answer := promptCode(t, out)
	cancel()
	_, _ = fmt.Fprintln(keyboard, answer)
	expectDecision(t, human, true)
	if (<-ordinary).Allow {
		t.Fatal("desktop decision escaped into console policy")
	}
}

func TestDesktopPromptRefusesConcurrentRequests(t *testing.T) {
	a, keyboard, out := testTerminal(t)
	d := &a.extensions.desktop
	first := requestDesktopPrompt(d, t.Context())
	id := promptCode(t, out)
	expectDecision(t, requestDesktopPrompt(d, t.Context()), false)
	select {
	case <-out:
		t.Fatal("second approval displayed over a live prompt")
	default:
	}
	if _, err := fmt.Fprintf(keyboard, "%s\n", id); err != nil {
		t.Fatal(err)
	}
	expectDecision(t, first, true)
}

func TestTerminalPromptUsesCompleteBoundedLines(t *testing.T) {
	p := terminalPrompt{id: "ABC234", local: &desktopPrompt{}}
	if _, ok := p.consume([]byte("ABC234" + strings.Repeat(" ", 90) + "x\n")); ok {
		t.Fatal("accepted a truncated approval")
	}
	if _, ok := p.consume([]byte("ABC")); ok {
		t.Fatal("accepted a partial approval")
	}
	if code, ok := p.consume([]byte("233\b4\n")); !ok || code != "ABC234" {
		t.Fatal("split line lost its prompt")
	}
}
