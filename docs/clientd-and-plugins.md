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

Local protocol v3 carries typed exec arguments and separate stdout and stderr
frames. A confirmed exit carries `executed`, the device exit code and an
optional warning code. An older agent can run a command without honoring
elevation. Both CLI paths report that it ran and preserve its nonzero exit
code. A zero device exit still fails the CLI's elevation requirement.
The CLI reads scripts locally before submission. Oversized commands take the
direct path before writing `start`.
Each connection carries one call. Frames use a type byte, big-endian 32-bit
payload length and payload. JSON is limited to 64 KiB, binary chunks to
256 KiB. Both sides authenticate with separate HMAC-SHA256 proofs covering
their nonces, versions, scope and environment digests before any request.
`start` names the request ID, operation, target, configuration epoch and time
budget. Only `exec` accepts `budget_ms=0`, which leaves the stream running
until completion, cancellation, lease revocation or IPC disconnect. Explicit
caller deadlines still apply. Other operations retain their five-minute
maximum. After `accepted`, independent read and write directions carry binary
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

## TCP forwarding

The only remote extension in v1 is the built-in `tunnel.connect` operation.
It ships in the agent binary and cannot install or start a separate executable.
The agent needs an ordinary user session on macOS, Linux or Windows. Root,
SYSTEM, Session 0, elevated and unverified identities get an inert
`DisabledHost`, an empty listing and `privileged_host_disabled`. No flag,
environment variable or policy mode enables extensions for these identities.

Upgrade the relay and agent first. Pin the device and complete `wanctl pair`
before starting a tunnel. Even an agent running with `--yes` requires an
existing pairing. The relay must attest to an own-device controller session.
The device also checks the authenticated controller fingerprint and excludes
Portal administrators, shares, delegated and scoped credentials, workspace
connections and LAN tickets. An older relay lacks this attestation and the
agent returns `extension_denied`. An older agent that cannot negotiate v1
produces `extension_unsupported`. The CLI never downgrades to a shell.

For a service on the device's loopback port 8000, run this on the device.

```sh
wanctl rules add --kind network.connect --pattern 127.0.0.1:8000
```

Run either command on the controller. Each command stays in the foreground
until interrupted or disconnected. The first example lets local applications
reach the service at `127.0.0.1:8080`. Other processes on the controller can
also reach this local port. Use the second form when local authentication is
needed.

```sh
wanctl tunnel --target lab -L 8080:127.0.0.1:8000
wanctl tunnel --target lab -D 1080
```

For `-D`, supply a private `WANCTL_SOCKS_PASSWORD` in the controller's
environment and configure the application with that password and the username
`wanctl` (or set `--socks-user`). Each field must contain 1–255 bytes.
The local [SOCKS5](https://www.rfc-editor.org/rfc/rfc1928) listener requires
[username and password authentication](https://www.rfc-editor.org/rfc/rfc1929).
The credentials travel in cleartext on loopback only. They never enter the
relay stream. Only TCP CONNECT is accepted. Both modes bind to `127.0.0.1`.
Public binds, reverse forwarding, BIND and UDP ASSOCIATE are unavailable.

Listening locally grants no access to a destination. Every connection needs
an exact device rule, even in bypass mode. To request `db.example:5432`,
approve both `db.example:5432` and the intended numeric endpoint, for example
`192.0.2.10:5432`. Use lowercase DNS names and bracket IPv6 literals.
The agent checks the name before DNS, picks only an approved address, then
dials that numeric address once. A different DNS answer cannot expand access.
Each numeric rule also permits direct requests for that exact IP and port.
Run `wanctl rules list` and `wanctl rules rm INDEX` on the device to revoke.

The device allows 16 simultaneous streams across all tunnel connections.
Each stream has a 64 MiB combined byte budget, a 30-second idle timeout and
a one-minute lifetime. Active streams recheck device rules and trust every
100 ms. Removing a rule drops its streams without restarting the agent.
Re-adding the same rule authorizes new streams only. Every 250 ms the
controller checks the pinned device and any stored token used to connect.
Local logout, pin changes, relay lease revocation or a broken transport close
the affected session and sockets. A TCP half-close still allows the other
direction to drain. A process killed without a final close can leave an HTTP
poll pending. The mux probes a quiet peer once per second and closes the
channel after three seconds without a valid frame. These control frames do
not extend the TCP idle budget.

## Signed external extensions

`internal/pluginhost` also provides an internal API for signed external
bundles. This API remains separate from the agent's built-in tunnel host.
The remote wire exposes no installation or arbitrary launch operation.
`NewHost` and every live operation check OS identity before accessing state.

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
* Negotiate a fresh relay-only mTLS connection with `Client.DialExtension`,
  `NewMux` on the controller and `AcceptMux` on the agent. The first frame
  goes directly to extension negotiation. The handshake requires
  `ext_hello` and `ext_ok` with extension version 1. Never return the
  connection to the sequential RPC pool. SID zero carries connection
  controls. Initiator streams use odd IDs and responder streams even IDs.
  IDs increase without reuse. A data payload starts with the 32-bit SID and
  64-bit sequence number in big-endian order. The first sequence is 1.
  Each side grants byte credit and replenishes it as reads consume data.
  There are at most 16 streams, each with a 256 KiB receive window.
* A pending transport stream still needs a grant. Bind it to one peer, SID,
  request, plugin, method, resource and deadline. Call `Gate.Admit` before
  `Host.Open`. Grants are single-use and expire within one minute. Cancel
  the session context on disconnect and call `Gate.Revoke` on policy changes.
* Both `-L` and authenticated `-D` become one exact TCP forward per local
  socket. The wire `open` includes the requested host and port in `resource`
  and the loopback listener in `bind`. Only the agent supplies the resolution
  to `TunnelPolicy.Validate`. Bind its numeric endpoint to the grant.
  `Mux.Pending` withholds credit until the device has approved the operation,
  connected and rechecked the grant. Only then send `accepted` and acknowledge
  the local CONNECT.
* Use one `Arbiter` per device and active desktop in the user helper. Route
  all writers through it. Only a fresh local consent prompt can call
  `Approve` with the observed epoch. Call `Observed` after a fresh frame,
  then `Dispatch` for each ordered input. The quiesce hook must stop pending
  actions, release keys and buttons, and discard prior frames and indices.
  Physical input and Escape always revoke, including during handoff.
  Disconnect never restores the prior writer. Failed cleanup keeps input
  stopped.
