use super::{platform, Error, Result};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    env,
    ffi::OsString,
    path::{Path, PathBuf},
};

fn nonempty(key: &str) -> Option<OsString> {
    env::var_os(key).filter(|s| !s.is_empty())
}

fn base_dir() -> Result<PathBuf> {
    if let Some(p) = nonempty("WANCTL_CONFIG_DIR") {
        return Ok(p.into());
    }
    #[cfg(target_os = "macos")]
    let dir =
        PathBuf::from(nonempty("HOME").ok_or(Error::Offline)?).join("Library/Application Support");
    #[cfg(target_os = "linux")]
    let dir = nonempty("XDG_CONFIG_HOME")
        .map(PathBuf::from)
        .or_else(|| nonempty("HOME").map(|h| PathBuf::from(h).join(".config")))
        .ok_or(Error::Offline)?;
    #[cfg(windows)]
    let dir = PathBuf::from(nonempty("APPDATA").ok_or(Error::Offline)?);
    Ok(dir.join("wanctl"))
}

pub(super) fn environment() -> [u8; 32] {
    let mut hash = Sha256::new();
    for name in [
        "WANCTL_RELAY",
        "WANCTL_RELAY_NODE",
        "WANCTL_TRANSPORT",
        "WANCTL_LABEL",
        "WANCTL_LAN_DIRECT",
        "WANCTL_HTTP3",
        "WANCTL_TELEMETRY",
        "SSL_CERT_FILE",
        "SSL_CERT_DIR",
        "REQUEST_METHOD",
        "WANCTL_PROXY",
        "HTTP_PROXY",
        "HTTPS_PROXY",
        "NO_PROXY",
        "http_proxy",
        "https_proxy",
        "no_proxy",
    ] {
        hash.update(env::var_os(name).unwrap_or_default().as_encoded_bytes());
        hash.update([0]);
    }
    hash.finalize().into()
}

#[derive(Serialize, Deserialize, PartialEq, Eq, PartialOrd, Ord)]
struct Pin {
    name: String,
    fingerprint: String,
}

// Go encoding/json escapes these characters. LastSeen and original map
// order do not participate in clientd's credential generation.
fn normalized_pins(bytes: &[u8]) -> Result<Vec<u8>> {
    let mut pins: Option<Vec<Pin>> = serde_json::from_slice(bytes).map_err(|_| Error::Untrusted)?;
    if let Some(ref mut pins) = pins {
        pins.sort()
    }
    Ok(serde_json::to_string(&pins)
        .map_err(|_| Error::Invalid)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
        .into_bytes())
}

pub(super) struct Profile {
    pub(super) scope: String,
    pub(super) dir: PathBuf,
}

impl Profile {
    pub(super) fn current() -> Result<Self> {
        if nonempty("WANCTL_TOKEN").is_some() {
            return Err(Error::Untrusted);
        }
        let base = platform::safe_dir(&base_dir()?)?;
        let name = match nonempty("WANCTL_PROFILE") {
            Some(n) => n.into_string().map_err(|_| Error::Invalid)?,
            None => match platform::read(&base.join("active-profile"), 128, false)? {
                None => String::from("default"),
                Some(bytes) => match std::str::from_utf8(&bytes)
                    .map_err(|_| Error::Invalid)?
                    .trim()
                {
                    "" => String::from("default"),
                    name => name.to_owned(),
                },
            },
        };
        Self::resolve(&base, &name)
    }

    pub(super) fn resolve(base: &Path, name: &str) -> Result<Self> {
        if name.is_empty()
            || name.len() > 32
            || !name.bytes().enumerate().all(|(i, c)| {
                c.is_ascii_lowercase() || c.is_ascii_digit() || i > 0 && matches!(c, b'_' | b'-')
            })
        {
            return Err(Error::Invalid);
        }
        let dir = if name == "default" {
            base.to_path_buf()
        } else {
            base.join("profiles").join(name)
        };
        let dir = platform::safe_dir(&dir)?;
        let mut hash = Sha256::new();
        hash.update(dir.as_os_str().as_encoded_bytes());
        hash.update([0]);
        hash.update(name.as_bytes());
        Ok(Self {
            dir,
            scope: format!("{:x}", hash.finalize()),
        })
    }

    pub(super) fn epoch(&self) -> Result<u64> {
        let mut hash = Sha256::new();
        platform::safe_dir(&self.dir)?;
        for name in [
            "token",
            "cert.pem",
            "key.pem",
            "known_servers.json",
            "relay",
            "relay-node",
            "transport",
            "label",
            "lan-direct",
            "proxy",
        ] {
            let Some(bytes) = platform::read(&self.dir.join(name), 4 << 20, false)? else {
                hash.update([0]);
                continue;
            };
            hash.update([1]);
            if name == "known_servers.json" {
                hash.update(Sha256::digest(normalized_pins(&bytes)?));
            } else {
                hash.update(Sha256::digest(bytes.as_slice()));
            }
        }
        let digest = hash.finalize();
        Ok(u64::from_be_bytes(digest[..8].try_into().unwrap()))
    }
}
