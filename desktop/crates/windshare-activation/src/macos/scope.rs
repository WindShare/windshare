use crate::{
    ActivationToken, ForegroundPresentation,
    transport::{AcceptOutcome, Transport},
    unix::{
        scope::{
            InstanceOwner, current_euid, ensure_private_directory, ensure_socket_path_fits,
            try_lock_exclusive, verify_private_dir,
        },
        socket::{Connection, Listener},
    },
};
use std::{
    os::unix::process::CommandExt,
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    time::Instant,
};

// macOS `sockaddr_un.sun_path` holds 104 bytes including the NUL terminator.
const MAX_UNIX_SOCKET_PATH_BYTES: usize = 103;
const FALLBACK_TMP_ROOT: &str = "/private/tmp";

#[derive(Clone, Debug)]
pub struct Scope {
    pub directory: PathBuf,
    pub namespace: String,
    pub socket: PathBuf,
    lock: PathBuf,
}

impl Scope {
    /// Resolves the `(uid, channel)` single-instance scope for the active macOS user session.
    ///
    /// Prefers `$TMPDIR/windshare` (macOS's per-user private temporary directory under
    /// `/var/folders/.../T`) when owned by the current user and short enough for Darwin's
    /// 104-byte `sun_path`, falling back to a `0700` per-user directory under `/tmp`.
    ///
    /// # Errors
    /// Fails when a private user-owned runtime directory cannot be created or verified.
    pub fn current() -> anyhow::Result<Self> {
        let channel = crate::InstallChannel::current();
        Self::resolve(channel, std::env::temp_dir())
    }

    pub(super) fn resolve(
        channel: crate::InstallChannel,
        preferred_temp_dir: PathBuf,
    ) -> anyhow::Result<Self> {
        let namespace = channel.as_str();
        let uid = current_euid();
        if preferred_temp_dir.is_absolute() && verify_private_dir(&preferred_temp_dir, uid).is_ok()
        {
            let candidate = preferred_temp_dir.join("windshare");
            if ensure_socket_path_fits(
                &candidate.join(format!("{namespace}.sock")),
                MAX_UNIX_SOCKET_PATH_BYTES,
            )
            .is_ok()
            {
                return Self::in_dir(candidate, namespace);
            }
        }
        let fallback = Path::new(FALLBACK_TMP_ROOT).join(format!("windshare-runtime-{uid}"));
        Self::in_dir(fallback, namespace)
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

    /// Attempts a non-blocking exclusive instance lock for this user and installation channel.
    /// # Errors
    /// Returns filesystem or OS locking failures other than contention.
    pub fn elect(&self) -> anyhow::Result<Option<InstanceOwner>> {
        try_lock_exclusive(&self.lock)
    }
}

impl Transport for Scope {
    type Owner = InstanceOwner;
    type Listener = Listener;
    type Conn = Connection;
    type Process = Child;

    fn endpoint_label(&self) -> String {
        self.socket.display().to_string()
    }

    fn elect(&self) -> anyhow::Result<Option<Self::Owner>> {
        Self::elect(self)
    }

    fn bind_owner(&self) -> anyhow::Result<Self::Listener> {
        Listener::bind(&self.socket)
    }

    fn accept(
        &self,
        listener: &mut Self::Listener,
        deadline: Instant,
    ) -> AcceptOutcome<Self::Conn> {
        listener.accept_outcome(deadline)
    }

    fn connect_owner(&self, _allow_foreground: bool) -> anyhow::Result<Self::Conn> {
        Ok(Connection::connect(&self.socket)?)
    }

    fn spawn_owner(
        &self,
        executable: &Path,
        _activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process> {
        let mut command = Command::new(executable);
        command
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null());
        // SAFETY: `setsid` is async-signal-safe per POSIX and detaches the launched
        // owner from the invoking CLI or launcher process group/session.
        unsafe {
            command.pre_exec(|| {
                let _ = libc::setsid();
                Ok(())
            });
        }
        Ok(command.spawn()?)
    }

    fn foreground_after_spawn(&self) -> ForegroundPresentation {
        ForegroundPresentation::Focus
    }
}
