package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// termuxSelf stores the real binary path inserted by Termux's libtermux-exec.so
// linker interception, since os.Executable() reports linker64 there.
var termuxSelf string

// normalizeArgs removes Termux's duplicated absolute argv[1] path (inserted when
// libtermux-exec.so re-execs Go's Android PIE binary via /system/bin/linker64)
// and records it in termuxSelf.
func normalizeArgs(args []string, stat func(string) (fs.FileInfo, error)) []string {
	if runtime.GOOS != "android" || len(args) < 2 || !duplicatedArgv0(args[0], args[1], stat) {
		return args
	}
	termuxSelf = args[1]
	out := make([]string, 0, len(args)-1)
	out = append(out, args[0])
	return append(out, args[2:]...)
}

func duplicatedArgv0(argv0, argv1 string, stat func(string) (fs.FileInfo, error)) bool {
	if argv0 == argv1 && argv0 != "" {
		return true
	}
	if !filepath.IsAbs(argv1) || filepath.Base(argv0) != filepath.Base(argv1) {
		return false
	}
	fi, err := stat(argv1)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

func init() { os.Args = normalizeArgs(os.Args, os.Stat) }

// selfPath returns this binary's path (using termuxSelf under Termux so updates
// never target /apex/.../linker64).
func selfPath() (string, error) {
	if termuxSelf != "" {
		return termuxSelf, nil
	}
	return os.Executable()
}

// selfCommand runs this binary again, invoking it via the Android dynamic linker
// under Termux where untrusted_app cannot directly exec private data files.
func selfCommand(self string, args ...string) *exec.Cmd {
	if termuxSelf == "" {
		return exec.Command(self, args...)
	}
	linker := androidLinker()
	if linker == "" {
		return exec.Command(self, args...)
	}
	cmd := exec.Command(linker)
	cmd.Args = append([]string{self, self}, args...)
	return cmd
}

func androidLinker() string {
	if exe, err := os.Executable(); err == nil && strings.Contains(filepath.Base(exe), "linker") {
		return exe
	}
	for _, p := range []string{"/system/bin/linker64", "/apex/com.android.runtime/bin/linker64"} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}
