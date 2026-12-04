package adb

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
)

// TLSConfigFunc lazily supplies the STLS client TLS config.
type TLSConfigFunc func() (*tls.Config, error)

// ErrKeyRejected means adbd rejected our client certificate on STLS.
var ErrKeyRejected = errors.New("adbd does not accept wanctl's key")

// startTLS upgrades the connection to TLS for Android 11+ wireless debugging.
// Under TLS 1.3, client-cert rejection arrives on the first post-handshake read.
func (c *Conn) startTLS(configure TLSConfigFunc) error {
	cfg, err := configure()
	if err != nil {
		return fmt.Errorf("adb: build TLS client config: %w", err)
	}
	if err := c.send(message{Command: cmdStls, Arg0: stlsVersion}); err != nil {
		return err
	}
	tc := tls.Client(c.c, cfg)
	if err := tc.Handshake(); err != nil {
		if isPeerAlert(err) {
			return keyRejected(err)
		}
		return fmt.Errorf("adb: TLS handshake with adbd: %w", err)
	}
	c.c = tc
	return nil
}

func keyRejected(err error) error {
	return fmt.Errorf("adb: TLS handshake with adbd: %w (%w: this device never paired it, or the pairing lapsed — "+
		"Android revokes a pairing that has not connected for 7 days unless Developer options → "+
		"Disable adb authorization timeout is on, and Revoke USB debugging authorizations removes every pairing; "+
		"pair again from the portal, Device settings → ADB pairing)", err, ErrKeyRejected)
}

func isPeerAlert(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "remote error"
}

const stlsVersion = 0x01000000
