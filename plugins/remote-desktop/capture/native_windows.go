//go:build windows

package capture

// Windows Graphics Capture must run in the active interactive session.
// Until the lock/switch and physical input monitors exist, fail closed.
func Native() (Source, error) { return nil, ErrUnavailable }
