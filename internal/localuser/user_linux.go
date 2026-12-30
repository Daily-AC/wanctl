package localuser

import "golang.org/x/sys/unix"

func Ordinary() bool {
	uid, euid, suid := unix.Getresuid()
	gid, egid, sgid := unix.Getresgid()
	if uid <= 0 || uid != euid || uid != suid || gid <= 0 || gid != egid || gid != sgid {
		return false
	}
	// v3 covers both 32-bit portions, including capabilities above CAP_SETFCAP.
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	return unix.Capget(&hdr, &caps[0]) == nil && caps == [2]unix.CapUserData{}
}
