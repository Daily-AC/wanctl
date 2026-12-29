# Local controller and plugin host contracts

## Dependency licenses

This foundation adds no Go modules. The 23 modules listed in `go.mod` at
introduction use permissive licenses including Apache-2.0, MIT, BSD and ISC.
Their license files contain no AGPL terms. The platform adapters use
`golang.org/x/sys` (BSD-3-Clause), and the local integration test uses
`github.com/coder/websocket` (ISC).

The v1 plugin manifest has a separate rule. Its `license` field accepts only
`Apache-2.0` or `MIT`. Review the plugin's bundled dependencies independently
before distribution.

## Controller

`wanctl clientd` serves the current profile in the foreground. Use
`wanctl clientd ping` to exercise local startup and authentication without
contacting a device. An automatically started daemon exits after two idle
minutes. Set `WANCTL_CLIENTD=1` or `wanctl config set clientd=on` to opt in
for `wanctl status --target` and ordinary `wanctl exec`. Use
`WANCTL_CLIENTD=0` to override the profile for one invocation. Workspace
commands, tunnels, local and hosted MCP, and the device agent keep their
own connection paths.

The endpoint binds the OS login, canonical configuration directory and
profile. The daemon pins its profile at startup. Unix uses a private directory,
a private socket and kernel UID checks on both ends. Windows uses one local
named pipe per logon and profile with user-only access, PID, token, session
and executable checks. Each launch publishes a fresh private key file. The
daemon has no TCP listener. Software already running as the same user can
access that user's state. Protect the entire login accordingly.

Local protocol v2 adds typed exec arguments, separate stdout and stderr
frames and a terminal exit code. The CLI reads scripts locally before
submission. Oversized commands take the direct path before writing `start`.
Each connection carries one call. Frames use a type byte, big-endian 32-bit
payload length and payload. JSON is limited to 64 KiB, binary chunks to
256 KiB. Both sides authenticate with separate HMAC-SHA256 proofs covering
their nonces, versions, scope and environment digests before any request.
`start` names the request ID, operation, target, configuration epoch and time
budget. After `accepted`, independent read and write directions carry binary
chunks and control messages. `fin` ends input. A terminal `result` or `error`
ends the call. Abandoning a call requires `Cancel` or context cancellation.

A disabled or unavailable daemon can fall back before the first write of
`start`. Environment credentials stay in the invoking process. A verified
version or environment mismatch can also fall back. An authentication or
scope failure is fatal. After submission, losing the response returns
`outcome_unknown`, including when `accepted` was lost. Never replay it.

Each server generation owns one ordinary `client.SessionPool`. The existing
pool keeps the relay, token digest, transport, LAN, peer, pin, identity and
canonical target keys. A change to profile, credentials, pin bindings, proxy
policy or network replaces the generation. Active leases are cancelled and
idle connections are closed. The daemon checks before each call and every
second. Local logout and server pin changes also send a best-effort
`invalidate` to an existing daemon. Changes to trust-store timestamps alone
leave the pool warm.

## Signed extensions

`internal/pluginhost` is an internal user-session API. No plugin command,
remote extension listener, forwarding service, desktop engine or agent
integration is enabled by this foundation. Keep the package out of privileged
service entrypoints. `NewHost` and every live operation enforce OS identity
before accessing plugin state. Unknown, service or elevated identities receive
`privileged_host_disabled` and an empty listing.

A bundle supplies the exact bytes of `plugin.json`, the detached binary
`plugin.json.sig` and an artifact reader. Sign the concatenation of the ASCII
string `wanctl/plugin/v1`, a zero byte and the verbatim manifest. Verification
uses the release build's Ed25519 public keys. The comma-separated
`pluginhost.RevokedKeyIDs` build value and host revocations can only remove
trust. Use a concrete host release version for compatibility checks.

The v1 schema is defined by `Manifest`. Its execution model is
`runtime=stdio-v1`, `privilege=user`, `host_api=1`. The signed operations and
capabilities must agree with the host's closed vocabulary.

| Plugin | Method | Capability |
| --- | --- | --- |
| tunnel | connect | network.connect |
| opencu | discover | desktop.view |
| opencu | call | desktop.input |
| remote-desktop | view | desktop.view |
| remote-desktop | control | desktop.input |

Use an absolute, owner-only plugin directory under a trusted parent.
Installation verifies artifact size and SHA-256, then atomically switches the
active generation. The host rechecks the manifest and executable on startup,
uses a private verified launch copy and directly starts a native executable
without arguments or inherited application credentials. The child must echo
the signed plugin ID, version and host API during negotiation. Closing or
revoking the operation terminates the child. Signature verification identifies
the publisher. A native process still has the user's OS permissions. Deploy
only trusted code and enforce any necessary OS isolation in the user helper
before enabling a capability.

## Extension adapter responsibilities

* Construct `Peer` from the original authenticated relay open, actual
  session, device, controller TLS fingerprint and trusted connection role.
  Reject portal, workspace and delegated contexts. Independently supply all
  four policy callbacks. Relay exec permission grants no network authority.
* Negotiate a dedicated connection with `NewMux`. The handshake requires
  `ext_hello` and `ext_ok` with extension version 1. Never return the
  connection to the sequential RPC pool. SID zero carries connection
  controls. Initiator streams use odd IDs and responder streams even IDs.
  IDs increase without reuse. A data payload starts with the 32-bit SID and
  64-bit sequence number in big-endian order. The first sequence is 1.
  Each side grants byte credit and replenishes it as reads consume data.
  There are at most 16 streams, each with a 256 KiB receive window.
* An accepted transport stream still needs a grant. Bind it to one peer,
  request, plugin, method, resource and deadline. Call `Gate.Admit` before
  `Host.Open`. Grants are single-use and expire within one minute. Cancel
  the session context on disconnect and call `Gate.Revoke` on policy changes.
* For a local TCP `-L` forward, supply the exact approved name, port and
  resolved IP to `TunnelPolicy.Validate`. Pass the returned numeric address
  as the grant resource and dial that exact endpoint. Bind only to loopback.
  Each connection needs its own authorization. A future forwarding adapter
  must enforce concurrency, byte and idle limits.
* Use one `Arbiter` per device and active desktop in the user helper. Route
  all writers through it. Only a fresh local consent prompt can call
  `Approve` with the observed epoch. Call `Observed` after a fresh frame,
  then `Dispatch` for each ordered input. The quiesce hook must stop pending
  actions, release keys and buttons, and discard prior frames and indices.
  Physical input and Escape always revoke, including during handoff.
  Disconnect never restores the prior writer. Failed cleanup keeps input
  stopped.
