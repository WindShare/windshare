use crate::unix::scope::{
    InstanceOwner, current_euid, ensure_private_directory, ensure_socket_path_fits,
    try_lock_exclusive, verify_private_dir,
};
use std::{ffi::OsStr, path::PathBuf};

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
            std::env::var_os(super::WAYLAND_DISPLAY_ENV).as_deref(),
            std::env::var_os(super::X11_DISPLAY_ENV).as_deref(),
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
        ensure_socket_path_fits(&socket, MAX_UNIX_SOCKET_PATH_BYTES)?;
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
        ensure_socket_path_fits(&path, MAX_UNIX_SOCKET_PATH_BYTES)?;
        Ok(path)
    }

    /// Attempts a non-blocking exclusive instance lock for this user and installation channel.
    /// # Errors
    /// Returns filesystem or OS locking failures other than contention.
    pub fn elect(&self) -> anyhow::Result<Option<InstanceOwner>> {
        try_lock_exclusive(&self.lock)
    }
}

fn ensure_graphical_session(
    channel: crate::InstallChannel,
    wayland_display: Option<&OsStr>,
    x11_display: Option<&OsStr>,
) -> anyhow::Result<()> {
    if super::has_graphical_session_env(wayland_display, x11_display) {
        return Ok(());
    }
    tracing::warn!(
        event = "activation.graphical_session_missing",
        channel = %channel
    );
    Err(anyhow::Error::msg(NO_GRAPHICAL_SESSION_MESSAGE))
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
