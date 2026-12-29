//go:build !darwin && !linux && !windows

package localuser

import "os"

const nonblock = 0

func Ordinary() bool                                { return false }
func mkdir(string) error                            { return ErrUnsafe }
func safeComponent(os.FileInfo) bool                { return false }
func Private(string, os.FileInfo, os.FileMode) bool { return false }

func privateHandle(*os.File) bool { return false }

func tryLock(*os.File) error { return ErrUnsafe }
