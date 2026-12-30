# wanctl desktop

The Tauri 2 shell embeds `web/`. It has one device gallery, one full-window viewer and a native tray. Closing the window hides it and ends that viewer. The tray keeps running. Show Window restores the gallery. Quit exits the shell. The shell never owns the daemon or its tunnels.

## Run locally

```sh
cd desktop/src-tauri
cargo check --locked
cargo test --locked
cargo run --locked
```

Run `wanctl clientd` separately, under the same login, environment and profile. The bridge uses wire v3. An absent or incompatible daemon gets a reconnect screen. A daemon that omits its optional gallery shows connected with unknown counts and no devices.

Synthetic VP8 and simulated input remain the default. A signed, explicitly enabled macOS or Windows agent can also advertise its live primary display. The viewer distinguishes live H.264 from synthetic video and opens in view-only mode. Both modes still use loopback ICE for media. WS and HTTP relay signaling work independently of that restriction. Cross-device media traversal is outside this phase.

For an interactive test without an account, run `node desktop/tests/preview.mjs` from the repository root with Node 22 and Go. Open the printed loopback URL. The preview builds the real plugin into a temporary directory, supplies synthetic device metadata and simulates approval for synthetic grants only. Its test-only HTTP adapter replaces Tauri invoke and the host. Video and input use real WebRTC. The preview never loads a user profile or captures the screen. Stop it with Ctrl+C.

* `?gallery=empty` shows a valid empty list and `?gallery=unavailable` shows a missing list. Both have unknown counters. Run `node --test desktop/tests/gallery.test.mjs` from the repository root to check these states across refreshes.
* Try arrows, drag, or select a thumbnail. The second device allows viewing only, and the third is offline.
* `?stage=view`, `?stage=human` and `?stage=ai` reach the corresponding live stage. `?offline` omits the test bridge.
* `?stage=verify` exercises video decode, handoff, two keyboard acknowledgements, Escape, reopening in view-only mode and emergency stop. Check `window.previewReport.verified`. The fixture and report are outside `frontendDist`.
* `?stage=stale` simulates an expired gallery handle. `?stage=lost-close` drops a cleanup acknowledgement after checking the pending state. Both report their assertions in `window.previewReport.verified`.

## Local security boundary

The only local main-window permissions are `gallery`, `desktop_open`, `desktop_send`, `desktop_receive` and `desktop_close`. The [Tauri app manifest](https://v2.tauri.app/security/capabilities/) generates permissions for those commands. There is no shell, filesystem, TCP, path, generic RPC, install or arbitrary plugin command. Local assets use a restrictive CSP. The viewer handles only transient WebRTC signaling and input. It receives no profile credentials, launch key, file handles or raw clientd responses.

`src-tauri/src/clientd.rs` implements one call per local connection. The bridge derives the profile scope, verifies the OS peer and private launch key, authenticates both nonces and environment digests with HMAC-SHA256 and supplies the same configuration epoch as Go. The epoch includes canonical, sorted server pins. For each available source on a rendered device Rust retains a distinct opaque handle bound to the profile, configuration and pin generation, device identity, capabilities and source. The viewer passes only `handle` and `intent` to `desktop_open`. A stale selection requires a new gallery render.

No operation is replayed after submitting `start`. A stop during opening waits for the bounded opening result. If accepted, the first outbound signal is stop. The session stays reserved while closing, even after hiding the window or timing out a waiter. Close callers share the result. Only a matching successful terminal acknowledgement confirms cleanup. A terminal error or disconnection also frees the slot and reports failure.

Unix uses the private clientd UDS with owner, mode, link and peer UID checks. Windows uses a local-only named pipe. Both ends check the kernel-reported PID twice, logon SID, user SID, session, token integrity and executable identity. Keep the private launch key ACL and pipe ACL intact. There is no fallback transport.

### Windows packaging

Place `wanctl.exe`, `wanctl-desktop.exe` and `wanctl-desktop.exe.sig` together in the verified installation directory. The shell continues to require the exact sibling `wanctl.exe`. The Go server accepts its own image and, on the server side only, the exact signed desktop sibling. The signature is 64 raw Ed25519 bytes over the ASCII domain `wanctl/desktop/windows/v1`, one zero byte and the 32 raw SHA-256 bytes of the final desktop executable. Use the release signing process after all image changes. Verification uses the release public keys compiled into the daemon. A missing key or signature, different file, link, replaced image or different directory fails closed.

## Desktop operation

1. Prepare a release-keyed agent with a valid host version and the [signed desktop bundle](../plugins/remote-desktop/README.md) installed through `pluginhost.Host.Install` in the active profile's private `plugins` directory. Start the agent in an ordinary user's interactive terminal. The built-in tunnel remains separate. Privileged identities cannot list, install or run either extension. A headless agent cannot grant a desktop session.
2. Pair the controller and pin the canonical server certificate in that profile. Use the stored owner credential. Set `WANCTL_DESKTOP_DISPLAY=1` only on the device agent to opt into live display. Leave it unset for synthetic-only operation. At registration the relay reports synthetic availability and the result of a signed capture preflight. Permission changes may require a fresh registration. The gallery intersects those live owner routes with exact local pins and uses the warm peer metadata cache. No device is dialed to populate it. A fresh lookup, local generation check, pinned mTLS handshake and device-side trust check precede each open. Shared, Portal, delegated, scoped, workspace and LAN sessions cannot open this extension.
3. Select a device and request `view`, `human` or `ai`. The local terminal shows the controller fingerprint and one of `[SYNTHETIC]`, `[LIVE DISPLAY VIEW]` or `[LIVE DISPLAY CONTROL - WILL MOVE MOUSE/KEYBOARD]`. Enter the displayed one-time code to approve that request. A saved rule, `--yes`, bypass mode and remote console decisions cannot approve the desktop. An outstanding prompt expires after 25 seconds or on cancellation. A viewer timeout requires a new selection or an explicit retry.
4. A single helper-owned arbiter serializes control and native commands. View receives `synthetic` or `display`. Control adds `/human` or `/ai` to the selected source. Display control requires a freshly armed physical monitor. Only the helper may append a new epoch after approval. Only a human grant after a fresh frame accepts viewer input. An AI reservation never allows human DataChannel events or bypasses native command policy. A local interruption releases held keys and buttons and blocks display control, OpenCU and legacy act for two seconds, including freshly approved commands. An approved human takeover interrupts and drains the previous AI writer. Stopping invalidates observations and requires a fresh local decision before resuming native commands.

### Wire contract

Each device has a `synthetic` flag and an optional `display` flag, each with its own opaque handle. The legacy `handle` selects only synthetic video. The `display_handle` selects only the live display. Switching between view, human and AI within one source preserves its handle. Switching sources requires the other handle. The original intents `view`, `human` and `ai` always select synthetic. The additional intents `display_view`, `display_human` and `display_ai` explicitly select live video. The optional gallery contains at most 256 devices and fits the complete 64 KiB response. Unknown counters are omitted. Rust verifies the scope and configuration epoch against its own snapshot, including the sorted pin set. The WebView receives neither precondition. The identifiers below are illustrative. Live routes use canonical device IDs.

```json
{
  "ok": true,
  "gallery": {
    "scope": "<profile scope digest>",
    "config_epoch": 42,
    "devices": [{
      "id": "demo/<device-id>",
      "name": "Studio",
      "platform": "macOS",
      "online": true,
      "view": true,
      "control": true,
      "synthetic": true
    }]
  }
}
```

A `remote-desktop` start requires a target, exactly one `args.intent`, a positive budget up to 55 seconds and 32 lowercase hex characters generated by Rust. The same nonce binds `start.id`, extension `request_id` and signal `session`. Each call has a dedicated relay-only mTLS connection. The agent withholds credit until it has checked the original owner proof, peer, SID, deadline, capability and exact local resource, verified the signed child, completed the child's negotiation and rechecked the grant.

Type-5 data chunks carry only nested type-1 JSON signals. Frames may split or coalesce. After `stop` and IPC `fin`, clientd half-closes and drains. The agent reaps the child, revokes the grant and finishes writer cleanup before it acknowledges the stream. Only the corresponding terminal close allows clientd to return `{"ok":true}` with the matching ID. Signal loss, pin replacement, trust loss and expiry cancel the grant. The helper probes silent desktop peers to detect a killed HTTP controller without waiting for a long-poll timeout. An uncertain close never starts a new writer automatically.

### Multi-process acceptance

On macOS or Linux, use an ordinary login with Go, Rust, the Tauri build prerequisites, Python 3 and FFmpeg. From the repository root run

```sh
go test -race -tags desktop_e2e -count=1 -run '^TestL3DesktopLoopback$' -v .
```

The test creates private profiles, ephemeral keys, a real loopback relay, an agent with its own pseudo-terminal, two clientd processes, the Rust command bridge and a signed Pion child. A headless Pion receiver drives the typed Rust commands in place of the WebView. It verifies DTLS-SRTP, decodes moving VP8 frames with FFmpeg and checks ordered DataChannel replies. It also tests stale handles, restricted credentials, artifact tampering, declined consent, emergency stop, takeover, trust changes and abrupt process death. Each carrier run exercises an actual 55-second grant, including input near expiry. No GUI, user profile, screen capture or input device is needed.

On macOS the display acceptance suite additionally signs two offscreen-only test binaries, one with a simulated failed monitor. It replaces the platform OpenCU launcher with a cancellable test double and keeps the actual agent policy, terminal, signed host, relay, clientd, Rust bridge and WebRTC peer. Use `go test -race -tags desktop_e2e -count=1 -run '^TestL3DesktopDisplay$' -v .`. It never invokes the live adapters. The optional `node desktop/tests/preview.mjs --offscreen` fixture uses the same generated frames. It supports `?stage=physical` and `?stage=cooldown` for the stopped states.

## Dependency boundary

Use the committed lockfile. `python3 desktop/tests/licenses.py` (Python 3.11+) checks every locked package across all targets, plugin Go license fingerprints including test-only transitives, top-level license notices for both Go modules, and the core media dependency boundary. Go downloads run against temporary copies of module files. Select MIT or Apache-2.0 when offered alternatives. The target parser's [LLVM exception](https://spdx.org/licenses/LLVM-exception.html) grants extra permissions under Apache-2.0.

The default Tauri graph includes packages outside this project's allowlist. Four small, original, unpublished Apache-2.0 adapters in `compat/` implement the APIs the pinned versions actually use. The package names in `[patch.crates-io]` are dependency resolution keys. The local versions carry `+wanctl` and contain no upstream implementation.

| Adapter | Scope |
| --- | --- |
| `html` | HTML5 parsing and serialization for bundled assets via html5ever and RcDom. Implements the literal selectors used for CSP edits and fails closed on new selectors. |
| `option` | Option membership for dirs-sys. |
| `xid` | Rust identifiers via unicode-xid. |
| `url-names` | URLPattern name properties via regex. |

Keep `flate2` at 1.1.9 and `idna_adapter` at 1.0.0 on updates. The [ASCII-only IDNA backend](https://docs.rs/crate/idna_adapter/1.0.0) is appropriate only for this local shell. Do not extend it to arbitrary web navigation or remote-domain authorization. Device names remain UTF-8 data. Fonts are local fallbacks. The mark and native icons reuse the portal's own artwork. Re-run the graph audit and adapter tests before any dependency upgrade.
