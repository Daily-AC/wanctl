package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/transport"
)

type extensionConn struct {
	*tls.Conn
	stop context.CancelFunc
	once sync.Once
	err  error
}

func (e *extensionConn) Close() error {
	// Revocation and the mux reader can race to close the same channel.
	// Both must wait for the HTTP carrier to deliver its final /h/close.
	e.once.Do(func() {
		e.stop()
		e.err = closeTLSConn(e.Conn)
	})
	return e.err
}

// DialExtension transfers exclusive ownership of a fresh pinned mTLS channel
// to the extension negotiator. Its first application frame must be ext_hello.
// There is deliberately no connLease, pipeline, LAN ticket or pool return.
func (c *Client) DialExtension(ctx context.Context, target string) (io.ReadWriteCloser, error) {
	if c.workspaceLink != nil || strings.TrimSpace(target) == "" {
		return nil, errors.New("extension_denied")
	}
	nc, canonical, err := c.dialTarget(withSkipLANDirect(ctx), target)
	if err != nil {
		return nil, err
	}
	hs, cancel := context.WithTimeout(ctx, deviceHandshakeTimeout)
	defer cancel()
	dr, err := transport.ClientHandshake(hs, nc, pinName(canonical), c.id, c.known)
	if err != nil {
		return nil, err
	}
	if dr.FirstSeen {
		_ = dr.Conn.Close()
		return nil, &TrustRequiredError{Target: canonical, Fingerprint: dr.PeerFP}
	}
	// A logout or pin replacement in another terminal also invalidates
	// an already connected tunnel.
	current := func() bool {
		return (!c.storedToken || config.StoredToken() == c.token) && c.known.CurrentlyTrusted(pinName(canonical), dr.PeerFP)
	}
	if !current() {
		_ = closeTLSConn(dr.Conn)
		return nil, errors.New("extension_denied")
	}
	ctx, stop := context.WithCancel(ctx)
	channel := &extensionConn{Conn: dr.Conn, stop: stop}
	go func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !current() {
					_ = channel.Close()
					return
				}
			}
		}
	}()
	return channel, nil
}
