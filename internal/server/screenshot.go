package server

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"wanctl/internal/protocol"
)

// CaptureRunner runs a delegated desktop screenshot helper when the process
// runs in a headless session (such as Windows Session 0).
type CaptureRunner func(ctx context.Context, action string, req protocol.DesktopRequest) (protocol.DesktopResult, []byte, error)

// CaptureHooks decouples server's legacy screenshot verb from the platform
// desktop automation package. Composition roots (such as agent) inject the
// desktop hooks; nil fields fall back to direct local capture.
type CaptureHooks struct {
	SessionZero         func() (bool, error)
	RunHelper           CaptureRunner
	CheckCaptureSession func() error
}

const screenshotVerb = "screenshot"

// IsDesktopCapture reports whether command is a desktop screenshot (non-Android).
func IsDesktopCapture(command string) bool {
	return strings.TrimSpace(command) == screenshotVerb && runtime.GOOS != "android"
}

// RunScreenshot captures the desktop screen as PNG to out.
func RunScreenshot(ctx context.Context, command string, out io.Writer) (handled bool, code int, err error) {
	return RunScreenshotWith(ctx, command, out, CaptureHooks{})
}

// RunScreenshotWith is RunScreenshot with injected platform desktop session hooks.
func RunScreenshotWith(ctx context.Context, command string, out io.Writer, hooks CaptureHooks) (handled bool, code int, err error) {
	if !IsDesktopCapture(command) {
		return false, 0, nil
	}
	png, err := captureScreenWith(ctx, hooks)
	if err != nil {
		return true, 0, err
	}
	_, err = out.Write(png)
	return true, 0, err
}

// captureScreen returns the PNG bytes of the whole desktop using default hooks.
func captureScreen(ctx context.Context) ([]byte, error) {
	return captureScreenWith(ctx, CaptureHooks{})
}

func captureScreenWith(ctx context.Context, hooks CaptureHooks) ([]byte, error) {
	sessionZero := hooks.SessionZero
	if sessionZero == nil {
		sessionZero = func() (bool, error) { return false, nil }
	}
	checkSession := hooks.CheckCaptureSession
	if checkSession == nil {
		checkSession = func() error { return nil }
	}
	return captureScreenUsing(ctx, sessionZero, hooks.RunHelper, func(ctx context.Context) ([]byte, error) {
		return captureScreenChecked(ctx, checkSession, captureScreenLocal)
	})
}

func captureScreenChecked(ctx context.Context, check func() error, capture func(context.Context) ([]byte, error)) ([]byte, error) {
	if err := check(); err != nil {
		return nil, err
	}
	data, err := capture(ctx)
	if err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	return data, nil
}

func captureScreenUsing(ctx context.Context, sessionZero func() (bool, error), run CaptureRunner, local func(context.Context) ([]byte, error)) ([]byte, error) {
	zero, err := sessionZero()
	if err != nil {
		return nil, err
	}
	if !zero {
		return local(ctx)
	}
	if run == nil {
		return nil, fmt.Errorf("desktop screenshot helper unavailable")
	}
	res, data, err := run(ctx, "screenshot", protocol.DesktopRequest{})
	if err != nil {
		return nil, fmt.Errorf("desktop screenshot helper failed")
	}
	if res.Status != "completed" {
		if res.Error == protocol.ErrDesktopLocked.Error() {
			return nil, protocol.ErrDesktopLocked
		}
		return nil, fmt.Errorf("desktop screenshot: %s", res.Error)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("desktop screenshot helper returned an invalid image")
	}
	// Old exec clients expect raw PNG. Only this boundary transcodes; desktop
	// clients retain the helper's original JPEG and coordinate metadata.
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func captureScreenLocal(ctx context.Context) ([]byte, error) {
	f, err := os.CreateTemp("", "wanctl-screenshot-*.png")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)

	if err := captureTo(ctx, path); err != nil {
		return nil, err
	}
	png, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(png) == 0 {
		return nil, fmt.Errorf("the capture tool produced an empty file; on macOS this usually means %s", screenRecordingRemedy)
	}
	if !bytes.HasPrefix(png, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, fmt.Errorf("the capture tool produced %d bytes that are not a PNG", len(png))
	}
	return png, nil
}

// captureTo runs this platform's capture tool, writing a PNG to path.
func captureTo(ctx context.Context, path string) error {
	switch runtime.GOOS {
	case "darwin":
		// -x is the whole point on a machine someone may be sitting at: no
		// shutter sound, no flash, nothing that says a remote agent just looked.
		// Except that a person should be able to tell, so the event log records
		// the capture like every other command; silencing the OS chrome is
		// about not startling, not about hiding.
		return runCapture(ctx, "screencapture", "-x", "-t", "png", path)
	case "windows":
		return runCapture(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", windowsCapture(path))
	default:
		return captureUnix(ctx, path)
	}
}

// captureUnix tries the Linux capture tools in turn: grim on Wayland,
// gnome-screenshot on a GNOME session, ImageMagick's import on plain X11.
func captureUnix(ctx context.Context, path string) error {
	candidates := []struct {
		tool string
		args []string
	}{
		{"grim", []string{path}},
		{"gnome-screenshot", []string{"-f", path}},
		{"import", []string{"-window", "root", path}},
	}
	var tried []string
	for _, c := range candidates {
		if _, err := exec.LookPath(c.tool); err != nil {
			tried = append(tried, c.tool)
			continue
		}
		return runCapture(ctx, c.tool, c.args...)
	}
	return fmt.Errorf("no screen capture tool on this device: install grim (Wayland), gnome-screenshot (GNOME) or ImageMagick's import (X11). Looked for %s",
		strings.Join(tried, ", "))
}

// runCapture runs one capture tool and turns a failure into a message that says
// which tool failed and what it said, rather than an exit code on its own.
func runCapture(ctx context.Context, tool string, args ...string) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	hideConsole(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return captureFailure(tool, msg)
	}
	return nil
}

const screenRecordingRemedy = "this agent has not been granted Screen Recording permission: " +
	"open System Settings → Privacy & Security → Screen Recording, add the wanctl binary " +
	"(or the app that launched the agent, such as Terminal), turn it on, then restart the agent"

func screenRecordingDenied(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "create image from display")
}

func captureFailure(tool, msg string) error {
	base := filepath.Base(tool)
	if base == "screencapture" && screenRecordingDenied(msg) {
		return fmt.Errorf("%s failed: %s: %s", base, msg, screenRecordingRemedy)
	}
	return fmt.Errorf("%s failed: %s", base, msg)
}

// windowsCapture blits the physical virtual screen (per-monitor v2 DPI aware) to PNG.
func windowsCapture(path string) string {
	return "Add-Type -Namespace Wanctl -Name Dpi -MemberDefinition '" +
		"[DllImport(\"user32.dll\")] public static extern bool SetProcessDpiAwarenessContext(IntPtr value); " +
		"[DllImport(\"user32.dll\")] public static extern bool SetProcessDPIAware();'; " +
		"try { $aware = [Wanctl.Dpi]::SetProcessDpiAwarenessContext([IntPtr](-4)) } catch { $aware = $false }; " +
		"if (-not $aware) { [void][Wanctl.Dpi]::SetProcessDPIAware() }; " +
		"Add-Type -AssemblyName System.Windows.Forms,System.Drawing; " +
		"$b = [System.Windows.Forms.SystemInformation]::VirtualScreen; " +
		"$bmp = New-Object System.Drawing.Bitmap($b.Width, $b.Height); " +
		"$g = [System.Drawing.Graphics]::FromImage($bmp); " +
		"$g.CopyFromScreen($b.X, $b.Y, 0, 0, $bmp.Size); " +
		"$bmp.Save(" + quotePowerShellLiteral(path) + ", [System.Drawing.Imaging.ImageFormat]::Png); " +
		"$g.Dispose(); $bmp.Dispose()"
}
