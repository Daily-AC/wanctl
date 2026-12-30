//go:build windows && arm64

package capture

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows ARM64 passes the by-value GUID in x0 and x1, flags in w2.
func mftEnumEx(flags uintptr, in, out *[2]windows.GUID, list ***com, count *uint32) uintptr {
	category := videoEncoderCategory()
	hr, _, _ := enumMFT.Call(uintptr(category[0]), uintptr(category[1]),
		flags, uintptr(unsafe.Pointer(in)), uintptr(unsafe.Pointer(out)),
		uintptr(unsafe.Pointer(list)), uintptr(unsafe.Pointer(count)))
	return hr
}
