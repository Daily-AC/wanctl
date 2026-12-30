//go:build windows && (amd64 || arm64)

package capture

import (
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32    = windows.NewLazySystemDLL("user32.dll")
	gdi       = windows.NewLazySystemDLL("gdi32.dll")
	d3dCreate = windows.NewLazySystemDLL("d3d11.dll").NewProc("D3D11CreateDevice")
)

// COM interface pointers stay on the capture thread. The GUID and vtable
// slots below are from dxgi1_2.h, d3d11.h, mfobjects.h and mftransform.h.
type com struct{ table *[128]uintptr }

//go:uintptrescapes
func (c *com) call(slot int, args ...uintptr) uint32 {
	hr, _, _ := syscall.SyscallN(c.table[slot], append([]uintptr{uintptr(unsafe.Pointer(c))}, args...)...)
	return uint32(hr)
}
func (c *com) release() {
	if c != nil {
		c.call(2)
	}
}
func guid(s string) *windows.GUID {
	id, err := windows.GUIDFromString("{" + s + "}")
	if err != nil {
		panic("invalid interface constant")
	}
	return &id
}
func (c *com) query(iid string) *com {
	var out *com
	if c.call(0, uintptr(unsafe.Pointer(guid(iid))), uintptr(unsafe.Pointer(&out))) != 0 {
		return nil
	}
	return out
}

func Preflight() error {
	var session uint32
	if windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session) != nil || session == 0 || session != windows.WTSGetActiveConsoleSessionId() {
		return ErrUnavailable
	}
	d, _, _ := user32.NewProc("OpenInputDesktop").Call(0, 0, 1)
	if d == 0 {
		return ErrUnavailable
	}
	defer user32.NewProc("CloseDesktop").Call(d)
	var name [64]uint16
	var size uint32
	ok, _, _ := user32.NewProc("GetUserObjectInformationW").Call(d, 2, uintptr(unsafe.Pointer(&name)), unsafe.Sizeof(name), uintptr(unsafe.Pointer(&size)))
	if ok == 0 || windows.UTF16ToString(name[:]) != "Default" {
		return ErrUnavailable
	}
	if mfStartup.Find() != nil || enumMFT.Find() != nil {
		return ErrEncoder
	}
	return nil
}

func primary() (int, int) {
	get := user32.NewProc("GetSystemMetrics")
	w, _, _ := get.Call(0)
	h, _, _ := get.Call(1)
	return int(w), int(h)
}

type result struct {
	frame []byte
	err   error
}

func Native() (Source, error) {
	if err := Preflight(); err != nil {
		return nil, err
	}
	// One MTA owns all transform, duplication, and DC objects until teardown.
	requests := make(chan bool)
	responses := make(chan result)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(responses)
		if err := windows.CoInitializeEx(0, windows.COINIT_MULTITHREADED); err != nil {
			responses <- result{err: ErrEncoder}
			return
		}
		defer windows.CoUninitialize()
		if hr, _, _ := mfStartup.Call(0x20070, 0); hr != 0 {
			responses <- result{err: ErrEncoder}
			return
		}
		defer mf.NewProc("MFShutdown").Call()
		if dpi := user32.NewProc("SetThreadDpiAwarenessContext"); dpi.Find() == nil {
			old, _, _ := dpi.Call(^uintptr(3))
			if old != 0 {
				defer dpi.Call(old)
			}
		}
		w, h := primary()
		if w < 2 || h < 2 || w > 16384 || h > 16384 {
			responses <- result{err: ErrUnavailable}
			return
		}
		outW, outH := fit(w, h)
		enc := newEncoder(outW, outH, true)
		if enc == nil {
			responses <- result{err: ErrEncoder}
			return
		}
		defer func() { enc.close() }()
		var dx duplication
		defer dx.close()
		useDX := dx.init()
		var last []byte
		responses <- result{}
		for force := range requests {
			if x, y := primary(); x != w || y != h || Preflight() != nil {
				responses <- result{err: ErrUnavailable}
				return
			}
			var data []byte
			if useDX {
				var hr uint32
				data, hr = dx.frame(w, h, outW, outH)
				switch hr {
				case 0:
				case 0x887a0027:
					data = last // DXGI_ERROR_WAIT_TIMEOUT: unchanged desktop
				case 0x887a0026: // DXGI_ERROR_ACCESS_LOST
					dx.close()
					last = nil
					if Preflight() != nil {
						responses <- result{err: ErrUnavailable}
						return
					}
					useDX = dx.init()
					force = true
				default:
					dx.close()
					useDX = false
				}
			}
			if data == nil {
				data = bitBlt(w, h, outW, outH)
			}
			if data == nil || Preflight() != nil {
				responses <- result{err: ErrUnavailable}
				return
			}
			last = data
			b := enc.encode(data, force)
			if len(b) == 0 && enc.events != nil {
				enc.close()
				enc = newEncoder(outW, outH, false)
				if enc != nil {
					b = enc.encode(data, true)
				}
			}
			if len(b) == 0 {
				responses <- result{err: ErrEncoder}
				return
			}
			responses <- result{frame: b}
		}
	}()
	if r := <-responses; r.err != nil {
		return nil, r.err
	}
	return &Video{Encode: func(force bool) ([]byte, error) {
		select {
		case requests <- force:
		case <-responses:
			return nil, ErrUnavailable
		}
		r := <-responses
		return r.frame, r.err
	}, Cleanup: func() { close(requests); <-responses }}, nil
}

type duplication struct{ dev, ctx, dup, staging *com }

func (d *duplication) close() {
	d.staging.release()
	d.dup.release()
	d.ctx.release()
	d.dev.release()
	*d = duplication{}
}
func (d *duplication) init() (ok bool) {
	defer func() {
		if !ok {
			d.close()
		}
	}()
	if d3dCreate.Find() != nil {
		return false
	}
	hr, _, _ := d3dCreate.Call(0, 1, 0, 0x20, 0, 0, 7, uintptr(unsafe.Pointer(&d.dev)), 0, uintptr(unsafe.Pointer(&d.ctx)))
	if hr != 0 {
		return false
	}
	device := d.dev.query("54ec77fa-1377-44e6-8c32-88fd5f44c84c")
	if device == nil {
		return false
	}
	defer device.release()
	var adapter *com
	if device.call(7, uintptr(unsafe.Pointer(&adapter))) != 0 {
		return false
	}
	defer adapter.release()
	for i := uintptr(0); i < 32; i++ {
		var output *com
		if adapter.call(7, i, uintptr(unsafe.Pointer(&output))) != 0 {
			return false
		}
		defer output.release()
		var desc struct {
			Name                     [32]uint16
			Left, Top, Right, Bottom int32
			Attached, Rotation       uint32
			Monitor                  uintptr
		}
		if output.call(7, uintptr(unsafe.Pointer(&desc))) != 0 || desc.Attached == 0 || desc.Left != 0 || desc.Top != 0 || desc.Rotation != 1 {
			continue
		}
		one := output.query("00cddea8-939b-4b83-a340-a685226666cc")
		if one == nil {
			return false
		}
		defer one.release()
		return one.call(22, uintptr(unsafe.Pointer(d.dev)), uintptr(unsafe.Pointer(&d.dup))) == 0
	}
	return false
}

func (d *duplication) frame(w, h, x, y int) ([]byte, uint32) {
	var info [8]uint64
	var res *com
	if hr := d.dup.call(8, 16, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&res))); hr != 0 {
		return nil, hr
	}
	defer d.dup.call(14)
	defer res.release()
	tex := res.query("6f15aaf2-d208-4e89-9ab4-489535d34f9c")
	if tex == nil {
		return nil, 1
	}
	defer tex.release()
	var desc struct{ Width, Height, Mips, Array, Format, Count, Quality, Usage, Bind, CPU, Misc uint32 }
	tex.call(10, uintptr(unsafe.Pointer(&desc)))
	if int(desc.Width) != w || int(desc.Height) != h || desc.Format != 87 {
		return nil, 1
	}
	if d.staging == nil {
		desc.Usage, desc.Bind, desc.CPU, desc.Misc = 3, 0, 0x20000, 0
		if hr := d.dev.call(5, uintptr(unsafe.Pointer(&desc)), 0, uintptr(unsafe.Pointer(&d.staging))); hr != 0 {
			return nil, hr
		}
	}
	d.ctx.call(47, uintptr(unsafe.Pointer(d.staging)), uintptr(unsafe.Pointer(tex)))
	var mapped struct {
		data         *byte
		pitch, depth uint32
	}
	if hr := d.ctx.call(14, uintptr(unsafe.Pointer(d.staging)), 0, 1, 0, uintptr(unsafe.Pointer(&mapped))); hr != 0 {
		return nil, hr
	}
	defer d.ctx.call(15, uintptr(unsafe.Pointer(d.staging)), 0)
	if mapped.pitch < uint32(w*4) || mapped.pitch > 1<<20 {
		return nil, 1
	}
	return nv12(unsafe.Slice(mapped.data, int(mapped.pitch)*h), int(mapped.pitch), w, h, x, y), 0
}

func bitBlt(w, h, x, y int) []byte {
	dc, _, _ := user32.NewProc("GetDC").Call(0)
	if dc == 0 {
		return nil
	}
	defer user32.NewProc("ReleaseDC").Call(0, dc)
	mem, _, _ := gdi.NewProc("CreateCompatibleDC").Call(dc)
	if mem == 0 {
		return nil
	}
	defer gdi.NewProc("DeleteDC").Call(mem)
	info := [11]int32{40, int32(w), -int32(h), 32<<16 | 1}
	var bits *byte
	bitmap, _, _ := gdi.NewProc("CreateDIBSection").Call(dc, uintptr(unsafe.Pointer(&info)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bitmap == 0 {
		return nil
	}
	defer gdi.NewProc("DeleteObject").Call(bitmap)
	selectObject := gdi.NewProc("SelectObject")
	old, _, _ := selectObject.Call(mem, bitmap)
	if old == 0 || old == ^uintptr(0) {
		return nil
	}
	defer selectObject.Call(mem, old)
	ok, _, _ := gdi.NewProc("BitBlt").Call(mem, 0, 0, uintptr(w), uintptr(h), dc, 0, 0, 0x40cc0020)
	if ok == 0 || bits == nil {
		return nil
	}
	gdi.NewProc("GdiFlush").Call()
	return nv12(unsafe.Slice(bits, w*h*4), w*4, w, h, x, y)
}
