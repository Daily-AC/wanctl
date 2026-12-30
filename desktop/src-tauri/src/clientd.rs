//! Controller wire v3. No generic RPC, paths, keys, environment overrides or
//! arbitrary endpoint selection are exposed to the WebView.
#[cfg(unix)]
#[path = "clientd/unix.rs"]
mod platform;
#[cfg(windows)]
#[path = "clientd/windows.rs"]
mod platform;
mod profile;
mod stream;

use base64::{engine::general_purpose::STANDARD, Engine};
use hmac::{Hmac, Mac};
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use sha2::Sha256;
use std::{io, time::Duration};
use tokio::{
    io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt},
    time::timeout,
};
use zeroize::Zeroizing;

pub use stream::{Intent, Sessions, Signal};

const VERSION: u32 = 3;
const JSON: u8 = 1;
const DATA: u8 = 5;
const MAX_CONTROL: usize = 64 << 10;
const MAX_DATA: usize = 256 << 10;
const HANDSHAKE: Duration = Duration::from_secs(3);
const SESSION: Duration = Duration::from_secs(55);

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum Error {
    Offline,
    Untrusted,
    Unsupported,
    Invalid,
    Stale,
    Busy,
    Closed,
    OutcomeUnknown,
    PhysicalCooldown,
}

impl From<io::Error> for Error {
    fn from(_: io::Error) -> Self {
        Self::Closed
    }
}

pub type Result<T> = std::result::Result<T, Error>;

#[derive(Clone, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Device {
    pub id: String,
    name: String,
    platform: String,
    pub online: bool,
    pub view: bool,
    pub control: bool,
    synthetic: bool,
    #[serde(default)]
    display: bool,
}

#[derive(Clone, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Gallery {
    #[serde(skip)]
    pub binding: Binding,
    // Derived from ping.gallery presence, never from optional counters.
    #[serde(skip)]
    available: bool,
    #[serde(default, skip_serializing)]
    scope: Option<String>,
    #[serde(default, skip_serializing)]
    config_epoch: Option<u64>,
    pub pending_approvals: Option<u32>,
    pub active_tunnels: Option<u32>,
    #[serde(default)]
    pub devices: Vec<Device>,
}

// Keep this precondition in Rust. A profile switch or trust change between
// the status query and the next open must never retarget an approval.
#[derive(Clone, Default, Eq, PartialEq)]
pub struct Binding {
    scope: String,
    epoch: u64,
}

// Only the rendered handle crosses back from the WebView. The canonical
// target and the generation (including the sorted pin set) are inseparable.
#[derive(Clone, Serialize)]
pub struct Target {
    // The legacy field remains synthetic-only even on dual-source devices.
    #[serde(skip_serializing_if = "Option::is_none")]
    handle: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    display_handle: Option<String>,
    #[serde(flatten)]
    device: Device,
    #[serde(skip)]
    binding: Binding,
}

#[derive(Default, Clone, Serialize)]
pub struct Presented {
    gallery_available: bool,
    pending_approvals: Option<u32>,
    active_tunnels: Option<u32>,
    devices: Vec<Target>,
}

impl Presented {
    pub fn publish(&mut self, snapshot: Result<Gallery>) -> Result<Self> {
        let previous = std::mem::take(self);
        let gallery = snapshot?;
        let mut devices = Vec::with_capacity(gallery.devices.len());
        for device in gallery.devices {
            // Polling counters alone must not invalidate an in-flight click.
            let entry = previous
                .devices
                .iter()
                .find(|e| e.binding == gallery.binding && e.device == device);
            devices.push(match entry {
                Some(e) => e.clone(),
                None => Target {
                    handle: device.synthetic.then(request_id).transpose()?,
                    display_handle: device.display.then(request_id).transpose()?,
                    device,
                    binding: gallery.binding.clone(),
                },
            });
        }
        *self = Self {
            gallery_available: gallery.available,
            pending_approvals: gallery.pending_approvals,
            active_tunnels: gallery.active_tunnels,
            devices,
        };
        Ok(self.clone())
    }

    pub fn resolve(&mut self, handle: &str, intent: Intent, live: &Gallery) -> Result<Target> {
        let index = self
            .devices
            .iter()
            .position(|e| {
                e.handle.as_deref() == Some(handle) || e.display_handle.as_deref() == Some(handle)
            })
            .ok_or(Error::Stale)?;
        let target = &self.devices[index];
        if target.binding != live.binding || !live.devices.contains(&target.device) {
            // Switching back must not resurrect a rejected handle. Only a
            // new gallery render can issue another selection.
            self.devices.swap_remove(index);
            return Err(Error::Stale);
        }
        let d = &target.device;
        let source = match intent {
            Intent::DisplayView | Intent::DisplayHuman | Intent::DisplayAi => {
                target.display_handle.as_deref()
            }
            Intent::View | Intent::Human | Intent::Ai => target.handle.as_deref(),
        };
        if source != Some(handle)
            || !d.online
            || !d.view
            || !matches!(intent, Intent::View | Intent::DisplayView) && !d.control
        {
            return Err(Error::Untrusted);
        }
        Ok(target.clone())
    }
}

impl Gallery {
    fn validate(self) -> Result<Self> {
        let mut seen = std::collections::HashSet::new();
        if self.devices.len() > 256 {
            return Err(Error::Invalid);
        }
        for d in &self.devices {
            if !valid_target(&d.id)
                || !seen.insert(&d.id)
                || d.name.trim().is_empty()
                || d.name.len() > 256
                || d.platform.len() > 64
                || d.name
                    .chars()
                    .chain(d.platform.chars())
                    .any(char::is_control)
                || d.control && !d.view
            {
                return Err(Error::Invalid);
            }
        }
        Ok(self)
    }
}

fn valid_target(id: &str) -> bool {
    !id.is_empty() && id.len() <= 512 && id.trim() == id && !id.chars().any(char::is_control)
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Ping {
    ok: bool,
    // Optional, additive v3 result. An older daemon can authenticate but
    // doesn't have gallery counts. Do not invent zeros or device records.
    gallery: Option<Gallery>,
}

#[derive(Serialize)]
struct Request<'a> {
    id: &'a str,
    op: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    target: Option<&'a str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    args: Option<Arguments>,
    config_epoch: u64,
    budget_ms: u32,
}

#[derive(Serialize)]
struct Arguments {
    intent: Intent,
}

#[derive(Serialize)]
struct Start<'a> {
    kind: &'static str,
    request: Request<'a>,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Hello {
    kind: String,
    version: u32,
    scope: String,
    nonce: String,
    env: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    mac: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Control<T> {
    kind: String,
    id: String,
    #[serde(default)]
    code: String,
    result: Option<T>,
}

fn random<const N: usize>() -> Result<[u8; N]> {
    let mut bytes = [0; N];
    getrandom::fill(&mut bytes).map_err(|_| Error::Untrusted)?;
    Ok(bytes)
}

fn request_id() -> Result<String> {
    Ok(format!("{:032x}", u128::from_be_bytes(random()?)))
}

fn proof(key: &[u8], role: &str, client: &Hello, server: &Hello) -> Result<Hmac<Sha256>> {
    let mut mac = Hmac::<Sha256>::new_from_slice(key).map_err(|_| Error::Untrusted)?;
    mac.update(b"wanctl/clientd/");
    mac.update(role.as_bytes());
    mac.update(b"\0");
    mac.update(client.scope.as_bytes());
    mac.update(b"\0");
    mac.update(&client.version.to_be_bytes());
    mac.update(&server.version.to_be_bytes());
    for field in [&client.nonce, &server.nonce, &client.env, &server.env] {
        let mut data = [0u8; 32];
        if STANDARD
            .decode_slice(field, &mut data)
            .map_err(|_| Error::Untrusted)?
            != 32
        {
            return Err(Error::Untrusted);
        }
        mac.update(&data);
    }
    Ok(mac)
}

async fn authenticate<S, F>(
    io: &mut S,
    scope: String,
    environment: [u8; 32],
    secret: F,
) -> Result<()>
where
    S: AsyncRead + AsyncWrite + Unpin,
    F: FnOnce() -> Result<Zeroizing<Vec<u8>>>,
{
    let mut req = Hello {
        kind: "hello".into(),
        version: VERSION,
        scope,
        nonce: STANDARD.encode(random::<32>()?),
        env: STANDARD.encode(environment),
        mac: String::new(),
    };
    write_json(io, &req).await?;
    let challenge: Hello = read_json(io).await.map_err(|_| Error::Untrusted)?;
    if challenge.kind != "challenge" || challenge.scope != req.scope || challenge.version == 0 {
        return Err(Error::Untrusted);
    }
    // clientd has published the current launch key by the time it replies.
    let key = secret()?;
    if key.len() != 32 {
        return Err(Error::Untrusted);
    }
    proof(&key, "server", &req, &challenge)?
        .verify_slice(
            &STANDARD
                .decode(&challenge.mac)
                .map_err(|_| Error::Untrusted)?,
        )
        .map_err(|_| Error::Untrusted)?;
    if challenge.version != VERSION || challenge.env != req.env {
        return Err(Error::Unsupported);
    }
    req.kind = "proof".into();
    req.mac = STANDARD.encode(
        proof(&key, "client", &req, &challenge)?
            .finalize()
            .into_bytes(),
    );
    drop(key);
    write_json(io, &req).await?;
    let ack: Control<serde::de::IgnoredAny> = read_json(io).await.map_err(|_| Error::Untrusted)?;
    if ack.kind != "ready" || !ack.id.is_empty() || !ack.code.is_empty() || ack.result.is_some() {
        return Err(Error::Untrusted);
    }
    Ok(())
}

fn size_ok(kind: u8, n: usize) -> bool {
    n > 0
        && match kind {
            JSON => n <= MAX_CONTROL,
            DATA => n <= MAX_DATA,
            _ => false,
        }
}

async fn read_frame(input: &mut (impl AsyncRead + Unpin)) -> Result<(u8, Vec<u8>)> {
    let kind = input.read_u8().await?;
    let n = input.read_u32().await? as usize;
    if !size_ok(kind, n) {
        return Err(Error::Invalid);
    }
    let mut body = vec![0; n];
    input.read_exact(&mut body).await?;
    Ok((kind, body))
}

async fn read_json<T: DeserializeOwned>(input: &mut (impl AsyncRead + Unpin)) -> Result<T> {
    let (kind, body) = read_frame(input).await?;
    if kind != JSON {
        return Err(Error::Invalid);
    }
    serde_json::from_slice(&body).map_err(|_| Error::Invalid)
}

async fn write_frame(output: &mut (impl AsyncWrite + Unpin), kind: u8, body: &[u8]) -> Result<()> {
    if !size_ok(kind, body.len()) {
        return Err(Error::Invalid);
    }
    output.write_u8(kind).await?;
    output.write_u32(body.len() as u32).await?;
    output.write_all(body).await?;
    output.flush().await?;
    Ok(())
}

async fn write_json(output: &mut (impl AsyncWrite + Unpin), value: &impl Serialize) -> Result<()> {
    let body = serde_json::to_vec(value).map_err(|_| Error::Invalid)?;
    write_frame(output, JSON, &body).await
}

async fn submit<S: AsyncRead + AsyncWrite + Unpin>(io: &mut S, req: Request<'_>) -> Result<()> {
    let id = req.id;
    // A lost acknowledgement may hide an executed request. Never replay.
    write_json(
        io,
        &Start {
            kind: "start",
            request: req,
        },
    )
    .await
    .map_err(|_| Error::OutcomeUnknown)?;
    let ack: Control<serde::de::IgnoredAny> =
        read_json(io).await.map_err(|_| Error::OutcomeUnknown)?;
    if ack.id != id || ack.result.is_some() {
        return Err(Error::OutcomeUnknown);
    }
    match (ack.kind.as_str(), ack.code.as_str()) {
        ("accepted", "") => Ok(()),
        ("error", "invalid_clientd_request") => Err(Error::Unsupported),
        ("error", "stale_epoch") => Err(Error::Stale),
        ("error", "busy") => Err(Error::Busy),
        ("error", "physical_cooldown") => Err(Error::PhysicalCooldown),
        ("error", "denied") => Err(Error::Untrusted),
        _ => Err(Error::OutcomeUnknown),
    }
}

async fn open(
    id: &str,
    desktop: Option<(&Target, Intent, &tokio::sync::watch::Receiver<bool>)>,
) -> Result<(platform::Socket, Binding)> {
    let (mut socket, binding) = timeout(HANDSHAKE, async {
        let profile = tokio::task::spawn_blocking(profile::Profile::current)
            .await
            .map_err(|_| Error::Offline)??;
        if desktop.is_some_and(|(target, _, _)| target.binding.scope != profile.scope) {
            return Err(Error::Stale);
        }
        let endpoint = platform::Endpoint::locate(&profile)?;
        let mut socket = endpoint.connect().await?;
        authenticate(
            &mut socket,
            profile.scope.clone(),
            profile::environment(),
            || endpoint.secret(),
        )
        .await?;
        let scope = profile.scope.clone();
        let epoch = tokio::task::spawn_blocking(move || profile.epoch())
            .await
            .map_err(|_| Error::Offline)??;
        Ok::<_, Error>((socket, Binding { scope, epoch }))
    })
    .await
    .map_err(|_| Error::Offline)??;
    let (op, target, args, budget) = match desktop {
        None => ("ping", None, None, HANDSHAKE),
        Some((target, _, _)) if target.binding != binding => return Err(Error::Stale),
        // No business operation has been submitted yet. A hidden window
        // or cancelled viewer must not trigger a late approval prompt.
        Some((_, _, stopping)) if *stopping.borrow() => return Err(Error::Closed),
        Some((target, intent, _)) if valid_target(&target.device.id) => (
            "remote-desktop",
            Some(target.device.id.as_str()),
            Some(Arguments { intent }),
            SESSION,
        ),
        _ => return Err(Error::Invalid),
    };
    timeout(
        HANDSHAKE,
        submit(
            &mut socket,
            Request {
                id,
                op,
                target,
                args,
                config_epoch: binding.epoch,
                budget_ms: budget.as_millis() as u32,
            },
        ),
    )
    .await
    .map_err(|_| Error::OutcomeUnknown)??;
    Ok((socket, binding))
}

pub async fn snapshot() -> Result<Gallery> {
    let id = request_id()?;
    let (mut socket, binding) = open(&id, None).await?;
    let result: Control<Ping> = timeout(HANDSHAKE, read_json(&mut socket))
        .await
        .map_err(|_| Error::Closed)??;
    if result.id != id || result.kind != "result" || !result.code.is_empty() {
        return Err(Error::Invalid);
    }
    let ping = result.result.ok_or(Error::Invalid)?;
    if !ping.ok {
        return Err(Error::Offline);
    }
    checked_gallery(ping.gallery, binding)
}

fn checked_gallery(value: Option<Gallery>, binding: Binding) -> Result<Gallery> {
    let mut gallery = match value {
        None => Gallery::default(),
        Some(mut g) => {
            // A daemon with no gallery is usable for status, but a device
            // list must attest to the authenticated scope and local pin set.
            if g.scope.take().as_deref() != Some(binding.scope.as_str())
                || g.config_epoch.take() != Some(binding.epoch)
            {
                return Err(Error::Stale);
            }
            g.available = true;
            g.validate()?
        }
    };
    gallery.binding = binding;
    Ok(gallery)
}

#[cfg(test)]
mod tests;

#[cfg(all(test, unix))]
mod acceptance;
