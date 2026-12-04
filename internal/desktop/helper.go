package desktop

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"time"

	"wanctl/internal/protocol"
)

// RunHelper carries private action data over pipes, never argv,
// environment, a temporary file, the event log or process error text.
func RunHelper(ctx context.Context, job Job) (protocol.DesktopResult, []byte, error) {
	return runPlatformHelper(ctx, job)
}

type helperProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	wait   func() error
	kill   func() error
}

type helperStart func(context.Context) (*helperProcess, error)

func startInheritedHelper(context.Context) (*helperProcess, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, "__desktop")
	helperProcessAttrs(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	// Child errors are structured and sanitized. Never reflect stderr (which
	// might contain OS diagnostics that echo launch arguments) to a controller.
	cmd.Stderr = io.Discard
	if err = cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, err
	}
	return &helperProcess{stdin: stdin, stdout: stdout, wait: cmd.Wait, kill: cmd.Process.Kill}, nil
}

func exchangeHelper(ctx context.Context, job Job, start helperStart) (protocol.DesktopResult, []byte, error) {
	var res protocol.DesktopResult
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return res, nil, err
	}
	child, err := start(ctx)
	if err != nil {
		return res, nil, err
	}
	stdin, stdout := child.stdin, child.stdout
	defer stdout.Close()
	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			// EOF is a cooperative stop: the helper releases input before exiting.
			stdin.Close()
			timer := time.NewTimer(2 * time.Second)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				_ = child.kill()
			}
		case <-done:
		}
	}()
	raw, err := json.Marshal(job)
	if err == nil {
		err = protocol.WriteFrame(stdin, protocol.FrameJSON, raw)
	}
	var data []byte
	if err == nil {
		res, data, err = ReadResult(stdout)
	}
	if err != nil {
		stdin.Close()
		_ = child.kill()
	}
	waitErr := child.wait()
	close(done)
	<-watchDone
	stdin.Close()
	if err == nil {
		err = waitErr
	}
	return res, data, err
}

func WriteResult(w io.Writer, res protocol.DesktopResult, data []byte) error {
	return protocol.WriteDesktopResult(w, res, data)
}

func ReadResult(r io.Reader) (protocol.DesktopResult, []byte, error) {
	return protocol.ReadDesktopResult(r)
}

func ReadResultBody(r io.Reader, m protocol.Message) (protocol.DesktopResult, []byte, error) {
	return protocol.ReadDesktopResultBody(r, m)
}

// HelperMain is reachable before relay/config initialization, in the selected
// user's desktop. Legacy jobs exit after one call; OpenCU jobs reuse a peer.
// Input EOF means the owner agent left.
func HelperMain(in io.Reader, out io.Writer) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ft, raw, err := protocol.ReadFrame(in)
	if err != nil || ft != protocol.FrameJSON {
		return 1
	}
	var job Job
	if json.Unmarshal(raw, &job) != nil {
		return 1
	}
	if job.Action == "install_opencu" {
		return installHelperMain(in, out)
	}
	if err = Validate(job.Action, &job.Request); err != nil {
		_ = WriteResult(out, protocol.DesktopResult{Status: "rejected", Error: err.Error(), FailedIndex: -1}, nil)
		return 0
	}
	if job.Request.IsOpenCU() {
		return openCUHelperMain(in, out, job)
	}
	go func() { var b [1]byte; _, _ = in.Read(b[:]); cancel() }()
	res, data := executeJob(ctx, job)
	if err = WriteResult(out, res, data); err != nil {
		return 1
	}
	return 0
}
