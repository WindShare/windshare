use crate::{
    ActivationToken, ForegroundPresentation, OwnerLaunch,
    protocol::{self, EncodedMessage},
};
use serde::{Serialize, de::DeserializeOwned};
use std::{process::Child, time::Instant};

pub trait Channel {
    fn send<T: Serialize>(&self, value: &T, deadline: Instant) -> anyhow::Result<()> {
        self.send_encoded(protocol::encode(value)?, deadline)
    }

    fn send_encoded(&self, message: EncodedMessage, deadline: Instant) -> anyhow::Result<()>;
    fn receive<T: DeserializeOwned>(&self, deadline: Instant) -> anyhow::Result<T>;
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ExitOutcome {
    Success,
    Failed(Option<i32>),
    /// Launch Services can return an existing instance that is already closing.
    /// Neither it nor a new GUI process is our child, so neither has a wait status.
    #[cfg(any(target_os = "macos", test))]
    StatusUnavailable {
        preexisting: bool,
    },
}

impl ExitOutcome {
    pub const fn permits_retry(self) -> bool {
        match self {
            Self::Success => true,
            Self::Failed(_) => false,
            #[cfg(any(target_os = "macos", test))]
            Self::StatusUnavailable { preexisting } => preexisting,
        }
    }
}

impl std::fmt::Display for ExitOutcome {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Success => formatter.write_str("0"),
            Self::Failed(Some(code)) => write!(formatter, "exit code {code}"),
            Self::Failed(None) => formatter.write_str("terminated by signal"),
            #[cfg(any(target_os = "macos", test))]
            Self::StatusUnavailable { .. } => formatter.write_str("exit status unavailable"),
        }
    }
}

pub trait OwnerProcess {
    fn poll_exit(&mut self) -> anyhow::Result<Option<ExitOutcome>>;
}

impl OwnerProcess for Child {
    fn poll_exit(&mut self) -> anyhow::Result<Option<ExitOutcome>> {
        Ok(self.try_wait()?.map(|status| {
            if status.success() {
                ExitOutcome::Success
            } else {
                ExitOutcome::Failed(status.code())
            }
        }))
    }
}

pub enum AcceptOutcome<C> {
    Accepted(C),
    TimedOut,
    Retryable(anyhow::Error),
    Fatal(anyhow::Error),
}

pub trait Transport: Clone + Send + 'static {
    type Owner;
    type Listener: Send + 'static;
    type Conn: Channel;
    // Unix accepts a new socket. On Windows the session borrows the listening
    // pipe exclusively until the server disconnects that client.
    type Session<'a>: std::borrow::Borrow<Self::Conn>;
    type Process: OwnerProcess;

    fn endpoint_label(&self) -> String;
    fn elect(&self) -> anyhow::Result<Option<Self::Owner>>;
    fn bind_owner(&self) -> anyhow::Result<Self::Listener>;
    fn accept<'a>(
        &self,
        listener: &'a mut Self::Listener,
        deadline: Instant,
    ) -> AcceptOutcome<Self::Session<'a>>;
    fn end_session(&self, _session: Self::Session<'_>) -> anyhow::Result<()> {
        Ok(())
    }
    fn connect_owner(&self, allow_foreground: bool) -> anyhow::Result<Self::Conn>;
    fn spawn_owner(
        &self,
        launch: OwnerLaunch<'_>,
        activation_token: Option<&ActivationToken>,
    ) -> anyhow::Result<Self::Process>;
    /// Delivery needs the follow-up `Activate` mode before spawning the owner
    /// so it can check the wire size without spending a single-use token.
    fn foreground_after_spawn(&self) -> ForegroundPresentation;
}
