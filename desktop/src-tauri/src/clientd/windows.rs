//! Local-only, per-login named pipe. The matching clientd must explicitly
//! trust the packaged desktop image too. No PATH search or TCP fallback.
use super::{profile::Profile, Error, Result};
use std::{
    env,
    ffi::OsString,
    fs::{self, File, OpenOptions},
    io::{ErrorKind, Read},
    mem::{offset_of, size_of},
    os::windows::{
        ffi::OsStringExt,
        fs::{MetadataExt, OpenOptionsExt},
        io::{AsRawHandle, FromRawHandle, IntoRawHandle, OwnedHandle},
    },
    path::{Component, Path, PathBuf},
    ptr::{addr_of, null, null_mut},
};
use windows_sys::Win32::{
    Foundation::{LocalFree, HANDLE, INVALID_HANDLE_VALUE},
    Security::{
        Authorization::{ConvertSidToStringSidW, GetSecurityInfo, SE_FILE_OBJECT},
        *,
    },
    Storage::FileSystem::*,
    System::{Pipes::GetNamedPipeServerProcessId, Threading::*},
};
use zeroize::Zeroizing;

pub(super) type Socket = tokio::net::windows::named_pipe::NamedPipeClient;

#[derive(PartialEq, Eq)]
struct Login {
    user: String,
    logon: String,
    session: u32,
}

fn own(raw: HANDLE) -> Result<OwnedHandle> {
    if raw.is_null() || raw == INVALID_HANDLE_VALUE {
        return Err(Error::Untrusted);
    }
    // Called only on new, non-pseudo handles returned by the kernel.
    Ok(unsafe { OwnedHandle::from_raw_handle(raw) })
}

// All SIDs here are owned by a live kernel token buffer or descriptor.
unsafe fn sid_string(sid: PSID) -> Result<String> {
    let mut text = null_mut();
    if sid.is_null() || IsValidSid(sid) == 0 || ConvertSidToStringSidW(sid, &mut text) == 0 {
        return Err(Error::Untrusted);
    }
    let mut len = 0;
    while *text.add(len) != 0 {
        len += 1;
    }
    let s = String::from_utf16(std::slice::from_raw_parts(text, len));
    LocalFree(text.cast());
    s.map_err(|_| Error::Untrusted)
}

// Windows writes trailing, pointer-aligned SID data after these structures.
// Keep the complete allocation alive until all embedded pointers are consumed.
fn token_data(token: HANDLE, class: TOKEN_INFORMATION_CLASS, min: usize) -> Result<Vec<usize>> {
    let mut len = 0;
    unsafe {
        GetTokenInformation(token, class, null_mut(), 0, &mut len);
    }
    if (len as usize) < min || len > 65536 {
        return Err(Error::Untrusted);
    }
    let mut words = vec![0usize; (len as usize).div_ceil(size_of::<usize>())];
    let mut written = 0;
    if unsafe { GetTokenInformation(token, class, words.as_mut_ptr().cast(), len, &mut written) }
        == 0
        || written != len
    {
        return Err(Error::Untrusted);
    }
    Ok(words)
}

fn login(process: HANDLE) -> Result<Login> {
    let mut raw = null_mut();
    if unsafe { OpenProcessToken(process, TOKEN_QUERY, &mut raw) } == 0 {
        return Err(Error::Untrusted);
    }
    let token = own(raw)?;
    let data = |class, size| token_data(token.as_raw_handle(), class, size);
    let value = |class| data(class, 4).map(|words| words[0] as u32);
    let session = value(TokenSessionId)?;
    if session == 0
        || session == u32::MAX
        || value(TokenElevation)? != 0
        || value(TokenUIAccess)? != 0
    {
        return Err(Error::Untrusted);
    }
    let integrity = data(TokenIntegrityLevel, size_of::<TOKEN_MANDATORY_LABEL>())?;
    let user = data(TokenUser, size_of::<TOKEN_USER>())?;
    let groups = data(TokenGroups, size_of::<TOKEN_GROUPS>())?;
    // Each array is aligned and sized by token_data above.
    unsafe {
        let level = (*integrity.as_ptr().cast::<TOKEN_MANDATORY_LABEL>())
            .Label
            .Sid;
        if level.is_null() || IsWellKnownSid(level, WinMediumLabelSid) == 0 {
            return Err(Error::Untrusted);
        }
        let sid = (*user.as_ptr().cast::<TOKEN_USER>()).User.Sid;
        if sid.is_null()
            || [WinLocalSystemSid, WinLocalServiceSid, WinNetworkServiceSid]
                .iter()
                .any(|kind| IsWellKnownSid(sid, *kind) != 0)
        {
            return Err(Error::Untrusted);
        }
        let g = &*groups.as_ptr().cast::<TOKEN_GROUPS>();
        let n = g.GroupCount as usize;
        if n > (groups.len() * size_of::<usize>() - offset_of!(TOKEN_GROUPS, Groups))
            / size_of::<SID_AND_ATTRIBUTES>()
        {
            return Err(Error::Untrusted);
        }
        let mut logon = None;
        for group in std::slice::from_raw_parts(g.Groups.as_ptr(), n) {
            if group.Sid.is_null() || IsWellKnownSid(group.Sid, WinServiceSid) != 0 {
                return Err(Error::Untrusted);
            }
            if group.Attributes & 0xc0000000 == 0xc0000000 {
                logon = Some(sid_string(group.Sid)?)
            }
        }
        Ok(Login {
            user: sid_string(sid)?,
            logon: logon.ok_or(Error::Untrusted)?,
            session,
        })
    }
}

pub(super) fn safe_dir(path: &Path) -> Result<PathBuf> {
    if !path.is_absolute()
        || path.as_os_str().as_encoded_bytes().starts_with(b"\\\\")
        || path.components().any(|p| p == Component::ParentDir)
    {
        return Err(Error::Untrusted);
    }
    for ancestor in path.ancestors() {
        let m = fs::symlink_metadata(ancestor).map_err(|_| Error::Offline)?;
        if !m.is_dir() || m.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0 {
            return Err(Error::Untrusted);
        }
    }
    Ok(path.to_path_buf())
}

fn file_info(f: &File) -> Result<BY_HANDLE_FILE_INFORMATION> {
    let mut info = BY_HANDLE_FILE_INFORMATION::default();
    if unsafe { GetFileInformationByHandle(f.as_raw_handle(), &mut info) } == 0
        || info.dwFileAttributes & FILE_ATTRIBUTE_REPARSE_POINT != 0
    {
        return Err(Error::Untrusted);
    }
    Ok(info)
}

fn verify_owner(f: &File, user: &str) -> Result<()> {
    let (mut descriptor, mut owner, mut acl) = (null_mut(), null_mut(), null_mut());
    // GetSecurityInfo returns pointers into the same LocalFree allocation.
    unsafe {
        if GetSecurityInfo(
            f.as_raw_handle(),
            SE_FILE_OBJECT,
            OWNER_SECURITY_INFORMATION | DACL_SECURITY_INFORMATION,
            &mut owner,
            null_mut(),
            &mut acl,
            null_mut(),
            &mut descriptor,
        ) != 0
        {
            return Err(Error::Untrusted);
        }
        let mut ace = null_mut();
        let valid = !acl.is_null()
            && (*acl).AceCount == 1
            && GetAce(acl, 0, &mut ace) != 0
            && !ace.is_null()
            && (*ace.cast::<ACE_HEADER>()).AceType == 0
            && sid_string(owner).as_deref() == Ok(user)
            && sid_string(
                addr_of!((*ace.cast::<ACCESS_ALLOWED_ACE>()).SidStart)
                    .cast_mut()
                    .cast(),
            )
            .as_deref()
                == Ok(user);
        LocalFree(descriptor);
        if !valid {
            return Err(Error::Untrusted);
        }
    }
    Ok(())
}

pub(super) fn read(path: &Path, limit: u64, secret: bool) -> Result<Option<Zeroizing<Vec<u8>>>> {
    let mut options = OpenOptions::new();
    options
        .read(true)
        .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT);
    let f = match options.open(path) {
        Err(e) if e.kind() == ErrorKind::NotFound => return Ok(None),
        result => result.map_err(|_| Error::Untrusted)?,
    };
    let meta = f.metadata()?;
    if !meta.is_file() || meta.len() > limit || file_info(&f)?.nNumberOfLinks != 1 {
        return Err(Error::Untrusted);
    }
    if secret {
        verify_owner(&f, &login(unsafe { GetCurrentProcess() })?.user)?;
    }
    let mut b = Zeroizing::new(Vec::with_capacity(meta.len() as usize));
    f.take(limit + 1).read_to_end(&mut b)?;
    if b.len() as u64 != meta.len() {
        return Err(Error::Stale);
    }
    Ok(Some(b))
}

pub(super) struct Endpoint {
    name: String,
    dir: PathBuf,
    me: Login,
}

impl Endpoint {
    pub(super) fn locate(profile: &Profile) -> Result<Self> {
        let me = login(unsafe { GetCurrentProcess() })?;
        let name = format!("wanctl-client-{}-{}", me.logon, &profile.scope[..32]);
        let dir = profile.dir.join(&name);
        Ok(Self { name, dir, me })
    }

    fn verify_peer(&self, pipe: HANDLE) -> Result<()> {
        let mut pid = 0;
        if unsafe { GetNamedPipeServerProcessId(pipe, &mut pid) } == 0 || pid == 0 {
            return Err(Error::Untrusted);
        }
        let server = own(unsafe { OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, 0, pid) })?;
        if login(server.as_raw_handle())? != self.me {
            return Err(Error::Untrusted);
        }
        let mut path = vec![0u16; 32768];
        let mut n = path.len() as u32;
        if unsafe {
            QueryFullProcessImageNameW(server.as_raw_handle(), 0, path.as_mut_ptr(), &mut n)
        } == 0
        {
            return Err(Error::Untrusted);
        }
        let own = env::current_exe()?;
        let parent = safe_dir(own.parent().ok_or(Error::Untrusted)?)?;
        let expected = parent.join("wanctl.exe");
        let identity = |path: PathBuf| -> Result<_> {
            let info = file_info(
                &OpenOptions::new()
                    .read(true)
                    .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT)
                    .open(path)?,
            )?;
            if info.nNumberOfLinks != 1 {
                return Err(Error::Untrusted);
            }
            Ok((
                info.dwVolumeSerialNumber,
                info.nFileIndexHigh,
                info.nFileIndexLow,
            ))
        };
        let actual = PathBuf::from(OsString::from_wide(&path[..n as usize]));
        let mut again = 0;
        if identity(expected)? != identity(actual)?
            || unsafe { GetNamedPipeServerProcessId(pipe, &mut again) } == 0
            || again != pid
        {
            return Err(Error::Untrusted);
        }
        Ok(())
    }

    pub(super) async fn connect(&self) -> Result<Socket> {
        let address: Vec<_> = format!(r"\\.\pipe\{}", self.name)
            .encode_utf16()
            .chain([0])
            .collect();
        // Never request FILE_CREATE_PIPE_INSTANCE or permit impersonation.
        let pipe = own(unsafe {
            CreateFileW(
                address.as_ptr(),
                FILE_GENERIC_READ | FILE_WRITE_DATA,
                0,
                null(),
                OPEN_EXISTING,
                FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION,
                null_mut(),
            )
        })
        .map_err(|_| Error::Offline)?;
        self.verify_peer(pipe.as_raw_handle())?;
        // Transfer exclusive ownership to Tokio, including on setup failure.
        Ok(unsafe { Socket::from_raw_handle(pipe.into_raw_handle()) }?)
    }

    pub(super) fn secret(&self) -> Result<Zeroizing<Vec<u8>>> {
        safe_dir(&self.dir)?;
        let directory = OpenOptions::new()
            .read(true)
            .custom_flags(FILE_FLAG_BACKUP_SEMANTICS | FILE_FLAG_OPEN_REPARSE_POINT)
            .open(&self.dir)?;
        file_info(&directory)?;
        verify_owner(&directory, &self.me.user)?;
        read(&self.dir.join("secret"), 32, true)?.ok_or(Error::Untrusted)
    }
}
