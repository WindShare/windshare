use crate::{
    Activation, ActivationToken, ConfigRequirement, EntrySource, ForegroundPresentation, IntentId,
    OwnerLaunch, Phase, Reply, Request,
    protocol::{self, EncodeError, SelectionFeedback},
    server::{ExchangeFailure, exchange},
    transport::{OwnerProcess, Transport},
};
use std::time::{Duration, Instant};

const DELIVERY_TIMEOUT: Duration = Duration::from_secs(30);
pub const RETRY_INTERVAL: Duration = Duration::from_millis(75);
// Once the listener responds, a full reconnect delay can leave the newly
// opened window on the file picker for several frames before a CLI share.
const STARTING_PROBE_INTERVAL: Duration = Duration::from_millis(10);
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
    launch: OwnerLaunch<'_>,
) -> anyhow::Result<()> {
    deliver_with_options(
        transport,
        activation,
        activation_token,
        launch,
        &ConfigRequirement::current()?,
        DELIVERY_TIMEOUT,
        RETRY_INTERVAL,
    )
}

fn deliver_with_options<T: Transport>(
    transport: &T,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
    launch: OwnerLaunch<'_>,
    config: &ConfigRequirement,
    timeout: Duration,
    retry_interval: Duration,
) -> anyhow::Result<()> {
    DeliverySession::new(
        Instant::now() + timeout,
        retry_interval,
        SelectionFeedback::Window,
    )
    .deliver(transport, activation, activation_token, launch, config)
    .map_err(DeliveryError::into_launch_error)
}

/// Only unresolved submissions need to warn the caller against blindly
/// repeating a share. Selection failures return to the sender when it owns feedback.
#[derive(Debug)]
pub enum DeliveryError {
    NotSubmitted(anyhow::Error),
    Rejected(String),
    InvalidSelection(crate::SelectionError),
    Unconfirmed(MissingReceipt),
}

impl DeliveryError {
    fn into_launch_error(self) -> anyhow::Error {
        match self {
            // Selection and encoding errors already have their own localized recovery.
            Self::NotSubmitted(error) => error,
            Self::Rejected(message) => anyhow::Error::msg(message),
            Self::InvalidSelection(error) => anyhow::Error::msg(error),
            Self::Unconfirmed(receipt) => receipt.into(),
        }
    }
}

/// Only a share that may still be active can be duplicated by a manual retry.
#[derive(Debug, PartialEq, Eq)]
pub enum MissingReceipt {
    Share,
    Window,
    OwnerEnded(String),
}

impl std::fmt::Display for MissingReceipt {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Share => f.write_str(
                "Couldn’t confirm your request. Check your shares in WindShare before trying again.",
            ),
            Self::Window => f.write_str(
                "WindShare did not confirm the window request. Try opening it again.",
            ),
            Self::OwnerEnded(message) => f.write_str(message),
        }
    }
}

impl std::error::Error for MissingReceipt {}

// A burst of requests shares the same launch budget and absolute deadline.
// Only the current intent can have an unconfirmed receipt.
pub struct DeliverySession<P> {
    deadline: Instant,
    retry_interval: Duration,
    selection_feedback: SelectionFeedback,
    child: Option<P>,
    launches: u32,
}

impl<P: OwnerProcess> DeliverySession<P> {
    pub(crate) const fn new(
        deadline: Instant,
        retry_interval: Duration,
        selection_feedback: SelectionFeedback,
    ) -> Self {
        Self {
            deadline,
            retry_interval,
            selection_feedback,
            child: None,
            launches: 0,
        }
    }

    pub(crate) fn deliver<T: Transport<Process = P>>(
        &mut self,
        transport: &T,
        activation: &Activation,
        activation_token: Option<ActivationToken>,
        launch: OwnerLaunch<'_>,
        config: &ConfigRequirement,
    ) -> Result<(), DeliveryError> {
        let started = Instant::now();
        let deadline = self.deadline;
        let mut pending = PendingActivation {
            activation,
            config,
            selection_feedback: self.selection_feedback,
            target: DeliveryTarget::Discovering,
        };
        let mut foreground = ForegroundPresentation::from_token(activation_token);
        loop {
            if Instant::now() >= deadline {
                return Err(pending.timeout());
            }
            let instance = pending.target.instance();
            let request = instance.map_or(Request::Probe, |instance| {
                pending.request(instance, &foreground)
            });
            let mut retry_after = self.retry_interval;
            match exchange(transport, &request, deadline) {
                Ok(Reply::Accepted { instance: accepted }) => {
                    if instance != Some(accepted) {
                        let error = anyhow::anyhow!("Unexpected application session");
                        return Err(if instance.is_some() {
                            pending.unconfirmed(error)
                        } else {
                            DeliveryError::NotSubmitted(error)
                        });
                    }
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
                    if let DeliveryTarget::Unconfirmed(previous) = pending.target
                        && previous != current
                    {
                        return Err(pending.owner_ended(DeliveryFailure::Restarted));
                    }
                    // Only a probe can select a new target. A status update cannot
                    // settle an earlier activation whose receipt was lost.
                    if matches!(request, Request::Probe) && phase == Phase::Running {
                        pending.target = DeliveryTarget::Ready(current);
                        continue;
                    }
                    if phase == Phase::Starting {
                        retry_after = self.retry_interval.min(STARTING_PROBE_INTERVAL);
                    }
                }
                Ok(reply @ (Reply::Starting | Reply::Closing)) => {
                    // Refusing this retry says nothing about earlier attempts. Only
                    // the original instance can deduplicate a share by its intent ID.
                    if matches!(pending.target, DeliveryTarget::Unconfirmed(_))
                        && matches!(activation, Activation::ShareSelection(_))
                    {
                        return Err(pending.unconfirmed(format_args!("{reply:?}")));
                    }
                    pending.target = DeliveryTarget::Discovering;
                }
                // Rejecting a retry cannot settle an earlier lost receipt.
                Ok(reply @ (Reply::Rejected { .. } | Reply::InvalidSelection { .. }))
                    if matches!(pending.target, DeliveryTarget::Unconfirmed(_)) =>
                {
                    return Err(pending.unconfirmed(format_args!("{reply:?}")));
                }
                Ok(Reply::InvalidSelection { error }) => {
                    return Err(DeliveryError::InvalidSelection(error));
                }
                Ok(Reply::Rejected { message }) => return Err(DeliveryError::Rejected(message)),
                Err(failure) => {
                    handle_exchange_failure(
                        transport,
                        &mut pending,
                        &mut foreground,
                        launch,
                        failure,
                        self,
                    )?;
                }
            }
            // Don't let the foreground watchdog turn a known pre-submission
            // failure into an unknown receipt while we sleep past the deadline.
            if retry_after >= deadline.saturating_duration_since(Instant::now()) {
                return Err(pending.timeout());
            }
            std::thread::sleep(retry_after);
        }
    }
}

struct PendingActivation<'a> {
    target: DeliveryTarget,
    activation: &'a Activation,
    config: &'a ConfigRequirement,
    selection_feedback: SelectionFeedback,
}

impl PendingActivation<'_> {
    fn timeout(&self) -> DeliveryError {
        match self.target {
            DeliveryTarget::Unconfirmed(_) => self.unconfirmed("receipt timeout"),
            DeliveryTarget::Discovering | DeliveryTarget::Ready(_) => DeliveryError::NotSubmitted(
                anyhow::Error::msg(delivery_error(self.activation, DeliveryFailure::TimedOut)),
            ),
        }
    }

    fn failure(&self, error: anyhow::Error) -> DeliveryError {
        match self.target {
            DeliveryTarget::Unconfirmed(_) => self.unconfirmed(error),
            DeliveryTarget::Discovering | DeliveryTarget::Ready(_) => {
                DeliveryError::NotSubmitted(error)
            }
        }
    }

    fn unconfirmed(&self, cause: impl std::fmt::Display) -> DeliveryError {
        // The last error may carry retry advice for just that attempt. Keep it in
        // diagnostics without letting it override the missing original receipt.
        let receipt = match self.activation {
            Activation::ShareSelection(intent) => {
                tracing::warn!(
                    event = "activation.share_acceptance_unconfirmed",
                    instance = ?self.target.instance(),
                    intent = %intent.id,
                    source = ?intent.source,
                    %cause,
                );
                MissingReceipt::Share
            }
            Activation::ShowWindow => {
                tracing::warn!(
                    event = "activation.window_acceptance_unconfirmed",
                    instance = ?self.target.instance(),
                    %cause,
                );
                MissingReceipt::Window
            }
        };
        DeliveryError::Unconfirmed(receipt)
    }

    fn owner_ended(&self, reason: DeliveryFailure) -> DeliveryError {
        DeliveryError::Unconfirmed(MissingReceipt::OwnerEnded(delivery_error(
            self.activation,
            reason,
        )))
    }

    fn request(&self, instance: IntentId, foreground: &ForegroundPresentation) -> Request {
        Request::Activate {
            instance,
            activation: self.activation.clone(),
            config: self.config.clone(),
            foreground: foreground.clone(),
            selection_feedback: self.selection_feedback,
        }
    }

    fn check_before_spawn(&self, foreground: &ForegroundPresentation) -> anyhow::Result<()> {
        // All instance UUIDs have the same wire length. Discard this encoding so
        // only the instance returned by a running owner's probe can receive it.
        let request = self.request(IntentId::new(), foreground);
        protocol::encode(&request)
            .map_err(|error| self.encoding_failure(DeliveryTarget::Discovering, error))?;
        Ok(())
    }

    fn encoding_failure(&self, target: DeliveryTarget, error: EncodeError) -> anyhow::Error {
        tracing::warn!(
            event = "activation.request_encoding_failed",
            intent = ?activation_id(self.activation),
            ?target,
            ?error,
        );
        error.into()
    }
}

#[derive(Clone, Copy, Debug)]
enum DeliveryTarget {
    Discovering,
    Ready(IntentId),
    Unconfirmed(IntentId),
}

impl DeliveryTarget {
    const fn instance(self) -> Option<IntentId> {
        match self {
            Self::Discovering => None,
            Self::Ready(instance) | Self::Unconfirmed(instance) => Some(instance),
        }
    }
}

fn handle_exchange_failure<T: Transport>(
    transport: &T,
    pending: &mut PendingActivation<'_>,
    foreground: &mut ForegroundPresentation,
    launch: OwnerLaunch<'_>,
    failure: ExchangeFailure,
    state: &mut DeliverySession<T::Process>,
) -> Result<(), DeliveryError> {
    let activation = pending.activation;
    let error = match failure {
        ExchangeFailure::Encode(error) => {
            return Err(pending.failure(pending.encoding_failure(pending.target, error)));
        }
        ExchangeFailure::NotConnected(error) => error,
        ExchangeFailure::DeliveryUncertain(error) => {
            if let DeliveryTarget::Ready(instance) = pending.target {
                pending.target = DeliveryTarget::Unconfirmed(instance);
            }
            error
        }
    };
    tracing::debug!(
        event = "activation.reconnecting",
        %error,
        intent = ?activation_id(activation),
        target = ?pending.target
    );
    let Some(owner) = transport.elect().map_err(|error| pending.failure(error))? else {
        return Ok(());
    };
    drop(owner);
    if matches!(pending.target, DeliveryTarget::Unconfirmed(_)) {
        return Err(pending.owner_ended(DeliveryFailure::Exited));
    }
    launch_owner(transport, pending, foreground, launch, state).map_err(DeliveryError::NotSubmitted)
}

fn launch_owner<T: Transport>(
    transport: &T,
    pending: &mut PendingActivation<'_>,
    foreground: &mut ForegroundPresentation,
    launch: OwnerLaunch<'_>,
    state: &mut DeliverySession<T::Process>,
) -> anyhow::Result<()> {
    let activation = pending.activation;
    if let Some(process) = state.child.as_mut()
        && let Some(outcome) = process.poll_exit()?
    {
        state.child = None;
        tracing::warn!(
            event = "activation.owner_exited_before_ready",
            intent = ?activation_id(activation),
            attempt = state.launches,
            ?outcome,
            retry = outcome.permits_retry() && state.launches < MAX_OWNER_LAUNCHES
        );
        anyhow::ensure!(
            outcome.permits_retry(),
            "WindShare exited before becoming ready ({outcome}). Check the desktop log and retry."
        );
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
        let after_spawn = transport.foreground_after_spawn();
        pending.check_before_spawn(&after_spawn)?;
        state.child = Some(transport.spawn_owner(launch, foreground.token())?);
        *foreground = after_spawn;
        state.launches += 1;
        tracing::info!(
            event = "activation.owner_launched",
            intent = ?activation_id(activation),
            foreground = foreground.mode_label(),
            compact = launch.compact,
            attempt = state.launches
        );
    }
    pending.target = DeliveryTarget::Discovering;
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

#[cfg(test)]
#[path = "delivery_tests.rs"]
mod tests;
