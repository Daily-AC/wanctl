package elevate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wanctl/internal/adb"
)

const (
	PortEnv          = "WANCTL_ADB_PORT"
	StateEnv         = "WANCTL_DEVICE_STATE_FILE"
	tcpipPort        = 5555
	offWhen          = "Android switches it off on every reboot, when Wi-Fi disconnects and when the phone joins a different access point"
	adbDroppedMarker = "adbd is running, but this connection was closed"
	adbProbeTimeout  = 5 * time.Second
)

// ADB link states surfaced to the app and portal.
const (
	LinkConnected = "connected"
	LinkNoPort    = "no_port"
	LinkUnpaired  = "unpaired"
	LinkConfirm   = "confirm"
	LinkError     = "error"
)

type linkError struct{ link, msg string }

func (e *linkError) Error() string { return e.msg }

func linkOf(err error) string {
	var le *linkError
	if errors.As(err, &le) {
		return le.link
	}
	return LinkError
}

// ADB runs commands through the device's own adbd over loopback (uid 2000).
type ADB struct {
	dial      func(ctx context.Context, addr string, key *adb.Key) (shellConn, error)
	ports     func() ([]int, string)
	configDir string
	name      string

	mu      sync.Mutex
	conn    shellConn
	port    int
	running atomic.Int32
}

func (a *ADB) Busy() bool { return a.running.Load() > 0 }

type shellConn interface {
	Shell(ctx context.Context, command string, out io.Writer) (int, error)
	Close() error
}

func NewADB(configDir, name string) *ADB {
	return &ADB{configDir: configDir, name: name}
}

func (a *ADB) Kind() Kind { return KindADB }

func (a *ADB) candidatePorts() ([]int, string) {
	if a.ports != nil {
		return a.ports()
	}
	var ports []int
	for _, field := range strings.Split(os.Getenv(PortEnv), ",") {
		if p, err := strconv.Atoi(strings.TrimSpace(field)); err == nil && p > 0 && p < 65536 {
			ports = append(ports, p)
		}
	}
	statePath := os.Getenv(StateEnv)
	statePort := portFromState(statePath)
	if statePort > 0 {
		ports = append(ports, statePort)
	}
	ports = append(ports, tcpipPort)
	if statePath != "" && statePort == 0 {
		return ports, "the wanctl app has no current wireless-debugging port for this device: " +
			"turn on Developer options → Wireless debugging (" + offWhen + "), " +
			"or, if it is already on, turn it off and on again so the app sees its new port"
	}
	return ports, "turn on Developer options → Wireless debugging on the device (" + offWhen + ")"
}

func (a *ADB) Probe(ctx context.Context) Status {
	ctx, cancel := context.WithTimeout(ctx, adbProbeTimeout)
	defer cancel()

	st := a.probe(ctx)
	if st.Available {
		st.Link = LinkConnected
	} else if st.Link == "" {
		st.Link = LinkError
	}
	return st
}

func (a *ADB) probe(ctx context.Context) Status {
	conn, port, reused, err := a.connect(ctx)
	if err != nil {
		return Status{Available: false, Reason: err.Error(), Link: linkOf(err)}
	}
	var sb strings.Builder
	code, err := conn.Shell(ctx, "id", &sb)
	if err != nil && !adb.ErrNoExitCode(err) && reused {
		// Retry once on a stale cached socket (e.g. dropped on screen lock).
		a.reset()
		if conn, port, _, err = a.connect(ctx); err != nil {
			return Status{Available: false, Reason: err.Error(), Link: linkOf(err)}
		}
		sb.Reset()
		code, err = conn.Shell(ctx, "id", &sb)
	}
	out := firstLine(strings.TrimSpace(sb.String()))
	switch {
	case err != nil && !adb.ErrNoExitCode(err):
		detail := describeConn(conn)
		a.reset()
		if isEOFLike(err) {
			return Status{Available: false, Link: LinkError, Reason: droppedReason(port, "reading `id`", err) + detail}
		}
		return Status{Available: false, Reason: fmt.Sprintf(
			"connected to adbd on port %d but `id` failed: %v%s", port, err, detail)}
	case code != 0 && !adb.ErrNoExitCode(err):
		a.reset()
		return Status{Available: false, Reason: fmt.Sprintf("adbd ran `id` with exit %d: %s", code, out)}
	case !strings.Contains(out, "uid="):
		a.reset()
		return Status{Available: false, Reason: "adbd answered but did not report a uid: " + out}
	case strings.Contains(out, "uid=10"):
		a.reset()
		return Status{Available: false, Reason: "the adbd on port " + strconv.Itoa(port) +
			" runs as an app uid, not shell: " + out}
	}
	return Status{Available: true, Detail: out}
}

func (a *ADB) Run(ctx context.Context, command, cwd string, out io.Writer) (int, error) {
	a.running.Add(1)
	defer a.running.Add(-1)
	conn, _, _, err := a.connect(ctx)
	if err != nil {
		return -1, err
	}
	command = cmdWithCwd(command, cwd)
	code, err := conn.Shell(ctx, command, out)
	if err != nil && !adb.ErrNoExitCode(err) {
		// One transparent retry if the cached socket died (e.g. screen lock).
		a.reset()
		conn, port, _, derr := a.connect(ctx)
		if derr != nil {
			var link *linkError
			if errors.As(derr, &link) {
				return -1, derr
			}
			return -1, err
		}
		code, err = conn.Shell(ctx, command, out)
		if err != nil && !adb.ErrNoExitCode(err) && isEOFLike(err) {
			return -1, &linkError{LinkError, droppedReason(port, "running the command", err)}
		}
		return code, err
	}
	return code, err
}

func cmdWithCwd(command, cwd string) string {
	if cwd == "" {
		return command
	}
	return "cd " + quotePOSIX(cwd) + " && " + command
}

func (a *ADB) connect(ctx context.Context) (conn shellConn, port int, reused bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != nil {
		return a.conn, a.port, true, nil
	}
	key, err := adb.LoadOrCreateKey(a.configDir, a.name)
	if err != nil {
		return nil, 0, false, fmt.Errorf("adb key: %w", err)
	}
	dial := a.dial
	if dial == nil {
		dial = func(ctx context.Context, addr string, key *adb.Key) (shellConn, error) {
			return adb.Dial(ctx, addr, key, key.TLSConfig)
		}
	}
	ports, hint := a.candidatePorts()
	var last error
	var failures []string
	rejected, dropped := false, false
	for _, p := range ports {
		conn, err := dial(ctx, fmt.Sprintf("127.0.0.1:%d", p), key)
		if err == nil {
			a.conn, a.port = conn, p
			return conn, p, false, nil
		}
		if errors.Is(err, adb.ErrPublicKeyPending) {
			return nil, 0, false, &linkError{LinkConfirm, fmt.Sprintf("adbd on port %d is waiting for someone to allow wanctl's key on the device screen", p)}
		}
		if errors.Is(err, adb.ErrKeyRejected) {
			rejected = true
		}
		if isEOFLike(err) {
			dropped = true
		}
		failures = append(failures, fmt.Sprintf("%d: %v", p, err))
		last = err
	}
	if last == nil {
		return nil, 0, false, errors.New("no adbd port to try")
	}
	reason := fmt.Sprintf("could not reach adbd on this device (%s)", strings.Join(failures, "; "))
	if rejected {
		return nil, 0, false, &linkError{LinkUnpaired, reason}
	}
	if dropped {
		return nil, 0, false, &linkError{LinkError, reason + "; " + adbDroppedMarker + "; retry, and if it persists, pair the device again"}
	}
	return nil, 0, false, &linkError{LinkNoPort, reason + "; " + hint}
}

func (a *ADB) reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != nil {
		a.conn.Close()
		a.conn = nil
	}
}

// Close drops the connection to adbd.
func (a *ADB) Close() error {
	a.reset()
	return nil
}

func quotePOSIX(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// describeConn adds what the device said about itself to a failure, so a
// connection that completes and then goes quiet is diagnosable without a
// rebuild. adbd's banner names its protocol features, and a missing shell_v2
// changes which service is opened.
func describeConn(c shellConn) string {
	type describer interface {
		Banner() string
		HasFeature(string) bool
	}
	d, ok := c.(describer)
	if !ok {
		return ""
	}
	return fmt.Sprintf(" [device banner: %q; shell_v2=%v]", d.Banner(), d.HasFeature("shell_v2"))
}

func isEOFLike(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	text := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.HasSuffix(text, " eof") || strings.HasSuffix(text, ": eof") ||
		strings.Contains(text, "unexpected eof")
}

func droppedReason(port int, phase string, err error) string {
	return fmt.Sprintf("%s on port %d while %s (%v); retry, and if it persists, pair the device again", adbDroppedMarker, port, phase, err)
}
