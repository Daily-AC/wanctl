package agent

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// One loop owns both prompting and input. The partial line belongs to
// exactly one prompt; switching IDs drops it. A desktop answer must carry
// the displayed one-time ID. Delayed codes cannot decide another request.
type terminalPrompt struct {
	id    string
	local *desktopPrompt
	line  []byte
}

func (p *terminalPrompt) consume(chunk []byte) (string, bool) {
	const limit = 64
	for _, c := range chunk {
		switch c {
		case '\n', '\r':
			if len(p.line) > limit {
				p.line = nil
				continue
			}
			line := strings.TrimSpace(string(p.line))
			p.line = nil
			if p.local != nil {
				if line == p.id || line == "n" {
					return line, true
				}
				continue
			}
			verdict := strings.ToLower(line)
			switch verdict {
			case "y", "yes", "a", "g", "n", "no", "":
				return verdict, true
			}
		case '\b', 0x7f:
			if n := len(p.line); n > 0 && n <= limit {
				p.line = p.line[:n-1]
			}
		default:
			if len(p.line) <= limit {
				p.line = append(p.line, c)
			}
		}
	}
	return "", false
}

func (a *Agent) runConsolePrompt(ctx context.Context) {
	a.runConsolePromptIO(ctx, os.Stdin, os.Stdout)
}

func (a *Agent) runConsolePromptIO(ctx context.Context, in *os.File, out io.Writer) {
	var changes <-chan struct{}
	if a.opts.Transport != "http" {
		ch, unsub := a.console.Subscribe()
		defer unsub()
		changes = ch
	}
	var active terminalPrompt
	defer func() {
		if active.local != nil {
			active.local.decision <- false
		}
		// Losing the only local consent frontend also withdraws any
		// outstanding grants. Future requests must not wait on a dead loop.
		if stop := a.extensions.desktop.stop; stop != nil && ctx.Err() == nil {
			stop()
		}
	}()
	// Never wait for a newline in the event loop. Poll only when a prompt
	// is visible. This also works for terminals without Go read deadlines.
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	var buf [256]byte
	for {
		var input <-chan time.Time
		var expired <-chan struct{}
		if active.id != "" {
			input = tick.C
		}
		if active.local != nil {
			expired = active.local.ctx.Done()
		}
		select {
		case <-ctx.Done():
			return
		case <-a.shutdown().Done():
			return
		case p := <-a.extensions.desktop.prompts:
			if p.ctx.Err() != nil {
				continue
			}
			if active.local != nil && active.local.ctx.Err() == nil {
				p.decision <- false
				continue
			}
			active = terminalPrompt{id: rand.Text()[:6], local: &p}
			if _, err := fmt.Fprintf(out, "\nLocal desktop approval\nController: %s\nOperation: %s\nType %s to approve once, or n to deny: ", p.fp, p.operation, active.id); err != nil {
				return
			}
			continue
		case <-expired:
			active = terminalPrompt{}
		case <-changes:
			if active.local != nil {
				continue
			}
		case <-input:
			n, err := readTerminal(in, buf[:])
			if err != nil {
				return
			}
			line, ok := active.consume(buf[:n])
			if !ok {
				continue
			}
			if active.local == nil {
				a.console.Decide(active.id, line)
				active = terminalPrompt{}
				continue
			}
			p := active.local
			p.decision <- p.ctx.Err() == nil && line == active.id
			active = terminalPrompt{}
		}

		// A local takeover may interrupt a regular console question. Only
		// redisplay it if that exact request is still pending. Remote
		// decisions and action cancellation can remove it in the meantime.
		if changes == nil {
			continue
		}
		pending := a.console.State().Pending
		if len(pending) == 0 {
			active = terminalPrompt{}
			continue
		}
		next := pending[0]
		for _, p := range pending[1:] {
			if p.Created.Before(next.Created) {
				next = p
			}
		}
		if active.id != next.ID {
			active = terminalPrompt{id: next.ID}
			if _, err := fmt.Fprint(out, approvalPrompt(next)); err != nil {
				return
			}
		}
	}
}
