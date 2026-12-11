use super::{ACTIVATION_TOKEN_ENV, InstanceOwner, Scope, process};
use crate::{
    Activation, ActivationToken, DispatchEnvelope, DispatchHandoff, ForegroundPresentation,
    OwnerLaunch,
    handoff::{self, RECEIPT_TIMEOUT, REJECT_REAP_GRACE, SendError, wait_child_exit_until},
    transport::{AcceptOutcome, Transport},
    unix::socket::{Connection, Listener},
};
use std::{
    io,
    os::unix::process::CommandExt,
    path::Path,
    process::{Child, Command, Stdio},
    time::{Duration, Instant},
};

const CHILD_POLL_INTERVAL: Duration = Duration::from_millis(25);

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
        launch: OwnerLaunch<'_>,
        activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process> {
        let mut command = owner_command(launch, activation_token);
        // SAFETY: `setsid` is async-signal-safe per POSIX and detaches the launched
        // owner from the invoking file manager's process group/session.
        unsafe {
            command.pre_exec(|| {
                let _ = libc::setsid();
                Ok(())
            });
        }
        Ok(command.spawn()?)
    }

    fn foreground_after_spawn(&self) -> ForegroundPresentation {
        // Cold-starting the owner already maps the initial window and hands any
        // single-use Wayland `XDG_ACTIVATION_TOKEN` to GPUI via the environment;
        // sending `Focus` on the follow-up IPC Activate would issue a competing
        // unprivileged `xdg_activation_v1` request right after startup.
        ForegroundPresentation::AlreadyHandled
    }
}

pub(super) fn owner_command(
    launch: OwnerLaunch<'_>,
    activation_token: Option<&ActivationToken>,
) -> Command {
    let mut command = Command::new(launch.executable);
    if launch.compact {
        command.arg(crate::launch::COMPACT_FLAG);
    }
    command
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    if let Some(token) = activation_token {
        command.env(ACTIVATION_TOKEN_ENV, token.as_str());
    } else {
        command.env_remove(ACTIVATION_TOKEN_ENV);
    }
    command
}

/// Hands ownership to a `--dispatch` process whose direct child exits immediately
/// after self-detaching into a new session.
/// # Errors
/// Returns launch, capacity, peer verification, or dispatcher receipt errors.
pub fn from_shell(
    executable: &Path,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
) -> anyhow::Result<()> {
    let scope = Scope::current()?;
    from_shell_in_scope(&scope, executable, activation, activation_token)
}

pub(super) fn from_shell_in_scope(
    scope: &Scope,
    executable: &Path,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
) -> anyhow::Result<()> {
    from_shell_in_scope_with_timeout(
        scope,
        executable,
        activation,
        activation_token,
        RECEIPT_TIMEOUT,
    )
}

pub(super) fn from_shell_in_scope_with_timeout(
    scope: &Scope,
    executable: &Path,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
    timeout: Duration,
) -> anyhow::Result<()> {
    let envelope = DispatchEnvelope {
        activation: activation.clone(),
        activation_token,
    };
    crate::protocol::encode(&envelope).map_err(anyhow::Error::msg)?;
    let endpoint = uuid::Uuid::new_v4().to_string();
    let listener = Listener::bind(&scope.dispatch_socket(&endpoint)?)?;
    // Spawn without `pre_exec` so glibc/musl use `posix_spawn` instead of `fork()`
    // inside multithreaded file-manager hosts (such as GNOME Nautilus). The child
    // detaches itself while single-threaded and exits immediately for synchronous reaping.
    let mut child = Command::new(executable)
        .args(["--dispatch", &endpoint])
        .env_remove(ACTIVATION_TOKEN_ENV)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()?;
    let deadline = Instant::now() + timeout;
    let result = (|| -> Result<(), SendError> {
        let connection =
            accept_from_child(&listener, &mut child, deadline).map_err(SendError::Transport)?;
        if connection.peer.pid != child.id() {
            return Err(SendError::Transport(anyhow::anyhow!(
                "Unexpected dispatcher process"
            )));
        }
        handoff::send(&connection, &envelope, deadline)
    })();
    match result {
        Ok(()) => {
            reap_direct_child(
                &mut child,
                deadline.max(Instant::now() + REJECT_REAP_GRACE),
                ReapMode::DetachedParent,
            );
            Ok(())
        }
        Err(SendError::Rejected(message)) => {
            reap_direct_child(
                &mut child,
                Instant::now() + REJECT_REAP_GRACE,
                ReapMode::Rejected,
            );
            Err(anyhow::anyhow!("{message}"))
        }
        Err(SendError::Transport(error)) => {
            terminate_direct_child(&mut child);
            Err(error)
        }
    }
}

/// Receives a `--dispatch <endpoint>` shell handoff and detaches into a background
/// process while this process is still single-threaded.
///
/// Must be called before spawning any background threads (such as async logging).
/// On success, the original direct child has exited with status `0` and only the
/// detached background child returns `Ok(DispatchHandoff)`.
///
/// # Errors
/// Returns pre-handoff socket, validation, detachment, or acknowledgment failures.
pub fn receive_and_detach(endpoint: &str) -> anyhow::Result<DispatchHandoff> {
    let scope = Scope::current()?;
    let envelope = receive_and_detach_in_scope(&scope, endpoint)?;
    Ok(DispatchHandoff { scope, envelope })
}

pub(super) fn receive_and_detach_in_scope(
    scope: &Scope,
    endpoint: &str,
) -> anyhow::Result<DispatchEnvelope> {
    let envelope = receive_and_detach_with(scope, endpoint, process::detach_current_process)?;
    process::redirect_stdio_null();
    Ok(envelope)
}

pub(super) fn receive_and_detach_with<F>(
    scope: &Scope,
    endpoint: &str,
    detach: F,
) -> anyhow::Result<DispatchEnvelope>
where
    F: FnOnce() -> io::Result<()>,
{
    let connection = Connection::connect(&scope.dispatch_socket(endpoint)?)?;
    let deadline = Instant::now() + RECEIPT_TIMEOUT;
    // Self-detach before confirming receipt so `Accepted` is sent only once the
    // detached background child owns delivery and the direct parent has exited `0`.
    // Linux captures `SO_PEERCRED` at `connect()` time, so the host's peer PID
    // verification already bound to the direct child.
    let envelope = handoff::receive(&connection, deadline, || {
        detach().map_err(anyhow::Error::from)
    })?;
    drop(connection);
    Ok(envelope)
}

fn accept_from_child(
    listener: &Listener,
    child: &mut Child,
    deadline: Instant,
) -> anyhow::Result<Connection> {
    loop {
        let now = Instant::now();
        let slice_deadline = deadline.min(now + CHILD_POLL_INTERVAL);
        if let Some(connection) = listener.accept_until(slice_deadline)? {
            return Ok(connection);
        }
        if let Some(status) = child.try_wait()? {
            anyhow::bail!("WindShare dispatcher exited before connecting ({status})");
        }
        if Instant::now() >= deadline {
            anyhow::bail!("Timed out waiting for WindShare dispatcher");
        }
    }
}

#[derive(Clone, Copy)]
enum ReapMode {
    DetachedParent,
    Rejected,
}

impl ReapMode {
    const fn label(self) -> &'static str {
        match self {
            Self::DetachedParent => "detached_parent",
            Self::Rejected => "rejected",
        }
    }
}

fn reap_direct_child(child: &mut Child, reap_deadline: Instant, mode: ReapMode) {
    let pid = child.id();
    match wait_child_exit_until(child, reap_deadline) {
        Ok(Some(status)) => {
            tracing::debug!(
                event = "activation.dispatcher_child_reaped",
                mode = mode.label(),
                pid,
                success = status.success()
            );
        }
        Ok(None) => {
            tracing::warn!(
                event = "activation.dispatcher_child_reap_timeout",
                mode = mode.label(),
                pid
            );
            terminate_direct_child(child);
        }
        Err(error) => {
            tracing::warn!(
                event = "activation.dispatcher_child_reap_failed",
                mode = mode.label(),
                pid,
                %error
            );
        }
    }
}

fn terminate_direct_child(child: &mut Child) {
    let pid = child.id();
    if matches!(child.try_wait(), Ok(Some(_))) {
        tracing::debug!(
            event = "activation.dispatcher_cleanup",
            pid,
            signaled = false
        );
        return;
    }
    let signaled = send_child_kill(child, pid);
    match child.wait() {
        Ok(_) => tracing::debug!(event = "activation.dispatcher_cleanup", pid, signaled),
        Err(error) => tracing::warn!(event = "activation.dispatcher_reap_failed", pid, %error),
    }
}

fn send_child_kill(child: &mut Child, pid: u32) -> bool {
    match child.kill() {
        Ok(()) => true,
        Err(error) => {
            tracing::warn!(event = "activation.dispatcher_cleanup_failed", pid, %error);
            false
        }
    }
}
