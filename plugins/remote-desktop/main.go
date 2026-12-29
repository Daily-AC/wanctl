// The executable is a single-use stdio-v1 child. It never starts a listener
// for signaling, accepts an executable path, or inherits a user credential.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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

func main() {
	if err := run(context.Background(), ordinaryUser, stdio{os.Stdin, os.Stdout}); err != nil {
		// Neither raw Pion errors nor SDP, input, addresses or local paths
		// belong on the diagnostic stream.
		if errors.Is(err, errPrivileged) {
			fmt.Fprintln(os.Stderr, errPrivileged)
		} else {
			fmt.Fprintln(os.Stderr, "desktop_session_closed")
		}
		os.Exit(1)
	}
}
