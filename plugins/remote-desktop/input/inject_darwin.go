//go:build darwin && cgo

package input

/*
#include <ApplicationServices/ApplicationServices.h>
static bool inject(int kind,int key,int button,double x,double y,uint64_t tag,bool shift,bool release){
 CGEventRef ev = NULL;
 if (kind<2) ev=CGEventCreateKeyboardEvent(NULL,key,kind==0);
 else {
  CGRect rect=CGDisplayBounds(CGMainDisplayID());
  CGPoint pos=CGPointMake(rect.origin.x+x,rect.origin.y+y);
  if(release){
   CGEventRef current=CGEventCreate(NULL);
   if(!current) return false;
   pos=CGEventGetLocation(current);
   CFRelease(current);
  }
  CGEventType types[][3]={{kCGEventLeftMouseDown,kCGEventOtherMouseDown,kCGEventRightMouseDown},
                          {kCGEventLeftMouseUp,kCGEventOtherMouseUp,kCGEventRightMouseUp},
                          {kCGEventLeftMouseDragged,kCGEventOtherMouseDragged,kCGEventRightMouseDragged}};
  CGMouseButton buttons[]={kCGMouseButtonLeft,kCGMouseButtonCenter,kCGMouseButtonRight};
  ev=CGEventCreateMouseEvent(NULL,kind==5?kCGEventMouseMoved:types[kind-2][button],pos,buttons[button]);
 }
 if(!ev)return false;
 CGEventSetFlags(ev,shift?kCGEventFlagMaskShift:0);
 CGEventSetIntegerValueField(ev,kCGEventSourceUserData,(int64_t)tag);
 CGEventPost(kCGHIDEventTap,ev);
 CFRelease(ev);
 return true;
}
*/
import "C"

var macCodes = map[string]int{
	"ArrowLeft": 123, "ArrowRight": 124, "ArrowDown": 125, "ArrowUp": 126, "Enter": 36, "Backspace": 51, "Space": 49, "Tab": 48,
	"Delete": 117, "Home": 115, "End": 119, "PageUp": 116, "PageDown": 121, "ShiftLeft": 56, "ShiftRight": 60,
}

func init() {
	for i, k := range []int{0, 11, 8, 2, 14, 3, 5, 4, 34, 38, 40, 37, 46, 45, 31, 35, 12, 15, 1, 17, 32, 9, 13, 7, 16, 6} {
		macCodes["Key"+string(rune('A'+i))] = k
	}
	for i, k := range []int{29, 18, 19, 20, 21, 23, 22, 26, 28, 25} {
		macCodes["Digit"+string(rune('0'+i))] = k
	}
}

type macInjector struct {
	buttons     [3]bool
	left, right bool
}

func (m *macInjector) Post(e Event, tag uint64) error {
	if !e.Release && C.AXIsProcessTrusted() == 0 {
		return ErrAccessibility
	}
	kind := 5
	key := macCodes[e.Code]
	switch e.Type {
	case "keydown", "keyup":
		down := e.Type == "keydown"
		kind = 1
		if down {
			kind = 0
		}
		if e.Code == "ShiftLeft" {
			m.left = down
		}
		if e.Code == "ShiftRight" {
			m.right = down
		}
	case "pointerdown":
		kind = 2
		m.buttons[e.Button] = true
	case "pointerup":
		kind = 3
		m.buttons[e.Button] = false
	case "pointermove":
		for b, held := range m.buttons {
			if held {
				kind = 4
				e.Button = b
				break
			}
		}
	}
	size := C.CGDisplayBounds(C.CGMainDisplayID()).size
	if !C.inject(C.int(kind), C.int(key), C.int(e.Button), C.double(Pixel(e.X, int(size.width))), C.double(Pixel(e.Y, int(size.height))), C.uint64_t(tag), C.bool(m.left || m.right), C.bool(e.Release)) {
		return ErrDenied
	}
	return nil
}
