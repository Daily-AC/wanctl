//go:build windows && (amd64 || arm64)

package input

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var user = windows.NewLazySystemDLL("user32.dll")

type point struct{ X, Y int32 }
type mouseHook struct {
	Point             point
	Data, Flags, Time uint32
	Extra             uintptr
}
type keyHook struct {
	Key, Scan, Flags, Time uint32
	Extra                  uintptr
}

func Arm(m *Monitor) (Injector, func(), error) {
	ready, stop, done := make(chan bool, 1), make(chan struct{}), make(chan struct{})
	var beat atomic.Int64
	start := time.Now()
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		defer m.Observe(Disabled, 0, 0, 0)
		set := user.NewProc("SetWindowsHookExW")
		remove := user.NewProc("UnhookWindowsHookEx")
		next := user.NewProc("CallNextHookEx")
		var last point
		if ok, _, _ := user.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&last))); ok == 0 {
			ready <- false
			return
		}
		// LL hooks run on the installing thread. Update the reference point
		// even for our tagged moves so a remote warp is never counted twice.
		mouse := windows.NewCallback(func(n int32, msg uintptr, p *mouseHook) uintptr {
			if n == 0 {
				x, y := p.Point.X-last.X, p.Point.Y-last.Y
				last = p.Point
				switch msg {
				case 0x200:
					m.Observe(Motion, uint64(p.Extra), float64(x), float64(y))
				case 0x201, 0x204, 0x207, 0x20a, 0x20b, 0x20e:
					m.Observe(Press, uint64(p.Extra), 0, 0)
				}
			}
			r, _, _ := next.Call(0, uintptr(n), msg, uintptr(unsafe.Pointer(p)))
			return r
		})
		keyboard := windows.NewCallback(func(n int32, msg uintptr, p *keyHook) uintptr {
			if n == 0 && (msg == 0x100 || msg == 0x104) {
				m.Observe(Press, uint64(p.Extra), 0, 0)
			}
			r, _, _ := next.Call(0, uintptr(n), msg, uintptr(unsafe.Pointer(p)))
			return r
		})
		module, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW").Call(0)
		for kind, cb := range map[uintptr]uintptr{14: mouse, 13: keyboard} {
			h, _, _ := set.Call(kind, cb, module, 0)
			if h == 0 {
				ready <- false
				return
			}
			defer remove.Call(h)
		}
		peek := user.NewProc("PeekMessageW")
		var msg struct {
			window  uintptr
			message uint32
			w, l    uintptr
			time    uint32
			pos     point
			private uint32
		}
		beat.Store(int64(time.Since(start)))
		ready <- m.Armed()
		for m.Active() {
			select {
			case <-stop:
				return
			default:
			}
			if got, _, _ := peek.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 1); got != 0 {
				if msg.message == 0x12 {
					return
				}
				user.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&msg)))
			} else {
				time.Sleep(2 * time.Millisecond)
			}
			beat.Store(int64(time.Since(start)))
		}
	}()
	if !<-ready {
		<-done
		return nil, nil, ErrMonitor
	}
	go func() {
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if time.Since(start)-time.Duration(beat.Load()) > 150*time.Millisecond {
					m.Observe(Disabled, 0, 0, 0)
					return
				}
			}
		}
	}()
	return windowsInjector{}, sync.OnceFunc(func() { close(stop); <-done }), nil
}
