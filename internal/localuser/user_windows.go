package localuser

import (
	"errors"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type Identity struct {
	SID, Logon string
	Session    uint32
}

func Ordinary() bool {
	_, err := TokenIdentity(windows.GetCurrentProcessToken())
	return err == nil
}

func TokenIdentity(t windows.Token) (Identity, error) {
	var zero Identity
	var elevated, session, uiAccess, n uint32
	query := func(class uint32, value *uint32) bool {
		return windows.GetTokenInformation(t, class, (*byte)(unsafe.Pointer(value)), 4, &n) == nil && n == 4
	}
	if !query(windows.TokenElevation, &elevated) || elevated != 0 ||
		!query(windows.TokenSessionId, &session) || session == 0 || session == ^uint32(0) ||
		!query(windows.TokenUIAccess, &uiAccess) || uiAccess != 0 {
		return zero, ErrUnsafe
	}
	// Reject high-integrity and unknown tokens even if UAC is disabled.
	var integrity struct {
		level windows.Tokenmandatorylabel
		sid   [256]byte
	}
	if windows.GetTokenInformation(t, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&integrity)), uint32(unsafe.Sizeof(integrity)), &n) != nil ||
		n < uint32(unsafe.Sizeof(integrity.level)) || integrity.level.Label.Sid == nil ||
		!integrity.level.Label.Sid.IsWellKnown(windows.WinMediumLabelSid) {
		return zero, ErrUnsafe
	}
	u, err := t.GetTokenUser()
	if err != nil {
		return zero, ErrUnsafe
	}
	sid := u.User.Sid
	if sid == nil || !sid.IsValid() || sid.IsWellKnown(windows.WinLocalSystemSid) ||
		sid.IsWellKnown(windows.WinLocalServiceSid) || sid.IsWellKnown(windows.WinNetworkServiceSid) {
		return zero, ErrUnsafe
	}
	groups, err := t.GetTokenGroups()
	if err != nil {
		return zero, ErrUnsafe
	}
	id := Identity{SID: sid.String(), Session: session}
	for _, g := range groups.AllGroups() {
		if g.Sid == nil || g.Sid.IsWellKnown(windows.WinServiceSid) {
			return zero, ErrUnsafe
		}
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
			id.Logon = g.Sid.String()
		}
	}
	if id.SID == "" || id.Logon == "" {
		return zero, ErrUnsafe
	}
	return id, nil
}

const nonblock = 0

func mkdir(path string) error {
	id, err := TokenIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + id.SID + ")")
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	return windows.CreateDirectory(p, &sa)
}

func safeComponent(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func Private(path string, info os.FileInfo, _ os.FileMode) bool {
	if !safeComponent(info) {
		return false
	}
	id, err := TokenIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || owner.String() != id.SID {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil || dacl.AceCount != 1 {
		return false
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	return windows.GetAce(dacl, 0, &ace) == nil && ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE &&
		(*windows.SID)(unsafe.Pointer(&ace.SidStart)).String() == id.SID
}

func privateHandle(f *os.File) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) == nil &&
		info.NumberOfLinks == 1 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func tryLock(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return ErrLocked
	}
	return err
}
