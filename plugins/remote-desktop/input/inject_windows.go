//go:build windows && (amd64 || arm64)

package input

import (
	"runtime"
	"unsafe"
)

type windowsInjector struct{}

var virtualKeys = map[string]uint16{
	"ArrowLeft": 37, "ArrowUp": 38, "ArrowRight": 39, "ArrowDown": 40, "Enter": 13, "Backspace": 8,
	"Space": 32, "Tab": 9, "Delete": 46, "Home": 36, "End": 35, "PageUp": 33, "PageDown": 34, "ShiftLeft": 160, "ShiftRight": 161,
}

type winInput struct {
	Kind uint32
	Data [4]uint64
}
type mouseInput struct {
	X, Y              int32
	Data, Flags, Time uint32
	Extra             uintptr
}
type keyInput struct {
	VK, Scan    uint16
	Flags, Time uint32
	Extra       uintptr
}

func (windowsInjector) Post(e Event, tag uint64) error {
	var in winInput
	if e.Code != "" {
		in.Kind = 1
		key := (*keyInput)(unsafe.Pointer(&in.Data))
		key.Extra = uintptr(tag)
		key.VK = virtualKeys[e.Code]
		if key.VK == 0 {
			key.VK = uint16(e.Code[len(e.Code)-1])
		}
		if key.VK >= 33 && key.VK <= 46 {
			key.Flags = 1
		}
		if e.Type == "keyup" {
			key.Flags |= 2
		}
	} else {
		ptr := (*mouseInput)(unsafe.Pointer(&in.Data))
		ptr.Extra = uintptr(tag)
		if !e.Release {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			if dpi := user.NewProc("SetThreadDpiAwarenessContext"); dpi.Find() == nil {
				old, _, _ := dpi.Call(^uintptr(3))
				if old != 0 {
					defer dpi.Call(old)
				}
			}
			metric := func(id uintptr) int { v, _, _ := user.NewProc("GetSystemMetrics").Call(id); return int(int32(v)) }
			w, h, vw, vh := metric(0), metric(1), metric(78), metric(79)
			if w < 2 || h < 2 || vw < w || vh < h {
				return ErrDenied
			}
			ptr.X = int32(Absolute(e.X, w, metric(76), vw))
			ptr.Y = int32(Absolute(e.Y, h, metric(77), vh))
			ptr.Flags = 0xC001
		}
		switch e.Type {
		case "pointerdown":
			ptr.Flags |= [3]uint32{2, 32, 8}[e.Button]
		case "pointerup":
			ptr.Flags |= [3]uint32{4, 64, 16}[e.Button]
		}
	}
	n, _, _ := user.NewProc("SendInput").Call(1, uintptr(unsafe.Pointer(&in)), unsafe.Sizeof(in))
	if n != 1 {
		return ErrDenied
	}
	return nil
}
