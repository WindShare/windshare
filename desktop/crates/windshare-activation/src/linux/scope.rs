use anyhow::{Context as _, ensure};
use std::{
    fs::{self, DirBuilder, File, OpenOptions},
    io,
    os::unix::{
        fs::{DirBuilderExt, MetadataExt, OpenOptionsExt, PermissionsExt},
        io::AsRawFd,
    },
    path::{Path, PathBuf},
};

const DIR_MODE: u32 = 0o700;
const LOCK_MODE: u32 = 0o600;
const GROUP_AND_OTHER_MASK: u32 = 0o077;
// Linux `sockaddr_un.sun_path` holds 108 bytes including the NUL terminator.
const MAX_UNIX_SOCKET_PATH_BYTES: usize = 107;
const FNV_OFFSET_BASIS: u32 = 0x811c_9dc5;
const FNV_PRIME: u32 = 0x0100_0193;

#[derive(Clone, Debug)]
pub struct Scope {
    pub directory: PathBuf,
    pub namespace: String,
    pub socket: PathBuf,
    lock: PathBuf,
}

impl Scope {
    /// # Errors
    /// Fails if a private user-owned runtime directory cannot be created or verified.
    pub fn current() -> anyhow::Result<Self> {
        Self::for_channel(crate::InstallChannel::current())
    }

    pub(super) fn for_channel(channel: crate::InstallChannel) -> anyhow::Result<Self> {
        Self::for_channel_and_display(
            channel,
            std::env::var("WAYLAND_DISPLAY").ok().as_deref(),
            std::env::var("DISPLAY").ok().as_deref(),
        )
    }

    pub(super) fn for_channel_and_display(
        channel: crate::InstallChannel,
        wayland_display: Option<&str>,
        x11_display: Option<&str>,
    ) -> anyhow::Result<Self> {
        let namespace = channel_namespace(channel, wayland_display, x11_display);
        Self::named(&namespace)
    }

    pub(super) fn named(namespace: &str) -> anyhow::Result<Self> {
        let directory = resolve_runtime_dir()?;
        Self::in_dir(directory, namespace)
    }

    pub(super) fn in_dir(directory: PathBuf, namespace: &str) -> anyhow::Result<Self> {
        ensure_private_directory(&directory)?;
        let socket = directory.join(format!("{namespace}.sock"));
        ensure_socket_path_fits(&socket)?;
        let lock = directory.join(format!("{namespace}.lock"));
        Ok(Self {
            directory,
            namespace: namespace.to_owned(),
            socket,
            lock,
        })
    }

    pub(super) fn dispatch_socket(&self, endpoint: &str) -> anyhow::Result<PathBuf> {
        let endpoint = uuid::Uuid::parse_str(endpoint)?;
        // Compact hex keeps dispatch paths comfortably within Linux's 108-byte `sun_path`.
        let path = self
            .directory
            .join(format!("{}.d.{}.sock", self.namespace, endpoint.simple()));
        ensure_socket_path_fits(&path)?;
        Ok(path)
    }

    /// Attempts a non-blocking exclusive instance lock for this channel and graphical session.
    /// # Errors
    /// Returns filesystem or OS locking failures other than contention.
    pub fn elect(&self) -> anyhow::Result<Option<InstanceOwner>> {
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(false)
            .mode(LOCK_MODE)
            .open(&self.lock)
            .with_context(|| format!("open instance lock {}", self.lock.display()))?;
        // SAFETY: `file` owns a live descriptor; `LOCK_EX | LOCK_NB` never blocks.
        let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
        if rc == 0 {
            return Ok(Some(InstanceOwner { _lock: file }));
        }
        let error = io::Error::last_os_error();
        if error.kind() == io::ErrorKind::WouldBlock {
            return Ok(None);
        }
        Err(error).with_context(|| format!("lock instance file {}", self.lock.display()))
    }
}

/// Holds the open `flock` descriptor for the lifetime of the primary application.
///
/// The lock file is deliberately never unlinked while owned: unlinking an `flock`ed
/// inode allows a contending process to create and lock a separate inode.
pub struct InstanceOwner {
    _lock: File,
}

/// Scopes single-instance ownership to the active graphical display in addition to
/// `(uid, channel)` so SSH-forwarded X11, VNC, or XRDP sessions never silently route
/// activations to an invisible local desktop session.
pub(super) fn channel_namespace(
    channel: crate::InstallChannel,
    wayland_display: Option<&str>,
    x11_display: Option<&str>,
) -> String {
    let base = channel.as_str();
    let Some(session_key) = display_session_key(wayland_display, x11_display) else {
        return base.to_owned();
    };
    format!("{base}-{:08x}", fnv1a_32(session_key.as_bytes()))
}

fn display_session_key(wayland_display: Option<&str>, x11_display: Option<&str>) -> Option<String> {
    if let Some(wayland) = wayland_display.map(str::trim).filter(|v| !v.is_empty()) {
        return Some(format!("wayland:{wayland}"));
    }
    let x11 = x11_display.map(str::trim).filter(|v| !v.is_empty())?;
    Some(format!("x11:{}", normalize_x11_display(x11)))
}

fn normalize_x11_display(display: &str) -> &str {
    // Strip optional `.screen` suffix (`:0.0` -> `:0`, `localhost:10.0` -> `localhost:10`)
    // so processes targeting different screens on the same X server share one owner.
    if let Some(colon) = display.rfind(':')
        && let Some(dot) = display[colon..].find('.')
    {
        return &display[..colon + dot];
    }
    display
}

fn fnv1a_32(bytes: &[u8]) -> u32 {
    let mut hash = FNV_OFFSET_BASIS;
    for &byte in bytes {
        hash ^= u32::from(byte);
        hash = hash.wrapping_mul(FNV_PRIME);
    }
    hash
}

pub(super) fn current_euid() -> u32 {
    // SAFETY: `geteuid` has no arguments and cannot fail.
    unsafe { libc::geteuid() }
}

fn resolve_runtime_dir() -> anyhow::Result<PathBuf> {
    let uid = current_euid();
    if let Some(xdg) = std::env::var_os("XDG_RUNTIME_DIR")
        && !xdg.is_empty()
    {
        let base = PathBuf::from(xdg);
        if base.is_absolute() && verify_private_dir(&base, uid).is_ok() {
            let dir = base.join("windshare");
            ensure_private_directory(&dir)?;
            return Ok(dir);
        }
    }
    let fallback = std::env::temp_dir().join(format!("windshare-runtime-{uid}"));
    ensure_private_directory(&fallback)?;
    Ok(fallback)
}

fn ensure_private_directory(path: &Path) -> anyhow::Result<()> {
    let uid = current_euid();
    match DirBuilder::new().mode(DIR_MODE).create(path) {
        Ok(()) => {}
        Err(error) if error.kind() == io::ErrorKind::AlreadyExists => {
            let metadata = fs::symlink_metadata(path)
                .with_context(|| format!("inspect runtime directory {}", path.display()))?;
            ensure!(
                !metadata.file_type().is_symlink() && metadata.is_dir(),
                "runtime path {} is not a real directory",
                path.display()
            );
            ensure!(
                metadata.uid() == uid,
                "runtime directory {} is not owned by current user",
                path.display()
            );
            if metadata.mode() & GROUP_AND_OTHER_MASK != 0 {
                fs::set_permissions(path, fs::Permissions::from_mode(DIR_MODE))
                    .with_context(|| format!("restrict runtime directory {}", path.display()))?;
            }
        }
        Err(error) => {
            DirBuilder::new()
                .recursive(true)
                .mode(DIR_MODE)
                .create(path)
                .with_context(|| {
                    format!("create runtime directory {} ({error})", path.display())
                })?;
        }
    }
    verify_private_dir(path, uid)
}

fn verify_private_dir(path: &Path, expected_uid: u32) -> anyhow::Result<()> {
    let metadata = fs::symlink_metadata(path)
        .with_context(|| format!("inspect runtime directory {}", path.display()))?;
    ensure!(
        !metadata.file_type().is_symlink() && metadata.is_dir(),
        "runtime path {} is not a real directory",
        path.display()
    );
    ensure!(
        metadata.uid() == expected_uid,
        "runtime directory {} is not owned by current user",
        path.display()
    );
    ensure!(
        metadata.mode() & GROUP_AND_OTHER_MASK == 0,
        "runtime directory {} must not be accessible to other users",
        path.display()
    );
    Ok(())
}

fn ensure_socket_path_fits(path: &Path) -> anyhow::Result<()> {
    use std::os::unix::ffi::OsStrExt;
    ensure!(
        path.as_os_str().as_bytes().len() <= MAX_UNIX_SOCKET_PATH_BYTES,
        "local activation socket path exceeds Linux sun_path limit: {}",
        path.display()
    );
    Ok(())
}
