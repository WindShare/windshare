use super::{InstanceOwner, Scope, installation, pipe::Pipe};
use crate::{
    Activation, ActivationToken, DispatchAck, DispatchEnvelope, DispatchHandoff,
    ForegroundPresentation, OwnerLaunch,
    handoff::{self, RECEIPT_TIMEOUT, REJECT_REAP_GRACE, SendError, wait_child_exit_until},
    transport::{AcceptOutcome, Channel, Transport},
};
use anyhow::Context as _;
use std::{
    io,
    os::windows::process::CommandExt,
    path::Path,
    process::{Child, Command},
    time::Instant,
};

const CREATE_NO_WINDOW: u32 = 0x0800_0000;
const HANDOFF_FAILED: &str =
    "Could not contact WindShare. Try opening WindShare and sharing again.";

impl Transport for Scope {
    type Owner = InstanceOwner;
    type Listener = Option<Pipe>;
    type Conn = Pipe;
    type Process = Child;

    fn endpoint_label(&self) -> String {
        self.pipe.clone()
    }

    fn elect(&self) -> anyhow::Result<Option<Self::Owner>> {
        Self::elect(self)
    }

    fn bind_owner(&self) -> anyhow::Result<Self::Listener> {
        Pipe::listen(&self.pipe, &self.sid).map(Some)
    }

    fn accept(
        &self,
        listener: &mut Self::Listener,
        deadline: Instant,
    ) -> AcceptOutcome<Self::Conn> {
        let Some(pipe) = listener.take() else {
            return match Pipe::listen(&self.pipe, &self.sid) {
                Ok(next) => {
                    *listener = Some(next);
                    AcceptOutcome::TimedOut
                }
                Err(error) => AcceptOutcome::Fatal(error),
            };
        };
        match pipe.accept(deadline) {
            Ok(()) => AcceptOutcome::Accepted(pipe),
            Err(error)
                if error.code() == windows::Win32::Foundation::ERROR_TIMEOUT.to_hresult() =>
            {
                // Only an idle poll can safely retain the pipe instance for the next client.
                *listener = Some(pipe);
                AcceptOutcome::TimedOut
            }
            Err(error) => {
                // A disconnected client leaves the instance unusable even if accept failed.
                drop(pipe);
                match Pipe::listen(&self.pipe, &self.sid) {
                    Ok(next) => {
                        *listener = Some(next);
                        AcceptOutcome::Retryable(error.into())
                    }
                    Err(listen_error) => AcceptOutcome::Fatal(listen_error),
                }
            }
        }
    }

    fn after_serve(
        &self,
        listener: &mut Self::Listener,
        connection: Self::Conn,
    ) -> anyhow::Result<()> {
        drop(connection);
        *listener = Some(Pipe::listen(&self.pipe, &self.sid)?);
        Ok(())
    }

    fn connect_owner(&self, allow_foreground: bool) -> anyhow::Result<Self::Conn> {
        let pipe = Pipe::connect(&self.pipe)?;
        if allow_foreground {
            pipe.allow_server_foreground();
        }
        Ok(pipe)
    }

    fn spawn_owner(
        &self,
        launch: OwnerLaunch<'_>,
        _activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process> {
        owner_command(launch).spawn().map_err(owner_launch_error)
    }

    fn foreground_after_spawn(&self) -> ForegroundPresentation {
        // Windows grants foreground permission via `AllowSetForegroundWindow` on
        // the IPC pipe connection during Activate, so the freshly spawned owner
        // still presents its window upon receiving Activate.
        ForegroundPresentation::Focus
    }
}

pub(super) fn owner_command(launch: OwnerLaunch<'_>) -> Command {
    let mut command = Command::new(launch.executable);
    if launch.compact {
        command.arg(crate::launch::COMPACT_FLAG);
    }
    command.creation_flags(CREATE_NO_WINDOW);
    command
}

fn owner_launch_error(error: io::Error) -> anyhow::Error {
    let advice = if installation::needs_repair(&error) {
        installation::REPAIR_MESSAGE
    } else {
        "Could not start WindShare. Try opening it from the Start menu."
    };
    anyhow::Error::new(error).context(advice)
}

/// Hands ownership to a `--dispatch` process before returning to Explorer.
/// # Errors
/// Returns launch, capacity, or dispatcher receipt errors.
pub fn from_shell(executable: &Path, activation: &Activation) -> anyhow::Result<()> {
    let envelope = crate::protocol::encode(&DispatchEnvelope {
        activation: activation.clone(),
        activation_token: None,
    })?;
    let scope = Scope::current().context(HANDOFF_FAILED)?;
    let endpoint = uuid::Uuid::new_v4().to_string();
    let pipe =
        Pipe::listen(&scope.dispatch_pipe(&endpoint)?, &scope.sid).context(HANDOFF_FAILED)?;
    let mut child = Command::new(executable)
        .args(["--dispatch", &endpoint])
        .creation_flags(CREATE_NO_WINDOW)
        .spawn()
        .map_err(owner_launch_error)?;
    let deadline = Instant::now() + RECEIPT_TIMEOUT;
    let result = (|| -> Result<(), SendError> {
        pipe.accept(deadline)
            .map_err(|error| SendError::Transport(error.into()))?;
        let client_pid = pipe.client_pid().map_err(SendError::Transport)?;
        if client_pid != child.id() {
            return Err(SendError::Transport(anyhow::anyhow!(
                "Unexpected dispatcher process"
            )));
        }
        // The shell's user invocation passes foreground permission along the handoff.
        // SAFETY: the verified PID belongs to our live dispatcher process.
        let _ = unsafe {
            windows::Win32::UI::WindowsAndMessaging::AllowSetForegroundWindow(child.id())
        };
        handoff::send(&pipe, envelope, deadline)
    })();
    match result {
        Ok(()) => Ok(()),
        Err(SendError::Rejected(message)) => {
            if !matches!(
                wait_child_exit_until(&mut child, Instant::now() + REJECT_REAP_GRACE),
                Ok(Some(_))
            ) {
                let _ = child.kill();
                let _ = child.wait();
            }
            Err(anyhow::anyhow!("{message}"))
        }
        Err(SendError::Transport(error)) => {
            let _ = child.kill();
            let _ = child.wait();
            Err(error.context(HANDOFF_FAILED))
        }
    }
}

/// Reports a startup failure before the desktop runtime can receive the handoff.
///
/// # Errors
/// Returns connection or receipt errors if Explorer cannot be notified.
pub fn reject(endpoint: &str, reason: String) -> anyhow::Result<()> {
    let pipe = Pipe::connect(&Scope::current()?.dispatch_pipe(endpoint)?)?;
    let deadline = Instant::now() + RECEIPT_TIMEOUT;
    // Explorer finishes writing the entire selection before reading the receipt.
    // Drain even a multi-buffer request without materializing paths we cannot share.
    pipe.receive::<serde::de::IgnoredAny>(deadline)?;
    pipe.send(&DispatchAck::rejected(reason), deadline)
}

/// Receives and acknowledges a `--dispatch <endpoint>` shell handoff from Explorer.
/// # Errors
/// Returns pre-handoff pipe, validation, or acknowledgment failures.
pub fn receive(endpoint: &str) -> anyhow::Result<DispatchHandoff> {
    let scope = Scope::current()?;
    let envelope = receive_in_scope(&scope, endpoint)?;
    Ok(DispatchHandoff { scope, envelope })
}

pub(super) fn receive_in_scope(scope: &Scope, endpoint: &str) -> anyhow::Result<DispatchEnvelope> {
    let pipe = Pipe::connect(&scope.dispatch_pipe(endpoint)?)?;
    let deadline = Instant::now() + RECEIPT_TIMEOUT;
    let envelope = handoff::receive(&pipe, deadline, || Ok(()))?;
    drop(pipe);
    Ok(envelope)
}
