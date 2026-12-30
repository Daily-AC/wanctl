package main

import "golang.org/x/sys/unix"

func ordinaryUser() bool {
	uid, effective, saved := unix.Getresuid()
	gid, group, savedGroup := unix.Getresgid()
	if uid <= 0 || uid != effective || uid != saved || gid <= 0 || gid != group || gid != savedGroup {
		return false
	}
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	return unix.Capget(&header, &caps[0]) == nil && caps == [2]unix.CapUserData{}
}
