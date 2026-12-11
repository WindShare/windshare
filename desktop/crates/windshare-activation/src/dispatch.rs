use crate::{
    Activation, ActivationToken, EntrySource, ForegroundPresentation, IntentId, Phase, Reply,
    Request,
    server::{ExchangeFailure, exchange},
    transport::{ExitOutcome, OwnerProcess, Transport},
};
#[cfg(any(windows, target_os = "linux", test))]
use crate::{DispatchAck, DispatchEnvelope, transport::Channel};
#[cfg(any(windows, target_os = "linux", test))]
use std::{
    io,
    process::{Child, ExitStatus},
};
use std::{
    path::Path,
    time::{Duration, Instant},
};

const DISPATCH_TIMEOUT: Duration = Duration::from_secs(30);
#[cfg(any(windows, target_os = "linux", test))]
pub const RECEIPT_TIMEOUT: Duration = Duration::from_secs(5);
#[cfg(any(windows, target_os = "linux", test))]
pub const REJECT_REAP_GRACE: Duration = Duration::from_millis(250);
#[cfg(any(windows, target_os = "linux", test))]
const REAP_POLL_INTERVAL: Duration = Duration::from_millis(2);
const RETRY_INTERVAL: Duration = Duration::from_millis(75);
// Cap owner spawns so a broken executable or race loop can never turn into a
// 30-second process/notification storm. Two attempts allow one clean retry when
// a concurrent cold launcher wins election and exits before we connect.
const MAX_OWNER_LAUNCHES: u32 = 2;

/// Reconnects preserve the intent and the application session that might own it.
/// # Errors
/// Returns an explicit failure if acceptance cannot be confirmed before the deadline.
pub fn deliver<T: Transport>(
    transport: &T,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
    executable: &Path,
) -> anyhow::Result<()> {
    deliver_with_options(
        transport,
        activation,
        activation_token,
        executable,
        DISPATCH_TIMEOUT,
        RETRY_INTERVAL,
    )
}

fn deliver_with_options<T: Transport>(
    transport: &T,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
    executable: &Path,
    timeout: Duration,
    retry_interval: Duration,
) -> anyhow::Result<()> {
    let started = Instant::now();
    let deadline = started + timeout;
    let mut foreground = ForegroundPresentation::from_token(activation_token);
    let mut state = DeliveryState::<T::Process>::default();
    loop {
        anyhow::ensure!(
            Instant::now() < deadline,
            "{}",
            delivery_error(activation, DeliveryFailure::TimedOut)
        );
        let request = state
            .instance
            .map_or(Request::Probe, |instance| Request::Activate {
                instance,
                activation: activation.clone(),
                foreground: foreground.clone(),
            });
        match exchange(transport, &request, deadline) {
            Ok(Reply::Accepted { instance: accepted }) => {
                anyhow::ensure!(
                    state.instance == Some(accepted),
                    "Unexpected application session"
                );
                tracing::info!(
                    event = "activation.application_accepted",
                    instance = %accepted,
                    intent = ?activation_id(activation),
                    foreground = foreground.mode_label(),
                    elapsed_ms = started.elapsed().as_millis()
                );
                return Ok(());
            }
            Ok(Reply::Status {
                instance: current,
                phase,
            }) => {
                if state.instance.is_some_and(|previous| previous != current)
                    && state.may_be_accepted
                {
                    anyhow::bail!("{}", delivery_error(activation, DeliveryFailure::Restarted));
                }
                let discovered_running = state.instance.is_none() && phase == Phase::Running;
                state.instance = (phase != Phase::Closing).then_some(current);
                if discovered_running {
                    // Send Activate immediately once Probe confirms a live owner
                    // rather than paying a retry backoff on every warm handoff.
                    continue;
                }
            }
            Ok(Reply::Closing) => {
                state.instance = None;
                state.may_be_accepted = false;
            }
            Ok(Reply::Starting) => {
                state.may_be_accepted = false;
            }
            Ok(Reply::Rejected { message }) => anyhow::bail!("{message}"),
            Err(failure) => {
                handle_exchange_failure(
                    transport,
                    activation,
                    &mut foreground,
                    executable,
                    &request,
                    failure,
                    &mut state,
                )?;
            }
        }
        std::thread::sleep(retry_interval);
    }
}

struct DeliveryState<P> {
    instance: Option<IntentId>,
    child: Option<P>,
    launches: u32,
    may_be_accepted: bool,
}

impl<P> Default for DeliveryState<P> {
    fn default() -> Self {
        Self {
            instance: None,
            child: None,
            launches: 0,
            may_be_accepted: false,
        }
    }
}

fn handle_exchange_failure<T: Transport>(
    transport: &T,
    activation: &Activation,
    foreground: &mut ForegroundPresentation,
    executable: &Path,
    request: &Request,
    failure: ExchangeFailure,
    state: &mut DeliveryState<T::Process>,
) -> anyhow::Result<()> {
    let error = match failure {
        ExchangeFailure::NotConnected(error) => error,
        ExchangeFailure::DeliveryUncertain(error) => {
            state.may_be_accepted |= matches!(request, Request::Activate { .. });
            error
        }
    };
    tracing::debug!(
        event = "activation.reconnecting",
        %error,
        may_be_accepted = state.may_be_accepted,
        instance = ?state.instance
    );
    let Some(owner) = transport.elect()? else {
        return Ok(());
    };
    drop(owner);
    anyhow::ensure!(
        !state.may_be_accepted,
        "{}",
        delivery_error(activation, DeliveryFailure::Exited)
    );
    if let Some(process) = state.child.as_mut()
        && let Some(outcome) = process.poll_exit()?
    {
        state.child = None;
        if let ExitOutcome::Failed(_) = outcome {
            anyhow::bail!(
                "WindShare exited before starting ({outcome}). Check the desktop log and retry."
            );
        }
    }
    if state.child.is_none() {
        anyhow::ensure!(
            state.launches < MAX_OWNER_LAUNCHES,
            "WindShare exited repeatedly before becoming ready. Check the desktop log and retry."
        );
        // Wayland xdg-activation tokens are single-use: hand any token to the
        // cold-started owner's environment (consumed by GPUI on initial window
        // creation) and transition to the transport's post-spawn foreground mode
        // so Activate neither replays a spent token nor fights initial startup.
        let spawn_token = foreground.token().cloned();
        state.child = Some(transport.spawn_owner(executable, spawn_token.as_ref())?);
        *foreground = transport.foreground_after_spawn();
        state.launches += 1;
        tracing::info!(
            event = "activation.owner_launched",
            intent = ?activation_id(activation),
            foreground = foreground.mode_label(),
            attempt = state.launches
        );
    }
    state.instance = None;
    Ok(())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum DeliveryFailure {
    TimedOut,
    Restarted,
    Exited,
}

#[cfg(windows)]
const FILE_MANAGER_LABEL: &str = "Explorer";
#[cfg(target_os = "macos")]
const FILE_MANAGER_LABEL: &str = "Finder";
#[cfg(not(any(windows, target_os = "macos")))]
const FILE_MANAGER_LABEL: &str = "your file manager";

fn delivery_error(activation: &Activation, failure: DeliveryFailure) -> String {
    format_delivery_error(activation, failure, FILE_MANAGER_LABEL)
}

fn format_delivery_error(
    activation: &Activation,
    failure: DeliveryFailure,
    file_manager_label: &str,
) -> String {
    match activation {
        Activation::ShowWindow => {
            let reason = match failure {
                DeliveryFailure::TimedOut => "WindShare did not respond in time.",
                DeliveryFailure::Restarted => "WindShare restarted before responding.",
                DeliveryFailure::Exited => "WindShare exited before responding.",
            };
            format!("{reason} Try opening it again.")
        }
        Activation::ShareSelection(intent) => {
            let reason = match failure {
                DeliveryFailure::TimedOut => "WindShare did not accept the selection in time.",
                DeliveryFailure::Restarted => {
                    "WindShare restarted before confirming the selection."
                }
                DeliveryFailure::Exited => "WindShare exited before confirming the selection.",
            };
            match intent.source {
                EntrySource::FileManager => format!("{reason} Retry from {file_manager_label}."),
                EntrySource::CommandLine => format!("{reason} Run the command again."),
                EntrySource::ShareTarget
                | EntrySource::Picker
                | EntrySource::Drop
                | EntrySource::Repeat => format!("{reason} Retry the share."),
            }
        }
    }
}

const fn activation_id(activation: &Activation) -> Option<IntentId> {
    match activation {
        Activation::ShowWindow => None,
        Activation::ShareSelection(intent) => Some(intent.id),
    }
}

#[cfg(any(windows, target_os = "linux", test))]
pub enum HandoffSendError {
    /// Dispatcher cooperatively rejected the handoff and is exiting cleanly.
    Rejected(String),
    /// Transport, peer verification, or timeout failure before an explicit reply.
    Transport(anyhow::Error),
}

/// Transfers a shell handoff envelope and waits for explicit acceptance or rejection.
/// # Errors
/// Distinguishes a cooperative [`DispatchAck::Rejected`] from transport failures so
/// callers can let a cleanly exiting dispatcher flush diagnostics before reaping it.
#[cfg(any(windows, target_os = "linux", test))]
pub fn send_handoff<C: Channel>(
    channel: &C,
    envelope: &DispatchEnvelope,
    deadline: Instant,
) -> Result<(), HandoffSendError> {
    channel
        .send(envelope, deadline)
        .map_err(HandoffSendError::Transport)?;
    match channel
        .receive::<DispatchAck>(deadline)
        .map_err(HandoffSendError::Transport)?
    {
        DispatchAck::Accepted => channel
            .send(&(), deadline)
            .map_err(HandoffSendError::Transport),
        DispatchAck::Rejected(message) => {
            let reason = DispatchAck::normalize_rejection_message(message);
            tracing::warn!(event = "activation.dispatcher_rejected", reason = %reason);
            Err(HandoffSendError::Rejected(reason))
        }
    }
}

/// Receives and validates a shell handoff envelope, runs `before_ack` (such as
/// Linux single-threaded self-detachment), and sends back an explicit `DispatchAck`.
///
/// Post-connect decoding, validation, or `before_ack` failures send a best-effort
/// [`DispatchAck::Rejected`] before returning the original error so the invoking file
/// manager can surface the concrete failure instead of a generic socket EOF.
/// # Errors
/// Returns envelope decode, validation, `before_ack`, or acknowledgment I/O failures.
#[cfg(any(windows, target_os = "linux", test))]
pub fn receive_handoff<C: Channel, F>(
    channel: &C,
    deadline: Instant,
    before_ack: F,
) -> anyhow::Result<DispatchEnvelope>
where
    F: FnOnce() -> anyhow::Result<()>,
{
    let envelope = match receive_and_prepare(channel, deadline, before_ack) {
        Ok(envelope) => envelope,
        Err(error) => {
            // Best-effort rejection: never let a broken peer socket mask the root error.
            let _ = channel.send(&DispatchAck::rejected(format!("{error:#}")), deadline);
            return Err(error);
        }
    };
    channel.send(&DispatchAck::Accepted, deadline)?;
    let _: () = channel.receive(deadline)?;
    Ok(envelope)
}

#[cfg(any(windows, target_os = "linux", test))]
fn receive_and_prepare<C: Channel, F>(
    channel: &C,
    deadline: Instant,
    before_ack: F,
) -> anyhow::Result<DispatchEnvelope>
where
    F: FnOnce() -> anyhow::Result<()>,
{
    let envelope: DispatchEnvelope = channel.receive(deadline)?;
    if let Activation::ShareSelection(intent) = &envelope.activation {
        intent.validate().map_err(anyhow::Error::msg)?;
    }
    before_ack()?;
    Ok(envelope)
}

/// Polls a direct child process until it exits or `deadline` elapses.
/// # Errors
/// Returns OS errors from `Child::try_wait`.
#[cfg(any(windows, target_os = "linux", test))]
pub fn wait_child_exit_until(
    child: &mut Child,
    deadline: Instant,
) -> io::Result<Option<ExitStatus>> {
    loop {
        if let Some(status) = child.try_wait()? {
            return Ok(Some(status));
        }
        let Some(remaining) = deadline.checked_duration_since(Instant::now()) else {
            return Ok(None);
        };
        std::thread::sleep(remaining.min(REAP_POLL_INTERVAL));
    }
}

#[cfg(test)]
#[path = "dispatch_tests.rs"]
mod tests;
