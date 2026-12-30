//go:build !darwin && !windows

package capture

func Native() (Source, error) { return nil, ErrUnavailable }
