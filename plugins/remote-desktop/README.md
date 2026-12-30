# Remote Desktop plugin

This is a separate Go module and a single-use, unprivileged `stdio-v1` executable. [Pion WebRTC v4](https://pkg.go.dev/github.com/pion/webrtc/v4) and all media dependencies stay outside the wanctl core. Synthetic VP8 and an in-memory input sink are the default. The optional primary display source uses native capture and H.264. Only a locally approved display control session installs input monitoring. There is no clipboard, file transfer or background service.

```sh
cd plugins/remote-desktop
go test -race ./...
go vet ./...
go build -trimpath .
```

Run the [browser preview](../../desktop/README.md) to see the real video track and handoff controls. `capture/testdata/pattern.c` generates the original 640×400, 16 fps VP8 fixture with BSD-licensed libvpx. Only the 32-frame IVF data ships. There is no runtime encoder dependency.

## Host and signaling

A release bundle must be verified and launched by an ordinary user helper. Bind the artifact size and SHA-256 digest in the raw `plugin.json` bytes. The host expects a detached Ed25519 signature over `wanctl/plugin/v1`, a zero byte and those exact bytes. The executable advertises `id=remote-desktop`, `version=1.0.0` and `host_api=1`. Use `license=Apache-2.0`, `runtime=stdio-v1`, `privilege=user`, `ops=["view","control"]` and `requires=["desktop.view","desktop.input"]`. The host must authorize both viewing and the separate input grant before opening a control session. No signing keys, open-ended launcher or unsigned install path are included.

Root, elevated or mismatched identities, SYSTEM, service accounts, Session 0 and unsupported platforms fail before protocol I/O with `privileged_host_disabled`. The process assumes a dedicated, verified stdio pair. There is no network signaling listener or authority to choose an executable. Diagnostics contain only fixed error codes.

* Each outer frame is `[kind:u8][length:u32be][body]`. Type 1 is JSON up to 64 KiB. Type 5 is data up to 256 KiB including `[sid:u32be][seq:u64be]`. Sequence starts at 1 independently per direction. Credit counts only the remaining bytes. Only EOF at a frame boundary can end a half-close cleanly. Partial headers and bodies are truncation errors.
* The host sends `ext_hello` for SID 0 with `versions:[1]` and the exact signed identity. The child returns `ext_ok` with `ext_version:1` and its own identity. A dedicated process accepts just SID 1, bounded to one minute. It validates `open`, returns `accepted` with initial credit, handles `window`, `ping`, `fin`, `close`, `cancel` and `reset`, and rejects unknown or repeated frames.
* The data stream carries nested type-1 frames, each containing one flat JSON signal. All signals require `session` equal to the 32-hex-character `request_id` and `generation:1`. The viewer sends `op:"offer"` with `sdp` for receive-only VP8 (synthetic) or H.264 (display) video and an SCTP data channel. The plugin replies with `op:"answer"` and `sdp`. Both sides send `op:"trickle-ice"` with `candidate`, optional `sdpMid` and `sdpMLineIndex`, then `op:"end"` for end of candidates. Keep the signaling stream open. `op:"stop"` ends the peer. Restarting requires a new grant and nonce.
* [DTLS-SRTP](https://www.rfc-editor.org/rfc/rfc8827) carries video. The media peer restricts local and remote addresses to loopback, disables mDNS and supplies no STUN or TURN servers. The existing relay is not a TURN server. No frames are embedded in signaling or HTTP polling. Keep SDP, ICE and input out of logs.

## Control

| Verified method | Bound resource | Result |
| --- | --- | --- |
| `view` | `synthetic` | View-only video |
| `control` | `synthetic/human/<epoch>` | One approved human input lease |
| `control` | `synthetic/ai/<epoch>` | AI owns the synthetic lease. Human channel input is denied. |
| `view` | `display` | View the primary display without input permissions or hooks |
| `control` | `display/human/<epoch>` | Monitored keyboard and pointer input after a new video frame |
| `control` | `display/ai/<epoch>` | Monitored writer reservation. Human channel events are denied. |

Only the host can append an epoch. Display requests require `WANCTL_DESKTOP_DISPLAY=1` on the interactive agent, a verified bundle, and a fresh terminal confirmation code for each session. A privileged identity, headless service, saved rule, Portal decision or bypass mode cannot approve it.

Only the private child handshake accepts the optional `display` selector. A `probe` checks capture availability without taking a frame or installing hooks. At open the host repeats negotiation with `view` or `control` on a new verified process. It requires `display_capture: "h264"` on success. Both control modes also require `physical_monitor: "active"` before the arbiter issues any lease. The same process receives the resolved open. A failed preflight returns a fixed error in `ext_ok` and ends the child. The network handshake cannot supply monitor or capture claims.

The user helper issues a positive JavaScript-safe integer epoch and binds it to the grant. The plugin uses that epoch as its local fence. The helper must own the monotonic counter across child launches and stop any old writer before approving a new one. A human takeover invalidates old screenshots, interrupts in-flight actions, drains state and waits for a fresh frame. Cleanup failure leaves input stopped. No writer is queued. AI can regain control only by a new, explicit human decision and a fresh observation.

The viewer creates the [ordered, reliable DataChannel](https://www.rfc-editor.org/rfc/rfc8831) labeled `input` with protocol `wanctl.input.v1` and no lifetime or retransmit limit. Only the first such channel is attached. Text messages are capped at 1 KiB. Every input needs the active `epoch` and the next `seq` starting at 1. Send `keydown` or `keyup` with a supported `code`. Every `pointermove`, `pointerdown` or `pointerup` requires explicit normalized `x` and `y` and a `button` from 0 to 2, including when a value is zero. A human display session maps normalized coordinates into the primary monitor. The tracker accepts at most 240 events per second. It tracks held buttons and allowed keys including Shift, and releases them in reverse order on teardown. Releases bypass the rate limit and do not warp the pointer.

The plugin returns `state`, `ack` or `rejected` with mode, epoch, readiness and optional reason. A message cannot request or approve a lease. Escape and `{"type":"stop"}` revoke input regardless of epoch. A per-session random nonzero 64-bit value tags every OS event, including releases. The monitor ignores matching tags. Other key presses, clicks, scrolls, 12 pixels of cumulative movement and loss of the monitor stop input. Signal loss, transport loss, expiration and cancellation stop the peer. Disconnect never restores a previous writer.


Once a controlling child has disarmed on a DataChannel emergency stop or local interruption, it sends a single `input_stopped` control on SID 1 to its local host. A physical stop carries only `reason: "physical_input"`. It invalidates observations, closes idle OpenCU connections and blocks new display writers, legacy act and OpenCU for two seconds. The network mux rejects it. Both the native pump and the injection side check a 150 ms heartbeat. A separate watchdog also stops a stalled pump when no input arrives. The helper cancels the writer immediately and allows up to one second for the normal signaling stop and FIN. On physical stop it starts one cleanup and joins the same result before acknowledging FIN. An abandoned viewer cannot keep the lease alive. See the [production acceptance test](../../desktop/README.md#multi-process-acceptance) for both WS and HTTP paths.

All terminal paths join input cleanup. A failed release causes a final retry and a local `reset` with code `failed` instead of a clean close. The host fences subsequent writers even if this frame is lost. After a display control open is accepted, the child must exit normally or use the dedicated exit status 20 for a failed session whose input cleanup succeeded. A reported release failure always wins over exit status. Unknown or forced exit requires local intervention before control can resume.

## Native adapters and verification

* On macOS 14 or newer, build the plugin with CGo enabled. ScreenCaptureKit supplies BGRA pixel buffers to [VideoToolbox](https://developer.apple.com/documentation/videotoolbox/vtcompressionsession). The child checks screen access with `CGPreflightScreenCaptureAccess`. Control additionally checks `AXIsProcessTrusted` and listen access, installs a listen-only session tap and posts tagged events at the HID tap. No permission request UI is invoked. Denials include `screen_recording_permission_required`, `accessibility_permission_required` and `physical_monitor_unavailable`.
* On 64-bit Windows the child uses the active console and default input desktop. [Desktop Duplication](https://learn.microsoft.com/en-us/windows/win32/direct3ddxgi/desktop-dup-api) reuses the last frame on timeout, rebuilds after access loss and falls back to GDI BitBlt. The [Media Foundation H.264 encoder](https://learn.microsoft.com/en-us/windows/win32/medfound/h-264-video-encoder) path prefers asynchronous hardware transforms, then tries a synchronous system transform. The dedicated low-level hook pump checks its responsiveness and watches for input clock advances missed by the hooks. All Win32 and COM calls use Go bindings. Cross-compilation does not validate GPU drivers, secure desktop changes, DPI behavior, hook delivery or SendInput on a Windows console.
* Other builds return `display_capture_unsupported` and keep synthetic mode. Both native adapters fit the source within 1280×720, target 20 frames per second and send Annex B H.264 with SPS/PPS on IDRs. The offer must support constrained baseline `42e01f` and packetization mode 1. PLI and FIR request a fresh IDR.
* The default macOS tests need FFmpeg on PATH for independent decoding. Only generated offscreen buffers, simulated events and loopback media are used. The `desktop_offscreen` test build replaces the native backend at compile time. Never ship that fixture. Any future live OS test must require **both** the `desktop_live_os` build tag and `WANCTL_ALLOW_LIVE_OS_TEST=1`. Real screen capture, permissions, OS event delivery and physical interruption require separate attended verification.
