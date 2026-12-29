//go:build !windows

package client

import (
	"errors"
	"syscall"
)

func lanRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

func lanBindAddressError(err error) bool {
	return errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EADDRINUSE)
}
