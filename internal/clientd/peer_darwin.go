package clientd

import "golang.org/x/sys/unix"

func peerUID(fd, uid int) bool {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	return err == nil && cred.Version == 0 && int(cred.Uid) == uid
}
