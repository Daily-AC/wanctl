# Remote Desktop plugin

This is a separate Go module and a single-use, unprivileged `stdio-v1` executable. [Pion WebRTC v4](https://pkg.go.dev/github.com/pion/webrtc/v4) and all media dependencies stay outside the wanctl core. The current capture and input are synthetic. Windows and macOS native capture stubs fail closed. There is no screen capture, OS injection, global keyboard hook, clipboard, file transfer or background service.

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
* The data stream carries nested type-1 frames, each containing one flat JSON signal. All signals require `session` equal to the 32-hex-character `request_id` and `generation:1`. The viewer sends `op:"offer"` with `sdp` for receive-only VP8 video and an SCTP data channel. The plugin replies with `op:"answer"` and `sdp`. Both sides send `op:"trickle-ice"` with `candidate`, optional `sdpMid` and `sdpMLineIndex`, then `op:"end"` for end of candidates. Keep the signaling stream open. `op:"stop"` ends the peer. Restarting requires a new grant and nonce.
* [DTLS-SRTP](https://www.rfc-editor.org/rfc/rfc8827) carries video. The synthetic peer restricts local and remote addresses to loopback, disables mDNS and supplies no STUN or TURN servers. The existing relay is not a TURN server. No frames are embedded in signaling or HTTP polling. Keep SDP, ICE and input out of logs.

## Control

| Verified method | Bound resource | Result |
| --- | --- | --- |
| `view` | `synthetic` | View-only video |
| `control` | `synthetic/human/<epoch>` | One approved human input lease |
| `control` | `synthetic/ai/<epoch>` | AI owns the synthetic lease. Human channel input is denied. |
| `view` | `display` | Native capture unavailable in this MVP |

The relay-facing controller supplies only `synthetic`, `synthetic/human` or `synthetic/ai`. The signed child receives the resolved resources in the table. The host rejects `display` before prompting or launching a child.

The user helper issues a positive JavaScript-safe integer epoch and binds it to the grant. The plugin uses that epoch as its local fence. The helper must own the monotonic counter across child launches and stop any old writer before approving a new one. A human takeover invalidates old screenshots, interrupts in-flight actions, drains state and waits for a fresh frame. Cleanup failure leaves input stopped. No writer is queued. AI can regain control only by a new, explicit human decision and a fresh observation.

The viewer creates the [ordered, reliable DataChannel](https://www.rfc-editor.org/rfc/rfc8831) labeled `input` with protocol `wanctl.input.v1` and no lifetime or retransmit limit. Only the first such channel is attached. Text messages are capped at 1 KiB. Every input needs the active `epoch` and the next `seq` starting at 1. Send `keydown` or `keyup` with a supported `code`. Every `pointermove`, `pointerdown` or `pointerup` requires explicit normalized `x` and `y` and a `button` from 0 to 2, including when a value is zero. These values are consumed by the synthetic sink only.

The plugin returns `state`, `ack` or `rejected` with mode, epoch, readiness and optional reason. A message cannot request or approve a lease. Escape and `{"type":"stop"}` revoke input regardless of epoch. A trusted local input monitor must call `Revoke(PhysicalInput)` or `Revoke(Escape)` and cancel the corresponding grant. The tests exercise those entrypoints directly. Signal loss, transport loss, expiration and cancellation stop the peer. Disconnect never restores a previous writer.


Once a controlling child has disarmed on a DataChannel emergency stop, it sends a single `input_stopped` control on SID 1 to its local host. This control has no input payload. The network mux rejects it. The helper cancels the writer immediately and allows up to one second for the normal signaling stop and FIN. An abandoned viewer cannot keep the lease alive. See the [production acceptance test](../../desktop/README.md#multi-process-acceptance) for both WS and HTTP paths.
