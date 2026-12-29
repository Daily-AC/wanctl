package config

import (
	"os"

	"golang.org/x/sys/windows"
)

// Open a reparse point itself so validation can refuse it before any I/O.
const cooldownOpenFlags = windows.O_FILE_FLAG_OPEN_REPARSE_POINT

func protectCooldownFile(f *os.File, _ os.FileInfo) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.NumberOfLinks != 1 {
		return errUnsafeCooldownFile
	}
	return nil
}
