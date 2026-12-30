//go:build darwin && cgo

package input

/*
#cgo LDFLAGS: -framework ApplicationServices -framework CoreFoundation -framework CoreGraphics
#include <ApplicationServices/ApplicationServices.h>
#include <stdint.h>
extern void observeEvent(uintptr_t, int, uint64_t, double, double);
static CGEventRef observe(CGEventTapProxy proxy,CGEventType type,CGEventRef event,void *ref){
 if(type==kCGEventTapDisabledByTimeout||type==kCGEventTapDisabledByUserInput||!event){
  observeEvent((uintptr_t)ref,2,0,0,0);
 }else{
  int motion = type==kCGEventMouseMoved || type==kCGEventLeftMouseDragged ||
               type==kCGEventRightMouseDragged || type==kCGEventOtherMouseDragged;
  observeEvent((uintptr_t)ref,motion?0:1,CGEventGetIntegerValueField(event,kCGEventSourceUserData),
    motion?CGEventGetIntegerValueField(event,kCGMouseEventDeltaX):0,
    motion?CGEventGetIntegerValueField(event,kCGMouseEventDeltaY):0);
 }
 return event;
}
static CFMachPortRef tapCreate(uintptr_t h){
 CGEventMask mask=CGEventMaskBit(kCGEventMouseMoved)|CGEventMaskBit(kCGEventLeftMouseDown)|
 CGEventMaskBit(kCGEventRightMouseDown)|CGEventMaskBit(kCGEventOtherMouseDown)|
 CGEventMaskBit(kCGEventLeftMouseDragged)|CGEventMaskBit(kCGEventRightMouseDragged)|
 CGEventMaskBit(kCGEventOtherMouseDragged)|CGEventMaskBit(kCGEventScrollWheel)|
 CGEventMaskBit(kCGEventKeyDown)|CGEventMaskBit(kCGEventFlagsChanged);
 return CGEventTapCreate(kCGSessionEventTap,kCGHeadInsertEventTap,kCGEventTapOptionListenOnly,mask,observe,(void *)h);
}
static bool canListen(void){
 if (__builtin_available(macOS 10.15,*)) return CGPreflightListenEventAccess();
 return false;
}
static bool pump(void){
 CFRunLoopRunResult result=CFRunLoopRunInMode(kCFRunLoopDefaultMode,0.01,false);
 return result==kCFRunLoopRunTimedOut || result==kCFRunLoopRunHandledSource;
}
*/
import "C"
import (
	"runtime"
	"runtime/cgo"
	"sync"
	"time"
)

//export observeEvent
func observeEvent(handle C.uintptr_t, kind C.int, tag C.uint64_t, dx, dy C.double) {
	cgo.Handle(handle).Value().(*Monitor).Observe(Activity(kind), uint64(tag), float64(dx), float64(dy))
}

func Arm(m *Monitor) (Injector, func(), error) {
	if C.AXIsProcessTrusted() == 0 {
		return nil, nil, ErrAccessibility
	}
	if !C.canListen() {
		return nil, nil, ErrMonitor
	}
	ready, stop, done := make(chan bool, 1), make(chan struct{}), make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)
		defer m.Observe(Disabled, 0, 0, 0)
		handle := cgo.NewHandle(m)
		defer handle.Delete()
		tap := C.tapCreate(C.uintptr_t(handle))
		if tap == 0 {
			ready <- false
			return
		}
		defer C.CFRelease(C.CFTypeRef(tap))
		defer C.CFMachPortInvalidate(tap)
		source := C.CFMachPortCreateRunLoopSource(0, tap, 0)
		if source == 0 {
			ready <- false
			return
		}
		defer C.CFRelease(C.CFTypeRef(source))
		C.CFRunLoopAddSource(C.CFRunLoopGetCurrent(), source, C.kCFRunLoopDefaultMode)
		defer C.CFRunLoopRemoveSource(C.CFRunLoopGetCurrent(), source, C.kCFRunLoopDefaultMode)
		C.CGEventTapEnable(tap, true)
		ready <- bool(C.CGEventTapIsEnabled(tap)) && m.ArmPump(time.Now)
		for m.Active() {
			select {
			case <-stop:
				return
			default:
				if !bool(C.pump()) || !bool(C.CGEventTapIsEnabled(tap)) || !m.heartbeat() {
					return
				}
			}
		}
	}()
	closeTap := sync.OnceFunc(func() {
		close(stop)
		// A stalled thread owns its handle until it unwinds. Do not hold
		// input teardown hostage to CFRunLoop or the OS tap being responsive.
		select {
		case <-done:
		case <-m.Stopped():
		}
	})
	if !<-ready {
		closeTap()
		return nil, nil, ErrMonitor
	}
	return &macInjector{}, closeTap, nil
}
