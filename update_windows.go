//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// replaceBinary moves a running .exe aside to <dst>.old (or timestamped backup
// if .old is still executing, e.g. __supervise) before renaming src into place.
func replaceBinary(src, dst string) error {
	removeReplacedBinaries(dst)
	old := dst + ".old"
	if _, err := os.Lstat(old); err == nil {
		old = dst + ".old-" + time.Now().Format("20060102-150405")
	}
	if err := os.Rename(dst, old); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", dst, old, err)
	}
	if err := os.Rename(src, dst); err != nil {
		_ = os.Rename(old, dst)
		return fmt.Errorf("rename %s -> %s: %w", src, dst, err)
	}
	return nil
}

func removeReplacedBinaries(dst string) {
	dir, base := filepath.Split(dst)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if name := e.Name(); name == base+".old" || strings.HasPrefix(name, base+".old-") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}
