# wanctl desktop

The Tauri 2 shell embeds `web/`. It has one device gallery, one full-window viewer and a native tray. Closing the window hides it and ends that viewer. The tray keeps running. Show Window restores the gallery. Quit exits the shell. The shell never owns the daemon or its tunnels.

## Run locally

```sh
cd desktop/src-tauri
cargo check --locked
cargo test --locked
cargo run --locked
```

Run `wanctl clientd` separately, under the same login, environment and profile. An absent or incompatible daemon gets a reconnect screen. A v2 daemon implementing only `ping` shows connected with unknown counts and no devices. Device discovery and desktop dispatch still require the Phase 1A additions below.

For an interactive test without an account, run `node desktop/tests/preview.mjs` from the repository root with Node 22 and Go. Open the printed loopback URL. The preview builds the real plugin into a temporary directory, supplies synthetic device metadata and simulates approval for synthetic grants only. Its test-only HTTP adapter replaces Tauri invoke and the host. Video and input use real WebRTC. The preview never loads a user profile or captures the screen. Stop it with Ctrl+C.

* Try arrows, drag, or select a thumbnail. The second device allows viewing only, and the third is offline.
* `?stage=view`, `?stage=human` and `?stage=ai` reach the corresponding live stage. `?offline` omits the test bridge.
* `?stage=verify` exercises video decode, handoff, two keyboard acknowledgements, Escape, reopening in view-only mode and emergency stop. Check `window.previewReport.verified`. The fixture and report are outside `frontendDist`.
* `?stage=stale` simulates an expired gallery handle. `?stage=lost-close` drops a cleanup acknowledgement after checking the pending state. Both report their assertions in `window.previewReport.verified`.

## Local security boundary

The only local main-window permissions are `gallery`, `desktop_open`, `desktop_send`, `desktop_receive` and `desktop_close`. The [Tauri app manifest](https://v2.tauri.app/security/capabilities/) generates permissions for those commands. There is no shell, filesystem, TCP, path, generic RPC, install or arbitrary plugin command. Local assets use a restrictive CSP. The viewer handles only transient WebRTC signaling and input. It receives no profile credentials, launch key, file handles or raw clientd responses.

`src-tauri/src/clientd.rs` implements one call per local connection. The bridge derives the profile scope, verifies the OS peer and private launch key, authenticates both nonces and environment digests with HMAC-SHA256 and supplies the same configuration epoch as Go. The epoch includes canonical, sorted server pins. For each rendered device Rust retains an opaque handle bound to the observed profile, epoch, identity and capabilities. The viewer passes only `handle` and `intent` to `desktop_open`. A stale selection requires a new gallery render.

No operation is replayed after submitting `start`. A stop during opening waits for the bounded opening result. If accepted, the first outbound signal is stop. The session stays reserved while closing, even after hiding the window or timing out a waiter. Close callers share the result. Only a matching successful terminal acknowledgement confirms cleanup. A terminal error or disconnection also frees the slot and reports failure.

Unix uses the same private UDS as clientd, with owner, mode, link and peer UID checks. On Windows package `wanctl.exe` beside the shell. The pipe client checks the server PID twice, the logon SID, user SID, session, token integrity, server image file identity and private key ACL. The current Go server also requires the caller to be the same executable as itself. Before shipping Windows, add an explicitly trusted, verified sibling desktop image to the server-side peer check. Keep the same logon, token, image and local-pipe restrictions. There is no fallback transport.

## Phase 1A integration

The existing `feat/tunnel-plugin-and-ext-stream` controller uses wire v2. Its agent only dispatches the built-in tunnel. These are the extra connections for the desktop MVP.

1. Extend `internal/clientd/server.go`'s `ping` result with the optional `gallery` object below. Return only authorized, canonical device IDs and bounded display fields. Omit unknown counters. These are aggregate local values, never a request to dial every device. Limit responses to 64 KiB and 256 devices.
2. In `internal/clientd/wire.go` validate a new `remote-desktop` start with target and exactly one `args.intent` from `view`, `human` or `ai`. The 32 lowercase hex characters in `start.id` come from 16 random bytes in Rust. Reuse that ID as the extension `request_id` and signaling session nonce. The desktop budget is 55 seconds. Each change of writer opens a fresh authorized call. The previous call must report successful cleanup first.
3. In `dispatch` pass the input channel and `emit(Event{Kind:"data", Data:chunk})` to the stream in both directions. Each clientd type-5 payload is part of the [plugin's framed signaling stream](../plugins/remote-desktop/README.md). Preserve bytes across arbitrary chunk boundaries. The extension mux supplies SID, sequence and credit. After `stop` and clientd `fin`, close the write side, drain, quiesce and release the grant, then return `result` with `{"ok":true}` and the matching ID. Cancel or signal loss closes the stream and revokes the lease. Never reconnect or retry an uncertain handoff automatically.
4. Use `Client.DialExtension` and `pluginhost.NewMux` on a fresh, pinned relay-only mTLS connection. Use `AcceptMux` and `Mux.Pending` in `internal/agent/extension.go`. Preserve the original owner-only `AuthenticatedPeer` checks including `ExtensionSource=controller`. No LAN upgrade, portal, delegated identity, workspace, scoped access or ordinary RPC pooling. Relay bytes carry signaling only.
5. Route `remote-desktop` separately from `NewTunnelHost`, through the signed `NewHost` in an ordinary logged-in user helper. Keep privileged entrypoints inert. Recheck device trust, policy, capability, local consent and the exact resource in `Gate.Admit` and `Host.Open`. As in `tunnelHost.Open`, bind peer, SID and deadline as well as request ID, method and resource. **A pending stream has no credit.** The current external `userHost.Open` needs to call `wire.accept()` after successful child negotiation and final grant recheck, before `bridge`. A plain call to `bridge` on a pending stream will stall.
6. One helper-owned `pluginhost.Arbiter` per device and active desktop must serialize legacy act, OpenCU and remote writers. Resolve the mode and next epoch in that helper. Verify that the admitted resource matches the locally issued epoch. Never treat a controller-supplied number, a remembered permission, a click in the viewer or a data message as approval. Revoke the stream on helper stop, physical input, lock, user switch, consent expiry or loss of trust. The isolated plugin has no access to a running OpenCU process.

This additive ping example uses a test device.

```json
{
  "ok": true,
  "gallery": {
    "pending_approvals": 2,
    "active_tunnels": 1,
    "devices": [{
      "id": "demo/studio",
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

## Dependency boundary

Use the committed lockfile. `python3 desktop/tests/licenses.py` (Python 3.11+) checks every locked package across all targets, Go license fingerprints including test-only transitives, and top-level license notices. Go downloads run against a temporary copy of the plugin module. Select MIT or Apache-2.0 when offered alternatives. The target parser's [LLVM exception](https://spdx.org/licenses/LLVM-exception.html) grants extra permissions under Apache-2.0.

The default Tauri graph includes packages outside this project's allowlist. Four small, original, unpublished Apache-2.0 adapters in `compat/` implement the APIs the pinned versions actually use. The package names in `[patch.crates-io]` are dependency resolution keys. The local versions carry `+wanctl` and contain no upstream implementation.

| Adapter | Scope |
| --- | --- |
| `html` | HTML5 parsing and serialization for bundled assets via html5ever and RcDom. Implements the literal selectors used for CSP edits and fails closed on new selectors. |
| `option` | Option membership for dirs-sys. |
| `xid` | Rust identifiers via unicode-xid. |
| `url-names` | URLPattern name properties via regex. |

Keep `flate2` at 1.1.9 and `idna_adapter` at 1.0.0 on updates. The [ASCII-only IDNA backend](https://docs.rs/crate/idna_adapter/1.0.0) is appropriate only for this local shell. Do not extend it to arbitrary web navigation or remote-domain authorization. Device names remain UTF-8 data. Fonts are local fallbacks. The mark and native icons reuse the portal's own artwork. Re-run the graph audit and adapter tests before any dependency upgrade.
