//go:build !windows

package main

import "os"

func replaceBinary(src, dst string) error { return os.Rename(src, dst) }
func removeReplacedBinaries(string)       {}
