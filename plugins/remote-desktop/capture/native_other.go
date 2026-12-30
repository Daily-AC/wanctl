//go:build (!darwin && !windows) || (darwin && !cgo) || (windows && !amd64 && !arm64)

package capture

func Preflight() error        { return ErrUnsupported }
func Native() (Source, error) { return nil, ErrUnsupported }
