package portal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"

	"wanctl/internal/console"
)

const (
	approvalReconcileInterval = 30 * time.Second
	approvalWait              = 180 * time.Second
	approvalPairingWait       = 5 * time.Minute
	approvalRetryMin          = time.Second
	approvalRetryMax          = 30 * time.Second
)

// deviceSession is the resident-session surface shared by approval outlets.
// *deviceConn satisfies it directly.
type deviceSession interface {
	subscribe() (<-chan console.State, func())
	decide(id, verdict, approver string) error
	pairDecide(fp, verdict string) error
	setApprovalTimeout(sec int) (int, error)
}

type sessionForFunc func(ctx context.Context, ns, device string) (deviceSession, error)
type adminRequestFunc func(method, path string, query url.Values, body any) (*http.Response, error)

type watchHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (h *watchHandle) stop() {
	h.cancel()
	<-h.done
}

// residentWatch keeps one console subscription to a device alive for as long as
// its context lives: dial, raise the approval wait, deliver each state push to
// onState, re-dial with bounded backoff on drop, and restore the default wait
// on exit (ADR 0015).
type residentWatch struct {
	ns, device string
	wait       time.Duration

	sessionFor sessionForFunc
	retryMin   time.Duration
	retryMax   time.Duration
	waitRetry  func(context.Context, time.Duration) bool
	logf       func(string, ...any)
	logPrefix  string

	// onDial sees every dial outcome; a non-nil return stops the watch with it.
	onDial       func(err error) error
	onDisconnect func()
	onState      func(ctx context.Context, session deviceSession, state console.State, wait time.Duration)
}

func (w residentWatch) run(ctx context.Context) error {
	waitRetry := w.waitRetry
	if waitRetry == nil {
		waitRetry = waitContext
	}
	logf := w.logf
	if logf == nil {
		logf = log.Printf
	}
	backoff := w.retryMin
	var lastSession deviceSession
	defer func() {
		if lastSession != nil {
			if _, err := lastSession.setApprovalTimeout(0); err != nil {
				logf("%s restore timeout for %s: %v", w.logPrefix, larkDeviceKey(w.ns, w.device), err)
			}
		}
	}()

	for {
		session, err := w.sessionFor(ctx, w.ns, w.device)
		if err != nil {
			if w.onDial != nil {
				if stop := w.onDial(err); stop != nil {
					return stop
				}
			}
			if !waitRetry(ctx, backoff) {
				return nil
			}
			backoff = nextBackoff(backoff, w.retryMax)
			continue
		}
		if w.onDial != nil {
			if stop := w.onDial(nil); stop != nil {
				return stop
			}
		}
		lastSession = session
		// Agents older than timeout_set return "unknown RPC kind"; degrade to
		// the device's default wait instead of treating it as a dial failure.
		wait := w.wait
		if applied, err := session.setApprovalTimeout(int(w.wait / time.Second)); err != nil {
			wait = console.DefaultTimeout
			logf("%s timeout for %s not set, using the device default %s: %v",
				w.logPrefix, larkDeviceKey(w.ns, w.device), wait, err)
		} else if applied > 0 {
			wait = time.Duration(applied) * time.Second
		}

		states, unsubscribe := session.subscribe()
		backoff = w.retryMin
		closed := false
		for !closed {
			select {
			case <-ctx.Done():
				unsubscribe()
				return nil
			case state, ok := <-states:
				if !ok {
					closed = true
					continue
				}
				w.onState(ctx, session, state, wait)
			}
		}
		unsubscribe()
		if w.onDisconnect != nil {
			w.onDisconnect()
		}
		if !waitRetry(ctx, backoff) {
			return nil
		}
		backoff = nextBackoff(backoff, w.retryMax)
	}
}

func runReconcileLoop(ctx context.Context, every time.Duration, wake <-chan struct{}, reconcile func() error, onError func(error), onStop func()) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	if onStop != nil {
		defer onStop()
	}
	for {
		if err := reconcile(); err != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}

func signalWake(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

func adminDecodeGet(req adminRequestFunc, op, path string, query url.Values, out any) error {
	resp, err := req(http.MethodGet, path, query, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return responseError(op, resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", op, err)
	}
	return nil
}

type relayDevice struct {
	Name          string `json:"name"`
	Owner         string `json:"owner"`
	Shared        bool   `json:"shared"`
	Manage        bool   `json:"manage"`
	Alias         string `json:"alias"`
	DisplayName   string `json:"display_name"`
	Fingerprint   string `json:"fingerprint"`
	Online        bool   `json:"online"`
	WanctlVersion string `json:"wanctl_version"`
}

func (d relayDevice) ownedBy(ns string) bool {
	return !d.Shared && (d.Owner == "" || d.Owner == ns)
}

func (d relayDevice) Label() string {
	return orDefault(d.Alias, orDefault(d.DisplayName, d.Name))
}

func fetchNamespaceDevices(req adminRequestFunc, op, ns string) ([]relayDevice, error) {
	var out struct {
		Devices []relayDevice `json:"devices"`
	}
	if err := adminDecodeGet(req, op, "/admin/devices", url.Values{"namespace": {ns}}, &out); err != nil {
		return nil, err
	}
	return out.Devices, nil
}

func responseError(op string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("%s: relay returned %d: %s", op, resp.StatusCode, string(body))
}

func larkDeviceKey(ns, device string) string { return ns + "/" + device }

func waitContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func nextBackoff(current, maximum time.Duration) time.Duration {
	if current >= maximum/2 {
		return maximum
	}
	return current * 2
}

func randomHexID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
