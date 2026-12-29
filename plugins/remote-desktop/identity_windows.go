package main

import (
	"golang.org/x/sys/windows"
	"unsafe"
)

func ordinaryUser() bool {
	t := windows.GetCurrentProcessToken()
	var size, elevated, session, ui uint32
	read := func(class uint32, out *uint32) bool {
		return windows.GetTokenInformation(t, class, (*byte)(unsafe.Pointer(out)), 4, &size) == nil && size == 4
	}
	if !read(windows.TokenSessionId, &session) || session == 0 || session == ^uint32(0) ||
		!read(windows.TokenElevation, &elevated) || elevated != 0 ||
		!read(windows.TokenUIAccess, &ui) || ui != 0 {
		return false
	}
	var integrity struct {
		level windows.Tokenmandatorylabel
		sid   [256]byte
	}
	if windows.GetTokenInformation(t, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&integrity)), uint32(unsafe.Sizeof(integrity)), &size) != nil ||
		size < uint32(unsafe.Sizeof(integrity.level)) || integrity.level.Label.Sid == nil ||
		!integrity.level.Label.Sid.IsWellKnown(windows.WinMediumLabelSid) {
		return false
	}
	user, err := t.GetTokenUser()
	if err != nil {
		return false
	}
	sid := user.User.Sid
	if sid == nil || !sid.IsValid() || sid.IsWellKnown(windows.WinLocalSystemSid) ||
		sid.IsWellKnown(windows.WinLocalServiceSid) || sid.IsWellKnown(windows.WinNetworkServiceSid) {
		return false
	}
	groups, err := t.GetTokenGroups()
	if err != nil {
		return false
	}
	interactive := false
	for _, g := range groups.AllGroups() {
		if g.Sid == nil || g.Sid.IsWellKnown(windows.WinServiceSid) {
			return false
		}
		if g.Sid.IsWellKnown(windows.WinInteractiveSid) {
			interactive = true
		}
	}
	return interactive
}
