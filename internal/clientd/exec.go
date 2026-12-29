package clientd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"wanctl/internal/client"
	"wanctl/internal/protocol"
)

// The local wire accepts a command, never a script filename, shell executable,
// credential, or override of the daemon's profile and device permissions.
type execArgs struct {
	Command string `json:"command"`
	OneShot bool   `json:"oneshot,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Elevate bool   `json:"elevate,omitempty"`
	Via     string `json:"via,omitempty"`
}

// Only a closed warning code crosses IPC. Both frontends render the same
// typed warning from the original target and confirmed device exit code.
const warningUnelevated = "not_elevated"

type execResult struct {
	Executed bool   `json:"executed"`
	Code     *int   `json:"code"`
	Warning  string `json:"warning,omitempty"`
}

func (s Start) execRequest() (client.ExecRequest, error) {
	var a execArgs
	if protocol.DecodeStrict(s.Args, &a) != nil || strings.TrimSpace(a.Command) == "" ||
		strings.ContainsRune(a.Command, 0) || strings.ContainsRune(a.Cwd, 0) ||
		a.Via != "" && (!a.Elevate || a.Via != "adb" && a.Via != "su") {
		return client.ExecRequest{}, ErrProtocol
	}
	return client.ExecRequest{Target: s.Target, Command: a.Command, OneShot: a.OneShot, Cwd: a.Cwd, Elevate: a.Elevate, Via: a.Via}, nil
}

type outputWriter struct {
	kind string
	emit func(Event) error
}

func (w outputWriter) Write(data []byte) (int, error) {
	n := 0
	for n < len(data) {
		end := min(n+protocol.MaxChunk, len(data))
		if err := w.emit(Event{Kind: w.kind, Data: data[n:end]}); err != nil {
			return n, err
		}
		n = end
	}
	return n, nil
}

// ExecTo preserves CLI stream ordering and the device's exit code. Only Open
// can return ErrUnavailable. A lost result after start is never replayable.
func (l Local) ExecTo(ctx context.Context, req client.ExecRequest, stdout, stderr io.Writer) (int, error) {
	if req.SpillAfter != 0 || req.ElevateOptional || !utf8.ValidString(req.Command) || !utf8.ValidString(req.Cwd) {
		return -1, ErrUnavailable
	}
	args, err := json.Marshal(execArgs{req.Command, req.OneShot, req.Cwd, req.Elevate, req.Via})
	if err != nil {
		return -1, err
	}
	call, err := l.Open(ctx, Start{Op: "exec", Target: req.Target, Args: args})
	if err != nil {
		return -1, err
	}
	for {
		e, err := call.Recv()
		if err != nil {
			return -1, err
		}
		var dst io.Writer
		switch e.Kind {
		case "stdout":
			dst = stdout
		case "stderr":
			dst = stderr
		case "error":
			return -1, errors.New(string(e.Data))
		case "result":
			var exit execResult
			if protocol.DecodeStrict(e.Data, &exit) != nil || !exit.Executed || exit.Code == nil {
				return -1, ErrOutcomeUnknown
			}
			if exit.Warning == "" {
				return *exit.Code, nil
			}
			if exit.Warning == warningUnelevated && req.Elevate {
				return *exit.Code, &client.UnelevatedExitError{Target: req.Target, Code: *exit.Code}
			}
			return -1, ErrOutcomeUnknown
		default:
			call.Cancel()
			return -1, ErrOutcomeUnknown
		}
		if n, err := dst.Write(e.Data); err != nil || n != len(e.Data) {
			call.Cancel()
			return -1, ErrOutcomeUnknown
		}
	}
}
