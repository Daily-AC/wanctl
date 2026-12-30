package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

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

// DesktopDevice is a live owner route and its locally observed certificate.
// The fingerprint is a dial precondition and never a presentation field.
type DesktopDevice struct {
	Target, Name, Platform string
	Synthetic, Display     bool
	pin                    string
}

// DesktopDevices performs one aggregate relay query. Never resolve aliases,
// dial devices, load shares or infer a grant from the capability hint.
func (c *Client) DesktopDevices(ctx context.Context) ([]DesktopDevice, error) {
	if c.workspaceLink != nil || c.known == nil {
		return nil, errors.New("extension_denied")
	}
	pins := make(map[string]string)
	for _, p := range c.known.List() {
		if _, exists := pins[p.Name]; exists || !transport.ValidFingerprint(p.Fingerprint) {
			pins[p.Name] = ""
		} else {
			pins[p.Name] = p.Fingerprint
		}
	}
	if len(pins) == 0 {
		return nil, nil
	}
	info, err := c.peerInfo(ctx)
	if err != nil {
		return nil, err
	}
	if strings.Contains(info.Namespace, "/") || strings.IndexFunc(info.Namespace, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, errors.New("invalid_owner")
	}
	var devices []DesktopDevice
	for _, id := range info.Devices {
		target := info.Namespace + "/" + id
		pin := pins[target]
		if pin == "" || len(target) > 512 || !transport.ValidDeviceID(id) {
			continue
		}
		var platform string
		synth, display := info.Desktop[id], info.Display[id]
		if display != "darwin" && display != "windows" {
			display = ""
		}
		if synth != "" && display != "" && synth != display {
			continue
		}
		selected := synth
		if selected == "" {
			selected = display
		}
		switch selected {
		case "darwin":
			platform = "macOS"
		case "windows":
			platform = "Windows"
		case "linux":
			platform = "Linux"
		default:
			continue
		}
		name := strings.TrimSpace(info.Aliases[id])
		if name == "" || len(name) > 256 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			name = id
		}
		devices = append(devices, DesktopDevice{Target: target, Name: name, Platform: platform, pin: pin, Synthetic: synth != "", Display: display != ""})
		delete(pins, target)
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].Target < devices[j].Target })
	return devices, nil
}

// DialExtension transfers exclusive ownership of a fresh pinned mTLS channel
// to the extension negotiator. Its first application frame must be ext_hello.
// There is deliberately no connLease, pipeline, LAN ticket or pool return.
func (c *Client) DialExtension(ctx context.Context, target string, selected ...DesktopDevice) (io.ReadWriteCloser, error) {
	if c.workspaceLink != nil || c.known == nil || strings.TrimSpace(target) == "" || len(selected) > 1 ||
		len(selected) == 1 && (c.pool != nil || selected[0].Target != target || selected[0].pin == "" ||
			!c.known.CurrentlyTrusted(target, selected[0].pin)) {
		return nil, errors.New("extension_denied")
	}
	dialer := c
	if len(selected) == 1 {
		// Normal target resolution can migrate a legacy pin, and a normal
		// handshake writes LastSeen. Neither may rewrite the profile being
		// checked for a concurrent logout or replacement. Keep only the
		// selected pin in a per-call store and monitor the real one below.
		pins := transport.NewMemStore()
		if err := pins.Pin(target, selected[0].pin, false); err != nil {
			return nil, err
		}
		base, err := c.activeRelayURL(ctx)
		if err != nil {
			return nil, err
		}
		dialer = NewWith(c.id, pins, base, c.token, c.transport)
		dialer.httpc = c.httpc
	}
	nc, canonical, err := dialer.dialTarget(withSkipLANDirect(ctx), target)
	if err != nil {
		return nil, err
	}
	if len(selected) == 1 && canonical != target {
		_ = nc.Close()
		return nil, errors.New("extension_denied")
	}
	hs, cancel := context.WithTimeout(ctx, deviceHandshakeTimeout)
	defer cancel()
	dr, err := transport.ClientHandshake(hs, nc, pinName(canonical), c.id, dialer.known)
	if err != nil {
		return nil, err
	}
	if len(selected) == 1 && dr.PeerFP != selected[0].pin {
		_ = closeTLSConn(dr.Conn)
		return nil, errors.New("extension_denied")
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
