package main

import (
	"golang.org/x/sys/unix"
	"os"
)

func ordinaryUser() bool {
	return os.Getuid() > 0 && os.Getuid() == os.Geteuid() &&
		os.Getgid() > 0 && os.Getgid() == os.Getegid() && !unix.Issetugid()
}
