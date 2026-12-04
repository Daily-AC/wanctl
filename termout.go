package main

import (
	"io"
	"os"

	"golang.org/x/term"

	"wanctl/internal/termsafe"
)

var isTerminal = func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// deviceOutput writes raw bytes to pipes/files and termsafe-escaped output to
// terminals so untrusted remote output cannot control the local terminal.
func deviceOutput(f *os.File) (w io.Writer, flush func()) {
	if !isTerminal(f) {
		return f, func() {}
	}
	t := termsafe.NewWriter(f)
	return t, func() { t.Flush() }
}

// errorText always escapes errors because stderr may carry remote text or be viewed on a terminal later.
func errorText(err error) string { return termsafe.Escape(err.Error()) }
