use super::{
    ACTIVATION_TOKEN_ENV, InstanceOwner, Scope,
    process::spawn_orphan,
    socket::{Connection, Listener},
};
use crate::{
    Activation, ActivationToken, DispatchEnvelope,
    dispatch::{RECEIPT_TIMEOUT, activation_source},
    transport::{AcceptOutcome, Transport},
};
use std::{
    os::unix::process::CommandExt,
    path::Path,
    process::{Child, Command, Stdio},
    time::Instant,
};

impl Transport for Scope {
    type Owner = InstanceOwner;
    type Listener = Listener;
    type Conn = Connection;
    type Process = Child;

    fn endpoint_label(&self) -> String {
        self.socket.display().to_string()
    }

    fn retry_target(&self) -> &'static str {
        "your file manager"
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
        match listener.accept_until(deadline) {
            Ok(Some(connection)) => AcceptOutcome::Accepted(connection),
            Ok(None) => AcceptOutcome::TimedOut,
            Err(error) => AcceptOutcome::Retryable(error),
        }
    }

    fn connect_owner(&self, _allow_foreground: bool) -> anyhow::Result<Self::Conn> {
        Ok(Connection::connect(&self.socket)?)
    }

    fn spawn_owner(
        &self,
        executable: &Path,
        activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process> {
        let mut command = Command::new(executable);
        command
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null());
        if let Some(token) = activation_token {
            command.env(ACTIVATION_TOKEN_ENV, token.as_str());
        } else {
            command.env_remove(ACTIVATION_TOKEN_ENV);
        }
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
}

/// Hands ownership to a short-lived detached dispatcher process before returning to the file manager.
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
    let envelope = DispatchEnvelope {
        activation: activation.clone(),
        activation_token,
    };
    crate::protocol::encode(&envelope).map_err(anyhow::Error::msg)?;
    let endpoint = uuid::Uuid::new_v4().to_string();
    let listener = Listener::bind(&scope.dispatch_socket(&endpoint)?)?;
    // Double-fork detaches the dispatcher from Nautilus so it leaves neither zombie
    // children nor a 30-second reaper thread inside the file manager extension.
    let child = spawn_orphan(
        executable,
        &["--dispatch", &endpoint],
        &[ACTIVATION_TOKEN_ENV],
    )?;
    let deadline = Instant::now() + RECEIPT_TIMEOUT;
    let result = (|| {
        let connection = listener
            .accept_until(deadline)?
            .ok_or_else(|| anyhow::anyhow!("Timed out waiting for WindShare dispatcher"))?;
        anyhow::ensure!(
            connection.peer.pid == child.pid(),
            "Unexpected dispatcher process"
        );
        connection.send(&envelope, deadline)?;
        let received: bool = connection.receive(deadline)?;
        anyhow::ensure!(received, "Dispatcher rejected the selection");
        connection.send(&(), deadline)?;
        Ok(())
    })();
    if result.is_err() {
        match child.terminate() {
            Ok(signaled) => tracing::debug!(
                event = "activation.dispatcher_cleanup",
                pid = child.pid(),
                signaled
            ),
            Err(error) => tracing::warn!(
                event = "activation.dispatcher_cleanup_failed",
                pid = child.pid(),
                %error
            ),
        }
    }
    result
}

/// # Errors
/// Returns a receipt or application acceptance failure; the executable surfaces it visibly.
pub fn receive(endpoint: &str) -> anyhow::Result<()> {
    let scope = Scope::current()?;
    let envelope = receive_in_scope(&scope, endpoint)?;
    tracing::info!(
        event = "activation.dispatcher_received",
        source = ?activation_source(&envelope.activation),
        has_token = envelope.activation_token.is_some()
    );
    crate::dispatch::deliver(
        &scope,
        &envelope.activation,
        envelope.activation_token,
        &std::env::current_exe()?,
    )
}

pub(super) fn receive_in_scope(scope: &Scope, endpoint: &str) -> anyhow::Result<DispatchEnvelope> {
    let connection = Connection::connect(&scope.dispatch_socket(endpoint)?)?;
    let deadline = Instant::now() + RECEIPT_TIMEOUT;
    let envelope: DispatchEnvelope = connection.receive(deadline)?;
    if let Activation::ShareSelection(intent) = &envelope.activation {
        intent.validate().map_err(anyhow::Error::msg)?;
    }
    connection.send(&true, deadline)?;
    let _: () = connection.receive(deadline)?;
    Ok(envelope)
}
