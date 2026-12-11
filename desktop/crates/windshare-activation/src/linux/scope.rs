use anyhow::{Context as _, ensure};
use std::{
    ffi::OsStr,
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
const NO_GRAPHICAL_SESSION_MESSAGE: &str = "WindShare desktop requires a graphical session (WAYLAND_DISPLAY or DISPLAY is not set). Use the wind CLI for terminal sharing.";

#[derive(Clone, Debug)]
pub struct Scope {
    pub directory: PathBuf,
    pub namespace: String,
    pub socket: PathBuf,
    lock: PathBuf,
}

impl Scope {
    /// Resolves the `(uid, channel)` single-instance scope for the active Linux
    /// graphical session.
    ///
    /// Single-instance ownership is scoped by `(uid, channel)` rather than
    /// `WAYLAND_DISPLAY`, `DISPLAY`, or `XDG_SESSION_ID`:
    /// - A Wayland desktop exposes both Wayland and `XWayland` (`tmux`, forced-X11
    ///   wrappers, and X11 apps may only carry `DISPLAY`), so keying on display
    ///   protocol splits one screen into two competing instances.
    /// - `systemd --user` / D-Bus-activated file managers (such as Nautilus)
    ///   often omit `XDG_SESSION_ID`, which would split them from terminals.
    /// - User configuration, relay settings, and account state are already
    ///   per-user under `$XDG_CONFIG_HOME/windshare`.
    ///
    /// Requiring at least one graphical display variable prevents headless SSH
    /// or cron invocations from silently routing activations to an unseen
    /// physical desktop.
    ///
    /// # Errors
    /// Fails when no graphical session is present or a private user-owned
    /// runtime directory cannot be created or verified.
    pub fn current() -> anyhow::Result<Self> {
        Self::resolve(
            crate::InstallChannel::current(),
            std::env::var_os("WAYLAND_DISPLAY").as_deref(),
            std::env::var_os("DISPLAY").as_deref(),
            resolve_runtime_dir,
        )
    }

    pub(super) fn resolve(
        channel: crate::InstallChannel,
        wayland_display: Option<&OsStr>,
        x11_display: Option<&OsStr>,
        runtime_dir: impl FnOnce() -> anyhow::Result<PathBuf>,
    ) -> anyhow::Result<Self> {
        ensure_graphical_session(channel, wayland_display, x11_display)?;
        Self::in_dir(runtime_dir()?, channel.as_str())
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

    /// Attempts a non-blocking exclusive instance lock for this user and installation channel.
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

fn ensure_graphical_session(
    channel: crate::InstallChannel,
    wayland_display: Option<&OsStr>,
    x11_display: Option<&OsStr>,
) -> anyhow::Result<()> {
    if has_non_blank_display(wayland_display) || has_non_blank_display(x11_display) {
        return Ok(());
    }
    tracing::warn!(
        event = "activation.graphical_session_missing",
        channel = %channel
    );
    Err(anyhow::Error::msg(NO_GRAPHICAL_SESSION_MESSAGE))
}

fn has_non_blank_display(value: Option<&OsStr>) -> bool {
    value.is_some_and(|raw| {
        raw.to_str()
            .map_or(!raw.is_empty(), |text| !text.trim().is_empty())
    })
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
