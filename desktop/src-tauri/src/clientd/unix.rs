use super::{profile::Profile, Error, Result};
use std::{
    fs::{self, Metadata, OpenOptions},
    io::{ErrorKind, Read},
    os::unix::fs::{FileTypeExt, MetadataExt, OpenOptionsExt},
    path::{Component, Path, PathBuf},
};
use zeroize::Zeroizing;

pub(super) type Socket = tokio::net::UnixStream;

fn uid() -> Result<u32> {
    // These calls take no arguments or pointers.
    unsafe {
        let uid = libc::geteuid();
        if uid == 0
            || uid != libc::getuid()
            || libc::getgid() == 0
            || libc::getgid() != libc::getegid()
        {
            return Err(Error::Untrusted);
        }
        #[cfg(target_os = "macos")]
        if libc::issetugid() != 0 {
            return Err(Error::Untrusted);
        }
        Ok(uid)
    }
}

fn info(path: &Path) -> Result<Metadata> {
    fs::symlink_metadata(path).map_err(|e| {
        if e.kind() == ErrorKind::NotFound {
            Error::Offline
        } else {
            Error::Untrusted
        }
    })
}

pub(super) fn safe_dir(path: &Path) -> Result<PathBuf> {
    if !path.is_absolute() || path.components().any(|part| part == Component::ParentDir) {
        return Err(Error::Untrusted);
    }
    let uid = uid()?;
    #[cfg(target_os = "macos")]
    let dir = if path.starts_with("/tmp") || path.starts_with("/var") {
        Path::new("/private").join(path.strip_prefix("/").unwrap())
    } else {
        path.to_path_buf()
    };
    #[cfg(not(target_os = "macos"))]
    let dir = path.to_path_buf();
    for part in dir.ancestors() {
        let m = info(part)?;
        if !m.is_dir()
            || (m.uid() != 0 && m.uid() != uid)
            || (m.mode() & 0o022 != 0 && m.mode() & 0o1000 == 0)
        {
            return Err(Error::Untrusted);
        }
    }
    Ok(dir)
}

pub(super) fn read(path: &Path, limit: u64, secret: bool) -> Result<Option<Zeroizing<Vec<u8>>>> {
    let before = match info(path) {
        Err(Error::Offline) => return Ok(None),
        v => v?,
    };
    if !before.is_file()
        || before.nlink() != 1
        || before.uid() != uid()?
        || before.len() > limit
        || secret && before.mode() & 0o7777 != 0o600
    {
        return Err(Error::Untrusted);
    }
    let file = OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)
        .map_err(|_| Error::Untrusted)?;
    let m = file.metadata()?;
    if (m.dev(), m.ino(), m.uid(), m.mode(), m.nlink())
        != (before.dev(), before.ino(), before.uid(), before.mode(), 1)
    {
        return Err(Error::Untrusted);
    }
    let mut bytes = Zeroizing::new(Vec::with_capacity(before.len() as usize));
    file.take(limit + 1).read_to_end(&mut bytes)?;
    if bytes.len() as u64 != before.len() {
        return Err(Error::Stale);
    }
    Ok(Some(bytes))
}

pub(super) struct Endpoint {
    dir: PathBuf,
}

impl Endpoint {
    #[cfg(test)]
    pub(super) fn test_dir(&self) -> &Path {
        &self.dir
    }
    pub(super) fn locate(profile: &Profile) -> Result<Self> {
        let base = if cfg!(target_os = "macos") {
            "/private/tmp"
        } else {
            "/tmp"
        };
        let dir = Path::new(base).join(format!("wanctl-{}-{}", uid()?, &profile.scope[..32]));
        Ok(Self { dir })
    }

    fn verify(&self) -> Result<()> {
        let m = info(&self.dir)?;
        if !m.is_dir() || m.uid() != uid()? || m.mode() & 0o7777 != 0o700 {
            return Err(Error::Untrusted);
        }
        Ok(())
    }

    pub(super) async fn connect(&self) -> Result<Socket> {
        self.verify()?;
        let path = self.dir.join("client.sock");
        let m = info(&path)?;
        if !m.file_type().is_socket()
            || m.uid() != uid()?
            || m.nlink() != 1
            || m.mode() & 0o7777 != 0o600
        {
            return Err(Error::Untrusted);
        }
        let socket = Socket::connect(&path).await.map_err(|_| Error::Offline)?;
        if socket.peer_cred()?.uid() != uid()? {
            return Err(Error::Untrusted);
        }
        Ok(socket)
    }

    pub(super) fn secret(&self) -> Result<Zeroizing<Vec<u8>>> {
        self.verify()?;
        read(&self.dir.join("secret"), 32, true)?.ok_or(Error::Untrusted)
    }
}
