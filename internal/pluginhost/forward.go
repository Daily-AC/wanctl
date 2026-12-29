package pluginhost

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"
)

const (
	// The device also enforces this across independent muxes, before DNS.
	MaxTunnelStreams = maxStreams
	tunnelByteLimit  = 64 << 20
	tunnelIdle       = 30 * time.Second
	ruleCheckPeriod  = 100 * time.Millisecond
)

// The built-in tunnel ships in the agent binary. It has no install path, no
// script or child process, and cannot dispatch any other signed operation.
type tunnelHost struct{ gate Gate }

func NewTunnelHost(gate Gate) Host {
	if disabled() {
		return DisabledHost{}
	}
	return &tunnelHost{gate: gate}
}

func (h *tunnelHost) List(context.Context) ([]Descriptor, error) {
	if disabled() {
		return nil, ErrPrivilegedHostDisabled
	}
	return []Descriptor{{ID: "tunnel", Version: "1", Ops: []string{"connect"}, Requires: []string{NetworkConnect}}}, nil
}

func (h *tunnelHost) Install(context.Context, Bundle) (Descriptor, error) {
	if disabled() {
		return Descriptor{}, ErrPrivilegedHostDisabled
	}
	return Descriptor{}, ErrDenied
}

func (h *tunnelHost) Start(context.Context, string) (io.Closer, error) {
	if disabled() {
		return nil, ErrPrivilegedHostDisabled
	}
	return nil, ErrDenied
}

func (h *tunnelHost) Open(ctx context.Context, v VerifiedGrant, remote Stream) error {
	if disabled() {
		return ErrPrivilegedHostDisabled
	}
	s, ok := remote.(*muxStream)
	if !ok || h.gate == nil || v.g == nil || h.gate.Recheck(ctx, v) != nil || !v.g.used.CompareAndSwap(false, true) {
		return ErrDenied
	}
	defer h.gate.Revoke(v.ID())
	// Only the device may turn a wire hostname into a numeric grant resource.
	// Bind both names, the original listener and the exact authenticated stream.
	r, wire := v.g.request, s.request
	dst := r.Forward.Target
	if s.mux.peer != v.g.peer || r.streamID != s.id || r.RequestID != wire.RequestID || r.Plugin != wire.Plugin ||
		r.Method != wire.Method || r.Capability() != NetworkConnect || !r.Deadline.Equal(wire.Deadline) ||
		r.Forward.Bind != wire.Forward.Bind || dst.Requested() != wire.Resource || dst.Endpoint().String() != r.Resource ||
		s.ctx.Err() != nil {
		return ErrDenied
	}
	dial, cancel := context.WithTimeout(v.g.ctx, 5*time.Second)
	stop := context.AfterFunc(s.ctx, cancel)
	conn, err := (&net.Dialer{}).DialContext(dial, "tcp", r.Resource)
	stop()
	cancel()
	if err != nil {
		return err
	}
	defer conn.Close()
	if disabled() || s.ctx.Err() != nil || h.gate.Recheck(ctx, v) != nil {
		return ErrDenied
	}
	if err := s.accept(); err != nil {
		return err
	}
	return forwardTCP(v.g.ctx, conn.(*net.TCPConn), s, tunnelByteLimit, tunnelIdle, func() bool {
		return !disabled() && h.gate.Recheck(ctx, v) == nil
	})
}

// ForwardTCP runs the controller half of one authorized TCP stream. A SOCKS
// listener terminates authentication locally and uses the same operation.
func ForwardTCP(ctx context.Context, socket *net.TCPConn, stream Stream) error {
	s, ok := stream.(*muxStream)
	if !ok {
		return ErrDenied
	}
	return forwardTCP(ctx, socket, s, tunnelByteLimit, tunnelIdle, nil)
}

type halfWriter interface {
	io.Writer
	CloseWrite() error
}

var errTunnelLimit = errors.New("tunnel_limit")

// A FIN is directional. A reset, cancellation, idle timeout, shared byte
// ceiling or policy change must interrupt both reads AND backpressured writes.
func forwardTCP(ctx context.Context, socket *net.TCPConn, s *muxStream, limit int64, idle time.Duration, recheck func() bool) error {
	var remaining atomic.Int64
	remaining.Store(limit)
	activity := make(chan struct{}, 1)
	results := make(chan error, 2)
	pump := func(dst halfWriter, src io.Reader) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				if remaining.Add(-int64(n)) < 0 {
					results <- errTunnelLimit
					return
				}
				if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
					results <- writeErr
					return
				}
				select {
				case activity <- struct{}{}:
				default:
				}
			}
			if err != nil {
				if err == io.EOF {
					err = dst.CloseWrite()
				}
				results <- err
				return
			}
		}
	}
	timer := time.NewTimer(idle)
	defer timer.Stop()
	var check <-chan time.Time
	if recheck != nil {
		ticker := time.NewTicker(ruleCheckPeriod)
		defer ticker.Stop()
		check = ticker.C
	}
	go pump(s, socket)
	go pump(socket, s)
	streamDone := s.done
	var err error
	for pending := 2; pending > 0; {
		select {
		case err = <-results:
			pending--
		case <-activity:
			timer.Reset(idle)
		case <-timer.C:
			err = errTunnelLimit
		case <-check:
			if !recheck() {
				err = ErrDenied
			}
		case <-ctx.Done():
			err = ctx.Err()
		case <-streamDone:
			// An orderly close may leave a final buffered response to drain.
			if s.err != io.EOF {
				err = s.err
			}
			streamDone = nil
		}
		if err != nil {
			_ = socket.Close()
			_ = s.Reset(Revoked)
			for ; pending > 0; pending-- {
				<-results
			}
			return err
		}
	}
	return s.Close()
}
