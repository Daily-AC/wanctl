// The executable is a single-use stdio-v1 child. It never starts a listener
// for signaling, accepts an executable path, or inherits a user credential.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var errPrivileged = errors.New("privileged_host_disabled")

type stdio struct {
	io.Reader
	io.Writer
}

func run(ctx context.Context, ordinary func() bool, pipe stdio) error {
	if !ordinary() {
		return errPrivileged
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return serve(ctx, pipe)
}

// Only this dedicated exit status proves cleanup after a lost carrier.
// A crash, forced kill or failed release is never a successful drain.
const exitReleased = 20

func main() {
	// A closed host pipe must unwind through release, even on Unix where
	// writing to stdout would otherwise terminate the process immediately.
	signal.Ignore(syscall.SIGPIPE)
	if err := run(context.Background(), ordinaryUser, stdio{os.Stdin, os.Stdout}); err != nil {
		// Neither raw Pion errors nor SDP, input, addresses or local paths
		// belong on the diagnostic stream.
		if errors.Is(err, errPrivileged) {
			fmt.Fprintln(os.Stderr, errPrivileged)
		} else {
			fmt.Fprintln(os.Stderr, "desktop_session_closed")
		}
		if errors.Is(err, errReleased) {
			os.Exit(exitReleased)
		}
		os.Exit(1)
	}
}
