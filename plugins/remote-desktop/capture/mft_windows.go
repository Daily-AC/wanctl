//go:build windows && (amd64 || arm64)

package capture

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	mf        = windows.NewLazySystemDLL("mfplat.dll")
	mfStartup = mf.NewProc("MFStartup")
	enumMFT   = mf.NewProc("MFTEnumEx")
	video     = guid("73646976-0000-0010-8000-00aa00389b71")
	avc       = guid("34363248-0000-0010-8000-00aa00389b71")
	raw       = guid("3231564e-0000-0010-8000-00aa00389b71")
)

type encoder struct {
	activation, transform, events, codec *com
	pts                                  uintptr
	info                                 struct{ flags, size, alignment uint32 }
	headers                              parameterSets
	inputs                               int
}

func (e *encoder) close() {
	if e == nil {
		return
	}
	if e.transform != nil {
		e.transform.call(23, 0, 0)
	}
	e.events.release()
	e.codec.release()
	e.transform.release()
	e.activation.call(34)
	e.activation.release()
}

// Try hardware asynchronous encoders first, then synchronous system MFTs.
// The encoder owns a reference to its activation until ShutdownObject.
func newEncoder(w, h int, hardware bool) *encoder {
	flags := []uintptr{0x41}
	if hardware {
		flags = []uintptr{0x44, 0x41}
	}
	for _, flag := range flags {
		category := guid("f79eac7d-e545-4387-bdee-d647d7bde42a")
		in, out := [2]windows.GUID{*video, *raw}, [2]windows.GUID{*video, *avc}
		var list **com
		var count uint32
		hr, _, _ := enumMFT.Call(uintptr(unsafe.Pointer(category)), flag, uintptr(unsafe.Pointer(&in)), uintptr(unsafe.Pointer(&out)), uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&count)))
		if hr != 0 || list == nil {
			continue
		}
		defer windows.CoTaskMemFree(unsafe.Pointer(list))
		for _, a := range unsafe.Slice(list, count) {
			defer a.release()
		}
		for _, a := range unsafe.Slice(list, count) {
			e := &encoder{activation: a}
			a.call(1)
			if e.configure(w, h, flag == 0x44) {
				return e
			}
			e.close()
		}
	}
	return nil
}

func (c *com) set(key string, value uintptr) bool {
	return c.call(21, uintptr(unsafe.Pointer(guid(key))), value) == 0
}
func (e *encoder) configure(w, h int, async bool) bool {
	iid := guid("bf94c121-5b05-4e6f-8000-ba598961414d")
	if e.activation.call(33, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&e.transform))) != 0 {
		return false
	}
	t := e.transform
	if async {
		var attrs *com
		if t.call(8, uintptr(unsafe.Pointer(&attrs))) != 0 {
			return false
		}
		defer attrs.release()
		if !attrs.set("e5666d6b-3422-4eb6-a421-da7db1f8e207", 1) {
			return false
		}
		e.events = t.query("2cd0bd52-bcd5-4b89-b62c-eadc0c031e7d")
		if e.events == nil {
			return false
		}
	}
	e.codec = t.query("901db4c7-31ce-41a2-85dc-8fa0bf41b8da")
	if e.codec == nil {
		return false
	}
	// CODECAPI_AVLowLatencyMode, VT_BOOL.
	lowLatency := [3]uint64{11, 0xffff}
	e.codec.call(9, uintptr(unsafe.Pointer(guid("9c27891a-ed7a-40e1-88e8-b22727a024ee"))), uintptr(unsafe.Pointer(&lowLatency)))
	for _, format := range []*windows.GUID{avc, raw} {
		var mt *com
		if hr, _, _ := mf.NewProc("MFCreateMediaType").Call(uintptr(unsafe.Pointer(&mt))); hr != 0 {
			return false
		}
		defer mt.release()
		if mt.call(24, uintptr(unsafe.Pointer(guid("48eba18e-f8c9-4687-bf11-0a74c9f96a8f"))), uintptr(unsafe.Pointer(video))) != 0 ||
			mt.call(24, uintptr(unsafe.Pointer(guid("f7e34c9a-42e8-4714-b74b-cb29d72c35e5"))), uintptr(unsafe.Pointer(format))) != 0 ||
			mt.call(22, uintptr(unsafe.Pointer(guid("1652c33d-d6b2-4012-b834-72030849a37d"))), uintptr(w)<<32|uintptr(h)) != 0 ||
			mt.call(22, uintptr(unsafe.Pointer(guid("c459a2e8-3d2c-4e44-b132-fee5156c7bb0"))), 20<<32|1) != 0 ||
			!mt.set("e2724bb8-e676-4806-b4b2-a8d6efb44ccd", 2) {
			return false
		}
		if format == avc {
			if !mt.set("20332624-fb0d-4d9e-bd0d-cbf6786c102e", 2500000) {
				return false
			}
			for _, profile := range []uintptr{256, 66} {
				if mt.set("ad76a80b-2d5c-4e0b-b375-64e520137036", profile) && t.call(16, 0, uintptr(unsafe.Pointer(mt)), 0) == 0 {
					break
				}
				if profile == 66 {
					return false
				}
			}
		} else if t.call(15, 0, uintptr(unsafe.Pointer(mt)), 0) != 0 {
			return false
		}
	}
	if t.call(7, 0, uintptr(unsafe.Pointer(&e.info))) != 0 || e.info.size > 16<<20 {
		return false
	}
	var current *com
	if t.call(18, 0, uintptr(unsafe.Pointer(&current))) == 0 {
		defer current.release()
		var data [4096]byte
		var n uint32
		if current.call(15, uintptr(unsafe.Pointer(guid("3c036de7-3ad0-4c9e-9216-ee6d6ac21cb3"))), uintptr(unsafe.Pointer(&data)), 4096, uintptr(unsafe.Pointer(&n))) == 0 {
			e.headers.update(data[:n])
		}
	}
	return t.call(23, 0x10000000, 0) == 0 && t.call(23, 0x10000003, 0) == 0
}

func sample(size uint32, data []byte) *com {
	var s, b *com
	if hr, _, _ := mf.NewProc("MFCreateMemoryBuffer").Call(uintptr(size), uintptr(unsafe.Pointer(&b))); hr != 0 {
		return nil
	}
	defer b.release()
	if data != nil {
		var p *byte
		if b.call(3, uintptr(unsafe.Pointer(&p)), 0, 0) != 0 {
			return nil
		}
		copy(unsafe.Slice(p, len(data)), data)
		if b.call(4) != 0 || b.call(6, uintptr(size)) != 0 {
			return nil
		}
	}
	if hr, _, _ := mf.NewProc("MFCreateSample").Call(uintptr(unsafe.Pointer(&s))); hr != 0 {
		return nil
	}
	if s.call(42, uintptr(unsafe.Pointer(b))) != 0 {
		s.release()
		return nil
	}
	return s
}

// Never block forever inside GetEvent on a lost GPU. Preserve additional
// NeedInput credits while waiting for the corresponding HaveOutput event.
func (e *encoder) wait(input bool) bool {
	if e.events == nil {
		return true
	}
	until := time.Now().Add(180 * time.Millisecond)
	for time.Now().Before(until) {
		if input && e.inputs > 0 {
			e.inputs--
			return true
		}
		var event *com
		switch e.events.call(3, 1, uintptr(unsafe.Pointer(&event))) {
		case 0xc00d3e80:
			time.Sleep(time.Millisecond)
			continue
		case 0:
		default:
			return false
		}
		var kind, status uint32
		ok := event.call(33, uintptr(unsafe.Pointer(&kind))) == 0 && event.call(35, uintptr(unsafe.Pointer(&status))) == 0 && status == 0
		event.release()
		if !ok {
			return false
		}
		switch kind {
		case 601:
			e.inputs++
		case 602:
			return !input
		}
	}
	return false
}

func (e *encoder) encode(data []byte, force bool) []byte {
	if force && e.pts != 0 {
		value := [3]uint64{19, 1} // CODECAPI_AVEncVideoForceKeyFrame, VT_UI4
		if e.codec.call(9, uintptr(unsafe.Pointer(guid("398c1b98-8353-475a-9ef2-8f265d260345"))), uintptr(unsafe.Pointer(&value))) != 0 {
			return nil
		}
	}
	for range 4 {
		if !e.wait(true) {
			return nil
		}
		s := sample(uint32(len(data)), data)
		if s == nil {
			return nil
		}
		ok := s.call(36, e.pts) == 0 && s.call(38, 500000) == 0 && e.transform.call(24, 0, uintptr(unsafe.Pointer(s)), 0) == 0
		s.release()
		if !ok || !e.wait(false) {
			return nil
		}
		e.pts += 500000
		var output struct {
			stream uint32
			sample *com
			status uint32
			events *com
		}
		if e.info.flags&0x100 == 0 {
			output.sample = sample(max(e.info.size, 2<<20), nil)
			if output.sample == nil {
				return nil
			}
		}
		var status uint32
		hr := e.transform.call(25, 0, 1, uintptr(unsafe.Pointer(&output)), uintptr(unsafe.Pointer(&status)))
		output.events.release()
		defer output.sample.release()
		if hr == 0xc00d6d72 {
			continue
		}
		if hr != 0 || output.sample == nil {
			return nil
		}
		var b *com
		if output.sample.call(41, uintptr(unsafe.Pointer(&b))) != 0 {
			return nil
		}
		defer b.release()
		var p *byte
		var n uint32
		if b.call(3, uintptr(unsafe.Pointer(&p)), 0, uintptr(unsafe.Pointer(&n))) != 0 {
			return nil
		}
		defer b.call(4)
		if n == 0 || n > 16<<20 {
			return nil
		}
		frame := e.headers.update(unsafe.Slice(p, n))
		if !force || frame.idr {
			return frame.data
		}
	}
	return nil
}
