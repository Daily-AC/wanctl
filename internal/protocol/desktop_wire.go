package protocol

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	DesktopMaxActions = 64
	DesktopMaxText    = 16384
	MaxOpenCUResult   = 64 << 20
)

var (
	ErrDesktopWindowsOnly = errors.New(DesktopWindowsOnly)
	ErrDesktopLocked      = errors.New("desktop unavailable: screen locked or secure desktop active")
	ErrOpenCUUnknown      = errors.New("OpenCU outcome unknown: the process or stream failed during the call; observe again before acting; never replay this call")
)

// DesktopNewID generates a 128-bit random request or snapshot identifier.
func DesktopNewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// DesktopSummary is the ONLY action representation allowed into approvals, logs
// and notifications. No arbitrary strings (including keys, titles or paths)
// pass through it, even for malformed requests.
func DesktopSummary(action string, req *DesktopRequest, coordinates bool) string {
	if req != nil && req.IsOpenCU() {
		name := req.Tool
		if req.Discover {
			name = "discover"
		}
		var args struct {
			App string `json:"app"`
		}
		_ = json.Unmarshal(req.Arguments, &args)
		return strings.TrimSpace("opencu " + desktopSummaryWord(name) + " " + desktopSummaryWord(args.App))
	}
	if action == "screenshot" {
		return "screenshot"
	}
	var parts []string
	if req != nil {
		for _, a := range req.Actions {
			t := a.Type
			switch t {
			case "click", "drag", "scroll", "type", "key", "wait", "focus", "launch":
			default:
				t = "invalid"
			}
			if coordinates {
				switch t {
				case "type":
					t += fmt.Sprintf("(%d characters)", utf8.RuneCountInString(a.Text))
				case "click", "scroll":
					t += fmt.Sprintf("(%d,%d)", a.X, a.Y)
				case "drag":
					t += fmt.Sprintf("(%d,%d to %d,%d)", a.X, a.Y, a.ToX, a.ToY)
				}
			}
			parts = append(parts, t)
		}
	}
	return "act " + strings.Join(parts, ",")
}

// DesktopValidate checks a desktop or OpenCU wire request before transmission
// or execution.
func DesktopValidate(action string, req *DesktopRequest) error {
	if req == nil {
		return errors.New("desktop request missing")
	}
	if req.IsOpenCU() {
		if action != "act" || req.Actions != nil || req.ScreenshotID != "" || req.Region != nil {
			return errors.New("OpenCU mode is mutually exclusive with actions, screenshot_id and region")
		}
		if req.Discover == (req.Tool != "") {
			return errors.New("choose discover or tool with arguments")
		}
		if len(req.Tool) > 256 || strings.IndexFunc(req.Tool, unicode.IsControl) >= 0 {
			return errors.New("invalid OpenCU tool name")
		}
		if req.Discover && len(req.Arguments) > 0 {
			return errors.New("discovery does not accept arguments")
		}
		if len(req.Arguments) > 0 {
			var obj map[string]json.RawMessage
			if json.Unmarshal(req.Arguments, &obj) != nil || obj == nil {
				return errors.New("OpenCU arguments must be a JSON object")
			}
		}
		return nil
	}
	if action == "screenshot" {
		if len(req.Actions) != 0 {
			return errors.New("screenshot does not accept actions")
		}
		if req.Region != nil && req.ScreenshotID == "" {
			return errors.New("region needs a full screenshot_id")
		}
		return nil
	}
	if action != "act" {
		return errors.New("desktop action must be screenshot or act")
	}
	if req.Region != nil {
		return errors.New("act does not accept region")
	}
	if req.ScreenshotID == "" {
		return errors.New("act needs a fresh screenshot_id")
	}
	if len(req.Actions) == 0 || len(req.Actions) > DesktopMaxActions {
		return errors.New("act needs 1 to 64 actions")
	}
	total := 0
	for i, a := range req.Actions {
		var err error
		switch a.Type {
		case "click", "drag", "scroll":
			if a.Button != "" && a.Button != "left" && a.Button != "right" && a.Button != "middle" {
				err = errors.New("invalid mouse button")
			}
			if a.Count < 0 || a.Count > 2 {
				err = errors.New("click count must be 1 or 2")
			}
			if a.Delta < -100 || a.Delta > 100 {
				err = errors.New("scroll delta exceeds 100 notches")
			}
			if a.Millis < 0 || a.Millis > 10000 {
				err = errors.New("drag duration exceeds 10000 ms")
			}
		case "type":
			total += utf8.RuneCountInString(a.Text)
			if !utf8.ValidString(a.Text) || strings.ContainsRune(a.Text, 0) || total > DesktopMaxText {
				err = errors.New("invalid Unicode text or batch exceeds 16384 characters")
			}
		case "key":
			_, err = DesktopParseKeys(a.Key)
		case "wait":
			if a.Millis < 0 || a.Millis > 10000 {
				err = errors.New("wait must be 0 to 10000 ms")
			}
		case "focus":
			if (a.Title == "") == (a.PID == 0) {
				err = errors.New("focus needs exactly one of title or pid")
			}
		case "launch":
			if a.Program == "" || strings.ContainsRune(a.Program, 0) {
				err = errors.New("launch needs a program")
			}
			if a.TimeoutMS < 0 || a.TimeoutMS > 30000 {
				err = errors.New("launch timeout must be 0 to 30000 ms")
			}
		default:
			err = errors.New("unknown action type")
		}
		if err != nil {
			return fmt.Errorf("action %d: %w", i, err)
		}
	}
	return nil
}

// DesktopParseKeys translates documented key names to virtual key codes.
func DesktopParseKeys(combo string) ([]uint16, error) {
	named := map[string]uint16{
		"ctrl": 0x11, "alt": 0x12, "shift": 0x10, "win": 0x5b, "enter": 0x0d,
		"tab": 9, "esc": 0x1b, "escape": 0x1b, "space": 0x20, "backspace": 8,
		"delete": 0x2e, "insert": 0x2d, "home": 0x24, "end": 0x23, "pageup": 0x21,
		"pagedown": 0x22, "left": 0x25, "up": 0x26, "right": 0x27, "down": 0x28,
	}
	var keys []uint16
	seen := map[uint16]bool{}
	for _, s := range strings.Split(strings.ToLower(combo), "+") {
		v, ok := named[s]
		if !ok && len(s) == 1 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= '0' && s[0] <= '9')) {
			v = uint16(strings.ToUpper(s)[0])
			ok = true
		}
		if !ok {
			for i := 1; i <= 12; i++ {
				if s == fmt.Sprintf("f%d", i) {
					v = uint16(0x6f + i)
					ok = true
				}
			}
		}
		if !ok || seen[v] || len(keys) == 8 {
			return nil, errors.New("unsupported key combination; use documented key names")
		}
		seen[v] = true
		keys = append(keys, v)
	}
	return keys, nil
}

func desktopSummaryWord(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	r := []rune(s)
	if len(r) > 256 {
		r = r[:256]
	}
	return string(r)
}

// WriteDesktopResult writes a desktop or OpenCU result header and payload
// frames onto w.
func WriteDesktopResult(w io.Writer, res DesktopResult, data []byte) error {
	if res.OpenCU != nil {
		raw, err := json.Marshal(res.OpenCU)
		if err != nil || len(raw) > MaxOpenCUResult {
			return errors.New("OpenCU result exceeds 64 MiB; outcome unknown; observe again, never replay")
		}
		res.OpenCU = nil
		res.OpenCUBytes = len(raw)
		if err = WriteMessage(w, Message{Kind: KindDesktopResult, DesktopResult: &res}); err != nil {
			return err
		}
		for len(raw) > 0 {
			n := min(len(raw), 256<<10)
			if err = WriteFrame(w, FrameData, raw[:n]); err != nil {
				return err
			}
			raw = raw[n:]
		}
		return nil
	}
	res.ImageBytes = len(data)
	if len(data) > 0 {
		res.MIME = "image/jpeg"
	}
	if err := WriteMessage(w, Message{Kind: KindDesktopResult, DesktopResult: &res}); err != nil {
		return err
	}
	if len(data) > 0 {
		return WriteFrame(w, FrameData, data)
	}
	return nil
}

// ReadDesktopResult reads a desktop result message and its trailing payload.
func ReadDesktopResult(r io.Reader) (DesktopResult, []byte, error) {
	m, err := ReadMessage(r)
	if err != nil {
		return DesktopResult{}, nil, err
	}
	return ReadDesktopResultBody(r, m)
}

// ReadDesktopResultBody reads the trailing OpenCU chunks or JPEG frame after
// a KindDesktopResult header has already been decoded.
func ReadDesktopResultBody(r io.Reader, m Message) (DesktopResult, []byte, error) {
	if m.Kind != KindDesktopResult || m.DesktopResult == nil {
		return DesktopResult{}, nil, errors.New("invalid desktop result header")
	}
	res := *m.DesktopResult
	if res.OpenCUBytes != 0 {
		if res.OpenCUBytes < 0 || res.OpenCUBytes > MaxOpenCUResult || res.ImageBytes != 0 || res.OpenCU != nil {
			return res, nil, errors.New("invalid OpenCU result length")
		}
		raw := make([]byte, 0, res.OpenCUBytes)
		for len(raw) < res.OpenCUBytes {
			ft, b, err := ReadFrame(r)
			if err != nil {
				return res, nil, err
			}
			if ft != FrameData || len(b) == 0 || len(b) > 256<<10 || len(b) > res.OpenCUBytes-len(raw) {
				return res, nil, errors.New("invalid OpenCU result chunk")
			}
			raw = append(raw, b...)
		}
		if json.Unmarshal(raw, &res.OpenCU) != nil || res.OpenCU == nil {
			return res, nil, errors.New("invalid OpenCU result")
		}
		res.OpenCUBytes = 0
		return res, nil, nil
	}
	if res.ImageBytes < 0 || res.ImageBytes > MaxFrame {
		return res, nil, errors.New("invalid desktop image length")
	}
	if res.ImageBytes == 0 {
		return res, nil, nil
	}
	if res.MIME != "image/jpeg" || res.Snapshot == nil {
		return res, nil, errors.New("invalid desktop image metadata")
	}
	ft, data, err := ReadFrame(r)
	if err != nil {
		return res, nil, err
	}
	if ft != FrameData || len(data) != res.ImageBytes || len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return res, nil, errors.New("invalid desktop JPEG frame")
	}
	return res, data, nil
}

// OpenCUErrorCode extracts a structured OpenCU stop/error code from a tool
// result payload without rewriting the peer's text.
func OpenCUErrorCode(raw json.RawMessage) string {
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ""
	}
	var code string
	_ = json.Unmarshal(r.Meta["opencu/error"], &code)
	if code == "USER_STOPPED" || code == "STOPPED_BY_PERSON" {
		return code
	}
	for _, item := range r.Content {
		if item.Type == "text" {
			prefix, _, _ := strings.Cut(item.Text, ":")
			if prefix == "USER_STOPPED" || prefix == "STOPPED_BY_PERSON" || prefix == "PERSON_ACTIVE" {
				return prefix
			}
			break
		}
	}
	return code
}
