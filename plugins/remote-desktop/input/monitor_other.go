//go:build (!darwin && !windows) || (darwin && !cgo) || (windows && !amd64 && !arm64)

package input

func Arm(*Monitor) (Injector, func(), error) { return nil, nil, ErrMonitor }
