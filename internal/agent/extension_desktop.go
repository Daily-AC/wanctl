package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
	"wanctl/internal/desktop"
	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
)

// Each agent owns one ordinary login's writer and a fixed, signed bundle
// location. There is no controller-selected path, signer or launch option.
type desktopExtensions struct {
	host      pluginhost.Host
	gate      pluginhost.Gate
	control   *pluginhost.Arbiter
	prompts   chan desktopPrompt
	ctx       context.Context
	stop      context.CancelFunc
	active    atomic.Int32
	display   bool
	probeMu   sync.Mutex
	available bool
	nextProbe time.Time
}

func (a *Agent) initDesktopExtensions() {
	d := &a.extensions.desktop
	d.host = pluginhost.DisabledHost{}
	if !localuser.Ordinary() {
		return
	}
	d.control = pluginhost.NewControl(a.DeviceID(), a.inst, pluginhost.DesktopTTL,
		func(ctx context.Context, _ pluginhost.Lease, _ pluginhost.Cause) error {
			return a.desktop.Quiesce(ctx)
		})
	dir := configDirOrEmpty()
	if dir == "" || a.opts.ApprovalsStdio || !term.IsTerminal(int(os.Stdin.Fd())) {
		return
	}
	d.ctx, d.stop = context.WithCancel(a.shutdown())
	d.prompts = make(chan desktopPrompt)
	d.gate = pluginhost.NewGate(pluginhost.Policy{
		Host: func(_ context.Context, p pluginhost.Peer, r pluginhost.OpenRequest) bool {
			return localuser.Ordinary() && desktop.CheckCaptureSession() == nil &&
				r.Plugin == "remote-desktop" && r.DesktopAuthorized(p)
		},
		Relay: func(_ context.Context, p pluginhost.Peer, _ pluginhost.OpenRequest) bool {
			return p.Device() == a.DeviceID() && p.Namespace() != "" && p.Session() != ""
		},
		Device: func(_ context.Context, p pluginhost.Peer, _ pluginhost.OpenRequest) bool {
			return a.extensionTrusted(p.Fingerprint())
		},
		Approve: func(_ context.Context, p pluginhost.Peer, r pluginhost.OpenRequest) bool {
			return r.DesktopAuthorized(p)
		},
	})
	d.display = os.Getenv("WANCTL_DESKTOP_DISPLAY") == "1" && (runtime.GOOS == "darwin" || runtime.GOOS == "windows")
	d.host = pluginhost.NewHost(pluginhost.Options{
		EnableDisplay: d.display,
		Dir:           filepath.Join(dir, "plugins"), HostVersion: a.opts.Version, Gate: d.gate,
	})
}

// This is only a discovery hint. At open the host re-verifies the exact
// installed generation, signed manifest and artifact before starting it.
func (d *desktopExtensions) platform(ctx context.Context) string {
	if d.prompts == nil || d.control == nil || d.host == nil || d.ctx == nil || d.ctx.Err() != nil {
		return ""
	}
	list, err := d.host.List(ctx)
	if err != nil {
		return ""
	}
	for _, desc := range list {
		if desc.ID == "remote-desktop" && slices.Contains(desc.Ops, "view") && slices.Contains(desc.Ops, "control") &&
			slices.Contains(desc.Requires, "desktop.view") && slices.Contains(desc.Requires, "desktop.input") {
			return runtime.GOOS
		}
	}
	return ""
}

// Cache discovery only. The signed child for each open must negotiate again.
func (d *desktopExtensions) advertisesDisplay(ctx context.Context) bool {
	if !d.display {
		return false
	}
	d.probeMu.Lock()
	defer d.probeMu.Unlock()
	if !time.Now().Before(d.nextProbe) {
		d.available = pluginhost.DisplayAvailable(ctx, d.host)
		d.nextProbe = time.Now().Add(time.Minute)
	}
	return d.available
}

func desktopOperation(intent string, live bool) string {
	if live {
		if intent == "view" {
			return "[LIVE DISPLAY VIEW] view the primary display"
		}
		return "[LIVE DISPLAY CONTROL - WILL MOVE MOUSE/KEYBOARD] grant " + intent + " control"
	}
	return "[SYNTHETIC] " + map[string]string{
		"view":  "view synthetic video",
		"human": "view synthetic video and take human control",
		"ai":    "view synthetic video and grant AI control",
	}[intent]
}

// Deliberately separate from console.Service, Portal, push, permissive
// policy modes and late grants. Only the interactive local terminal can
// answer, once, for this exact request. A stale line cannot approve another.
type desktopPrompt struct {
	ctx           context.Context
	fp, operation string
	decision      chan bool
}

func (d *desktopExtensions) confirm(ctx context.Context, fp, op string) bool {
	if d.prompts == nil || !localuser.Ordinary() || ctx.Err() != nil {
		return false
	}
	wait, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	prompt := desktopPrompt{wait, fp, op, make(chan bool, 1)}
	// Let the single reader atomically retire an expired ID or refuse
	// a concurrent request. Never queue behind another live approval.
	var stopped <-chan struct{}
	if d.ctx != nil {
		stopped = d.ctx.Done()
	}
	select {
	case d.prompts <- prompt:
	case <-stopped:
		return false
	case <-wait.Done():
		return false
	}
	select {
	case ok := <-prompt.decision:
		return ok && wait.Err() == nil && (d.ctx == nil || d.ctx.Err() == nil)
	case <-stopped:
		return false
	case <-wait.Done():
		return false
	}
}

func (a *Agent) openDesktop(p pluginhost.Peer, r pluginhost.OpenRequest, stream pluginhost.Stream) error {
	d := &a.extensions.desktop
	if d.ctx == nil || d.ctx.Err() != nil {
		return pluginhost.ErrDenied
	}
	d.active.Add(1)
	defer d.active.Add(-1)
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	defer context.AfterFunc(d.ctx, cancel)()
	intent, ok := r.DesktopIntent()
	if !ok || !a.extensionTrusted(p.Fingerprint()) || d.platform(ctx) == "" || desktop.CheckCaptureSession() != nil {
		return pluginhost.ErrDenied
	}
	if r.IsDisplay() {
		if !d.display {
			return pluginhost.ErrDenied
		}
		if intent != "view" && d.control.CoolingDown() {
			return pluginhost.ErrCooldown
		}
	}
	op := desktopOperation(intent, r.IsDisplay())
	epoch := d.control.Epoch()
	if !d.confirm(ctx, p.Fingerprint(), op) || !a.extensionTrusted(p.Fingerprint()) {
		return pluginhost.ErrDenied
	}
	var bound pluginhost.OpenRequest
	var err error
	if r.IsDisplay() {
		bound, err = d.control.BindDisplay(ctx, d.host, p, r, epoch)
	} else {
		bound, err = d.control.BindDesktop(ctx, p, r, epoch)
	}
	if err != nil {
		return err
	}
	defer bound.ReleaseDesktop()
	v, err := d.gate.Admit(ctx, p, bound)
	if err != nil {
		return err
	}
	defer d.gate.Revoke(v.ID())
	return d.host.Open(ctx, v, stream)
}

const writerBusy = "desktop writer unavailable; no input was queued or replayed"

func rejectWriter(conn io.Writer, id string) {
	_ = desktop.WriteResult(conn, protocol.DesktopResult{RequestID: id, Status: "rejected", Error: writerBusy, FailedIndex: -1}, nil)
}

func (a *Agent) beginDesktopAction(ctx context.Context, fp string) (context.Context, func(), error) {
	d := &a.extensions.desktop
	if d.control == nil {
		// No plugins exist in privileged/service or unsupported processes.
		return ctx, func() {}, nil
	}
	epoch := d.control.Epoch()
	action, release, err := d.control.BeginAction(ctx, epoch, false)
	if err == pluginhost.ErrDenied && d.confirm(ctx, fp, "resume native desktop commands after control stopped") {
		return d.control.BeginAction(ctx, epoch, true)
	}
	return action, release, err
}
