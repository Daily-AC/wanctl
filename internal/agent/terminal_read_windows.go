package agent

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	readConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")
	peekPromptPipe   = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")
)

// INPUT_RECORD with the KEY_EVENT_RECORD view of its union.
type promptRecord struct {
	kind                               uint16
	_                                  uint16
	down                               int32
	repeat, virtualKey, scanCode, char uint16
	control                            uint32
}

// A console handle can be signaled for non-character events or a partial
// line. Consume only records already queued on this process's stdin. A
// line-mode ReadConsole would block until Enter even after cancellation.
func readTerminal(in *os.File, buf []byte) (int, error) {
	h := windows.Handle(in.Fd())
	var n uint32
	kind, err := windows.GetFileType(h)
	if err != nil {
		return 0, err
	}
	if kind == windows.FILE_TYPE_PIPE {
		ok, _, err := peekPromptPipe.Call(uintptr(h), 0, 0, 0, uintptr(unsafe.Pointer(&n)), 0)
		if ok == 0 {
			return 0, err
		}
		if n == 0 {
			return 0, nil
		}
		return in.Read(buf[:min(int(n), len(buf))])
	}
	if err := windows.GetNumberOfConsoleInputEvents(h, &n); err != nil || n == 0 {
		return 0, err
	}
	var events [32]promptRecord
	count := min(n, uint32(len(events)), uint32(len(buf)))
	ok, _, err := readConsoleInput.Call(uintptr(h), uintptr(unsafe.Pointer(&events[0])), uintptr(count), uintptr(unsafe.Pointer(&n)))
	if ok == 0 {
		return 0, err
	}
	written := 0
	for _, e := range events[:n] {
		const keyEvent = 1
		if e.kind != keyEvent || e.down == 0 || e.char == 0 {
			continue
		}
		if e.char > 127 {
			e.char = '?'
		}
		buf[written] = byte(e.char)
		written++
	}
	return written, nil
}
