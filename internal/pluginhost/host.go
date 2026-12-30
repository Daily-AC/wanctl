package pluginhost

import (
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"sync"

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
	Dir         string
	HostVersion string
	RevokedKeys []string
	Gate        Gate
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
	p, err := h.start(ctx, id, "")
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (h *userHost) Open(ctx context.Context, v VerifiedGrant, remote Stream) error {
	if disabled() {
		return ErrPrivilegedHostDisabled
	}
	gate := h.opts.Gate
	if gate == nil || v.g == nil || remote == nil || gate.Recheck(ctx, v) != nil || !v.g.used.CompareAndSwap(false, true) {
		return ErrDenied
	}
	defer gate.Revoke(v.ID())
	r := v.g.request
	ctx, cancel := context.WithDeadline(ctx, r.Deadline)
	defer cancel()
	stop := context.AfterFunc(v.g.ctx, cancel)
	defer stop()
	if wire, ok := remote.(*muxStream); ok {
		// Bind the grant to the exact operation and resource accepted on the
		// authenticated connection. A reset also interrupts child startup.
		req := wire.request
		if req.RequestID != r.RequestID || req.Plugin != r.Plugin || req.Method != r.Method || req.Resource != r.Resource || wire.ctx.Err() != nil {
			_ = remote.Reset(Denied)
			return ErrDenied
		}
		stopWire := context.AfterFunc(wire.ctx, cancel)
		defer stopWire()
	}
	p, err := h.start(ctx, r.Plugin, r.Method)
	if err != nil {
		remote.Reset(Failed)
		return err
	}
	defer p.Close()
	if gate.Recheck(ctx, v) != nil {
		remote.Reset(Revoked)
		return ErrDenied
	}
	local, err := p.mux.Open(ctx, r)
	if err != nil {
		remote.Reset(Failed)
		return err
	}
	defer local.Close()
	if gate.Recheck(ctx, v) != nil {
		remote.Reset(Revoked)
		return ErrDenied
	}
	return bridge(ctx, remote, local)
}

func bridge(ctx context.Context, a, b Stream) error {
	results := make(chan error, 2)
	pump := func(dst, src Stream) {
		_, err := io.Copy(dst, src)
		if err == nil {
			err = dst.CloseWrite()
		}
		results <- err
	}
	go pump(a, b)
	go pump(b, a)
	var result error
	for completed := 0; completed < 2; {
		select {
		case err := <-results:
			completed++
			if err != nil {
				result = err
			}
		case <-ctx.Done():
			result = ctx.Err()
		}
		if result != nil {
			_ = a.Reset(Cancelled)
			_ = b.Reset(Cancelled)
			for ; completed < 2; completed++ {
				<-results
			}
			return result
		}
	}
	return a.Close()
}
