package clientd

import "golang.org/x/sys/unix"

func peerUID(fd, uid int) bool {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	return err == nil && int(cred.Uid) == uid
}
