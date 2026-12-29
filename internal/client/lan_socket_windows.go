package client

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// ConnectEx can return either a Win32 completion error or a Winsock error.
// The POSIX constants in syscall are synthetic on Windows.
func lanRefused(err error) bool {
	return errors.Is(err, windows.ERROR_CONNECTION_REFUSED) ||
		errors.Is(err, windows.WSAECONNREFUSED) || errors.Is(err, syscall.ECONNREFUSED)
}

func lanBindAddressError(err error) bool {
	return errors.Is(err, windows.WSAEADDRNOTAVAIL) || errors.Is(err, windows.WSAEADDRINUSE) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EADDRINUSE)
}
