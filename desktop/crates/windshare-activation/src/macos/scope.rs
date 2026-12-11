use super::bundle::{CLI_LAUNCH_ENV, OwnerLaunchSpec, build_owner_launch_spec};
use crate::{
    ActivationToken, ForegroundPresentation,
    transport::{AcceptOutcome, ExitOutcome, OwnerProcess, Transport},
    unix::{
        scope::{
            InstanceOwner, current_euid, ensure_private_directory, ensure_socket_path_fits,
            try_lock_exclusive, verify_private_dir,
        },
        socket::{Connection, Listener},
    },
};
use anyhow::Context as _;
use std::{
    ffi::OsString,
    os::unix::{ffi::OsStringExt, process::CommandExt},
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    time::Instant,
};

// macOS `sockaddr_un.sun_path` holds 104 bytes including the NUL terminator.
const MAX_UNIX_SOCKET_PATH_BYTES: usize = 103;
const FALLBACK_TMP_ROOT: &str = "/private/tmp";
const OPEN_BINARY: &str = "/usr/bin/open";
const COMPACT_FLAG: &str = "--compact";

#[derive(Clone, Debug)]
pub struct Scope {
    pub directory: PathBuf,
    pub namespace: String,
    pub socket: PathBuf,
    lock: PathBuf,
    compact_launch: bool,
}

impl Scope {
    /// Resolves the `(uid, channel)` single-instance scope for the active macOS user session.
    ///
    /// Queries Darwin's stable per-user temporary directory via `confstr(_CS_DARWIN_USER_TEMP_DIR)`
    /// rather than reading `$TMPDIR` so Launch Services GUI sessions and terminal/IDE shells with
    /// custom or unset `TMPDIR` always converge on the same lock and socket. Falls back to a
    /// `0700` per-user directory under `/private/tmp` when unavailable or too long for `sun_path`.
    ///
    /// # Errors
    /// Fails when a private user-owned runtime directory cannot be created or verified.
    pub fn current() -> anyhow::Result<Self> {
        let channel = crate::InstallChannel::current();
        let temp_dir = darwin_user_temp_dir();
        Self::resolve(channel, temp_dir.as_deref())
    }

    pub(super) fn resolve(
        channel: crate::InstallChannel,
        preferred_temp_dir: Option<&Path>,
    ) -> anyhow::Result<Self> {
        let namespace = channel.as_str();
        let uid = current_euid();
        if let Some(temp_dir) = preferred_temp_dir
            && temp_dir.is_absolute()
            && verify_private_dir(temp_dir, uid).is_ok()
        {
            let candidate = temp_dir.join("windshare");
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
            compact_launch: false,
        })
    }

    /// Configures whether a cold-started owner launched by this scope opens in
    /// compact window dimensions.
    pub const fn with_compact_launch(mut self, compact: bool) -> Self {
        self.compact_launch = compact;
        self
    }

    /// Attempts a non-blocking exclusive instance lock for this user and installation channel.
    /// # Errors
    /// Returns filesystem or OS locking failures other than contention.
    pub fn elect(&self) -> anyhow::Result<Option<InstanceOwner>> {
        try_lock_exclusive(&self.lock)
    }
}

pub(super) fn darwin_user_temp_dir() -> Option<PathBuf> {
    // SAFETY: passing a null buffer with length 0 queries the required byte length
    // including the NUL terminator without writing to memory.
    let required =
        unsafe { libc::confstr(libc::_CS_DARWIN_USER_TEMP_DIR, std::ptr::null_mut(), 0) };
    if required == 0 {
        return None;
    }
    let mut buffer = vec![0_u8; required];
    // SAFETY: `buffer` is valid for writes of `buffer.len()` bytes.
    let written = unsafe {
        libc::confstr(
            libc::_CS_DARWIN_USER_TEMP_DIR,
            buffer.as_mut_ptr().cast::<libc::c_char>(),
            buffer.len(),
        )
    };
    if written == 0 || written > buffer.len() {
        return None;
    }
    buffer.truncate(written);
    if buffer.ends_with(b"\0") {
        buffer.pop();
    }
    while buffer.len() > 1 && buffer.ends_with(b"/") {
        buffer.pop();
    }
    if buffer.is_empty() {
        return None;
    }
    Some(PathBuf::from(OsString::from_vec(buffer)))
}

/// Handle for a macOS owner process spawned during cold start or handoff recovery.
pub enum OwnerHandle {
    /// Directly spawned unbundled executable (`cargo run` or test binary).
    Direct(Child),
    /// Asynchronous macOS Launch Services launcher (`/usr/bin/open`).
    ///
    /// Once `/usr/bin/open` exits `0`, Launch Services owns the `.app` lifecycle;
    /// polling returns `Ok(None)` so delivery keeps waiting for the `.app` socket
    /// instead of mistaking the launcher exit for an application exit.
    LaunchServices {
        launcher: Option<Child>,
        bundle: PathBuf,
    },
}

impl OwnerProcess for OwnerHandle {
    fn poll_exit(&mut self) -> anyhow::Result<Option<ExitOutcome>> {
        match self {
            Self::Direct(child) => child.poll_exit(),
            Self::LaunchServices { launcher, bundle } => {
                let Some(child) = launcher.as_mut() else {
                    return Ok(None);
                };
                let Some(outcome) = child.poll_exit()? else {
                    return Ok(None);
                };
                *launcher = None;
                match outcome {
                    ExitOutcome::Success => {
                        tracing::debug!(
                            event = "activation.macos_launch_services_accepted",
                            bundle = %bundle.display()
                        );
                        Ok(None)
                    }
                    ExitOutcome::Failed(_) => {
                        tracing::warn!(
                            event = "activation.macos_launch_services_failed",
                            bundle = %bundle.display(),
                            %outcome
                        );
                        Ok(Some(outcome))
                    }
                }
            }
        }
    }
}

impl Transport for Scope {
    type Owner = InstanceOwner;
    type Listener = Listener;
    type Conn = Connection;
    type Process = OwnerHandle;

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
        let cwd = std::env::current_dir().ok();
        match build_owner_launch_spec(
            executable,
            self.compact_launch,
            cwd.as_deref(),
            std::env::var_os,
        ) {
            OwnerLaunchSpec::LaunchServices { bundle, args } => {
                tracing::info!(
                    event = "activation.macos_spawning_bundle_via_launch_services",
                    bundle = %bundle.display(),
                    compact = self.compact_launch
                );
                let mut command = Command::new(OPEN_BINARY);
                command
                    .args(args)
                    .env_remove(CLI_LAUNCH_ENV)
                    .stdin(Stdio::null())
                    .stdout(Stdio::null())
                    .stderr(Stdio::null());
                let launcher = command.spawn().with_context(|| {
                    format!("launch {} via macOS Launch Services", bundle.display())
                })?;
                Ok(OwnerHandle::LaunchServices {
                    launcher: Some(launcher),
                    bundle,
                })
            }
            OwnerLaunchSpec::DirectExecutable {
                executable,
                compact,
            } => {
                let mut command = Command::new(executable);
                if compact {
                    command.arg(COMPACT_FLAG);
                }
                command
                    .env_remove(CLI_LAUNCH_ENV)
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
                Ok(OwnerHandle::Direct(command.spawn()?))
            }
        }
    }

    fn foreground_after_spawn(&self) -> ForegroundPresentation {
        ForegroundPresentation::Focus
    }
}
