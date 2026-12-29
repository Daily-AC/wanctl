package clientd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"wanctl/internal/localuser"
	"wanctl/internal/release"
)

func (ep *endpoint) locate() error {
	id, err := localuser.TokenIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		return ErrAuth
	}
	name := "wanctl-client-" + id.Logon + "-" + ep.scope[:32]
	ep.address = `\\.\pipe\` + name
	ep.dir = filepath.Join(ep.config, name)
	return nil
}

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
}

// Check the kernel-reported peer on both ends, before exchanging a nonce.
// Keep the process handle open through token and image checks.
func verifyPipe(h windows.Handle, server bool) error {
	query := windows.GetNamedPipeServerProcessId
	if server {
		query = windows.GetNamedPipeClientProcessId
	}
	var pid uint32
	if query(h, &pid) != nil || pid == 0 {
		return ErrAuth
	}
	p, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ErrAuth
	}
	defer windows.CloseHandle(p)
	var t windows.Token
	if windows.OpenProcessToken(p, windows.TOKEN_QUERY, &t) != nil {
		return ErrAuth
	}
	defer t.Close()
	peer, err := localuser.TokenIdentity(t)
	if err != nil {
		return ErrAuth
	}
	me, err := localuser.TokenIdentity(windows.GetCurrentProcessToken())
	if err != nil || peer != me {
		return ErrAuth
	}
	path := make([]uint16, 32768)
	n := uint32(len(path))
	if windows.QueryFullProcessImageName(p, 0, &path[0], &n) != nil {
		return ErrAuth
	}
	exe, err := localuser.Executable()
	if err != nil {
		return ErrAuth
	}
	want, err := os.Stat(exe)
	if err != nil {
		return ErrAuth
	}
	actual := windows.UTF16ToString(path[:n])
	got, err := os.Stat(actual)
	if err != nil {
		return ErrAuth
	}
	if !os.SameFile(want, got) {
		if !server {
			return ErrAuth
		}
		name, err := windows.UTF16PtrFromString(actual)
		if err != nil {
			return ErrAuth
		}
		fh, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			return ErrAuth
		}
		image := os.NewFile(uintptr(fh), actual)
		defer image.Close()
		var info windows.ByHandleFileInformation
		pinned, err := image.Stat()
		if err != nil || !os.SameFile(got, pinned) || windows.GetFileInformationByHandle(fh, &info) != nil ||
			info.NumberOfLinks != 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
			!signedPipeSibling(server, exe, actual, image, release.TrustedPublicKeys) {
			return ErrAuth
		}
	}
	var again uint32
	if query(h, &again) != nil || again != pid {
		return ErrAuth
	}
	return nil
}

func (ep endpoint) dial(ctx context.Context) (connection, error) {
	name, err := windows.UTF16PtrFromString(ep.address)
	if err != nil {
		return nil, err
	}
	for {
		// Request only data access, never FILE_CREATE_PIPE_INSTANCE.
		h, err := windows.CreateFile(name, windows.FILE_GENERIC_READ|windows.FILE_WRITE_DATA, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil, errAbsent
		}
		if errors.Is(err, windows.ERROR_PIPE_BUSY) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		if err != nil {
			return nil, ErrAuth
		}
		if err := verifyPipe(h, false); err != nil {
			windows.CloseHandle(h)
			return nil, err
		}
		return os.NewFile(uintptr(h), "clientd"), nil
	}
}

type pipeListener struct {
	next windows.Handle
	name *uint16
	sa   windows.SecurityAttributes
}

func (ep endpoint) listen(context.Context) (listener, error) {
	id, err := localuser.TokenIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		return nil, ErrAuth
	}
	// Further instances also need FILE_CREATE_PIPE_INSTANCE on this DACL.
	// No SYSTEM, Administrators, Everyone, or inherited ACEs.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GRGW;;;" + id.SID + ")")
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(ep.address)
	if err != nil {
		return nil, err
	}
	l := &pipeListener{name: name, sa: windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}}
	l.next, err = l.create(windows.FILE_FLAG_FIRST_PIPE_INSTANCE)
	if err != nil {
		return nil, err
	}
	return l, nil
}

func (l *pipeListener) create(flags uint32) (windows.Handle, error) {
	return windows.CreateNamedPipe(l.name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED|flags,
		windows.PIPE_REJECT_REMOTE_CLIENTS|windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		windows.PIPE_UNLIMITED_INSTANCES, 65536, 65536, 0, &l.sa)
}

func (l *pipeListener) accept(ctx context.Context) (connection, error) {
	h := l.next
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(event)
	ov := &windows.Overlapped{HEvent: event}
	err = windows.ConnectNamedPipe(h, ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { windows.CancelIoEx(h, ov); close(done) })
		var n uint32
		err = windows.GetOverlappedResult(h, ov, &n, true)
		if !stop() {
			<-done
		}
	}
	if err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) && !errors.Is(err, windows.ERROR_NO_DATA) {
		return nil, err
	}
	// Create the next instance before publishing or closing this one, keeping
	// continuous ownership of the pipe name even across failed peer checks.
	next, err := l.create(0)
	if err != nil {
		return nil, err
	}
	l.next = next
	if err := verifyPipe(h, true); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return os.NewFile(uintptr(h), "clientd"), nil
}

func (l *pipeListener) Close() error { return windows.CloseHandle(l.next) }
