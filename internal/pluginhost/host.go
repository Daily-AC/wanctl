package pluginhost

import (
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"sync"
	"time"

	"wanctl/internal/localuser"
)

var ErrPrivilegedHostDisabled = errors.New("privileged_host_disabled")

type Host interface {
	List(context.Context) ([]Descriptor, error)
	Install(context.Context, Bundle) (Descriptor, error)
	Start(context.Context, string) (io.Closer, error)
	Open(context.Context, VerifiedGrant, Stream) error
}

type Options struct {
	EnableDisplay bool
	Dir           string
	HostVersion   string
	RevokedKeys   []string
	Gate          Gate
}

type Bundle struct {
	Manifest, Signature []byte
	Artifact            io.Reader
}

type Descriptor struct {
	ID, Version   string
	Ops, Requires []string
}

func descriptor(m Manifest) Descriptor { return Descriptor{m.ID, m.Version, m.Ops, m.Requires} }

// DisabledHost has no options, filesystem hooks, or fallback launcher.
type DisabledHost struct{}

func (DisabledHost) List(context.Context) ([]Descriptor, error) {
	return nil, ErrPrivilegedHostDisabled
}
func (DisabledHost) Install(context.Context, Bundle) (Descriptor, error) {
	return Descriptor{}, ErrPrivilegedHostDisabled
}
func (DisabledHost) Start(context.Context, string) (io.Closer, error) {
	return nil, ErrPrivilegedHostDisabled
}
func (DisabledHost) Open(context.Context, VerifiedGrant, Stream) error {
	return ErrPrivilegedHostDisabled
}

func disabled() bool {
	return (runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "windows") || !localuser.Ordinary()
}

// NewHost checks kernel identity before inspecting configuration or touching
// the installation directory. Every runtime entry repeats the check in case
// the host's identity changed.
func NewHost(opts Options) Host {
	if disabled() {
		return DisabledHost{}
	}
	opts.RevokedKeys = slices.Clone(opts.RevokedKeys)
	return &userHost{opts: opts, running: make(map[*process]string)}
}

type userHost struct {
	opts    Options
	mu      sync.Mutex
	running map[*process]string
}

// Start checks compatibility and starts a child, but deliberately exposes no
// raw stdin, stdout, path, or invocation interface. Open requires a grant.
func (h *userHost) Start(ctx context.Context, id string) (io.Closer, error) {
	if disabled() {
		return nil, ErrPrivilegedHostDisabled
	}
	p, err := h.start(ctx, id, "", "")
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (h *userHost) Open(ctx context.Context, v VerifiedGrant, remote Stream) error {
	if disabled() {
		return ErrPrivilegedHostDisabled
	}
	wire, ok := remote.(*muxStream)
	gate := h.opts.Gate
	if !ok || gate == nil || v.g == nil || gate.Recheck(ctx, v) != nil || !v.g.used.CompareAndSwap(false, true) {
		return ErrDenied
	}
	defer gate.Revoke(v.ID())
	r := v.g.request
	// The only legal rewrite is the local arbiter appending its own epoch.
	// Even an identical request on another SID, peer or deadline is distinct.
	expected := r
	if r.Plugin == "remote-desktop" {
		if !r.DesktopAuthorized(v.g.peer) {
			_ = wire.Reset(Denied)
			return ErrDenied
		}
		expected = r.desktop.wire
	}
	if wire.mux.peer != v.g.peer || wire.id != r.streamID || wire.request != expected ||
		wire.ctx.Err() != nil || r.Plugin == "tunnel" {
		_ = wire.Reset(Denied)
		return ErrDenied
	}

	err := h.runChild(ctx, v, wire)
	// FIN is a cleanup barrier. Never let the controller observe a clean
	// end while the process, grant or writer can still be used.
	gate.Revoke(v.ID())
	if r.desktop != nil {
		if releaseErr := r.ReleaseDesktop(); err == nil {
			err = releaseErr
		}
	}
	if err != nil {
		_ = wire.Reset(Failed)
		return err
	}
	if err := wire.CloseWrite(); err != nil {
		return err
	}
	return wire.Close()
}

func (h *userHost) runChild(parent context.Context, v VerifiedGrant, wire *muxStream) error {
	r := v.g.request
	ctx, cancel := context.WithDeadline(parent, r.Deadline)
	defer cancel()
	defer context.AfterFunc(v.g.ctx, cancel)()
	defer context.AfterFunc(wire.ctx, cancel)()
	if r.desktop != nil {
		defer context.AfterFunc(r.desktop.ctx, cancel)()
	}
	var p *process
	if r.desktop != nil && r.desktop.child != nil {
		p = r.desktop.child
		if p.host != h || !h.opts.EnableDisplay || p.display != r.Method {
			return ErrDenied
		}
	} else {
		var err error
		p, err = h.start(ctx, r.Plugin, r.Method, "")
		if err != nil {
			return err
		}
	}
	defer p.Close()
	gate := h.opts.Gate
	if disabled() || gate.Recheck(ctx, v) != nil {
		return ErrDenied
	}
	local, err := p.mux.Open(ctx, r)
	if err != nil {
		return err
	}
	defer local.Close()
	if disabled() || gate.Recheck(ctx, v) != nil {
		return ErrDenied
	}
	if err := wire.accept(); err != nil {
		return err
	}
	accepted := time.Now()
	return bridge(ctx, wire, local, func() bool {
		return !disabled() && (r.desktop == nil || wire.desktopAlive(accepted)) && gate.Recheck(ctx, v) == nil
	})
}

func bridge(ctx context.Context, remote, child Stream, current func() bool) error {
	results := make(chan error, 2)
	go func() {
		_, err := io.Copy(child, remote)
		if err == nil {
			err = child.CloseWrite()
		}
		results <- err
	}()
	go func() {
		_, err := io.Copy(remote, child)
		results <- err
	}()
	tick := time.NewTicker(ruleCheckPeriod)
	defer tick.Stop()
	var result error
	for completed := 0; completed < 2; {
		select {
		case result = <-results:
			completed++
		case <-ctx.Done():
			result = ctx.Err()
		case <-tick.C:
			if !current() {
				result = ErrDenied
			}
		}
		if result != nil {
			_ = remote.Reset(Cancelled)
			_ = child.Reset(Cancelled)
			for ; completed < 2; completed++ {
				<-results
			}
			return result
		}
	}
	if !current() {
		return ErrDenied
	}
	return ctx.Err()
}
