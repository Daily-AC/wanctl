//go:build darwin

package capture

// Reserve ScreenCaptureKit for a foreground user with Screen Recording
// permission and an installed local stop monitor.
func Native() (Source, error) { return nil, ErrUnavailable }
