//go:build windows && amd64

package capture

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows x64 passes the by-value GUID indirectly through RCX.
func mftEnumEx(flags uintptr, in, out *[2]windows.GUID, list ***com, count *uint32) uintptr {
	category := videoEncoderCategory()
	hr, _, _ := enumMFT.Call(uintptr(unsafe.Pointer(&category)),
		flags, uintptr(unsafe.Pointer(in)), uintptr(unsafe.Pointer(out)),
		uintptr(unsafe.Pointer(list)), uintptr(unsafe.Pointer(count)))
	return hr
}
