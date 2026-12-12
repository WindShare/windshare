use crate::{
    Activation, ActivationToken, EntrySource, ForegroundPresentation, IntentId, OwnerLaunch, Phase,
    Reply, Request,
    server::{ExchangeFailure, exchange},
    transport::{OwnerProcess, Transport},
};
use std::time::{Duration, Instant};

const DELIVERY_TIMEOUT: Duration = Duration::from_secs(30);
const RETRY_INTERVAL: Duration = Duration::from_millis(75);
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
        &crate::ConfigRequirement::current()?,
        DELIVERY_TIMEOUT,
        RETRY_INTERVAL,
    )
}

fn deliver_with_options<T: Transport>(
    transport: &T,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
    launch: OwnerLaunch<'_>,
    config: &crate::ConfigRequirement,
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
                config: config.clone(),
                foreground: foreground.clone(),
            });
        let mut retry_after = retry_interval;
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
                // Keep probing during startup so large selections cross IPC only
                // when a window can accept them. Warm owners need no retry delay.
                state.instance = (phase == Phase::Running).then_some(current);
                if phase == Phase::Running && matches!(request, Request::Probe) {
                    continue;
                }
                if phase == Phase::Starting {
                    retry_after = retry_interval.min(STARTING_PROBE_INTERVAL);
                }
            }
            Ok(Reply::Starting | Reply::Closing) => {
                state.instance = None;
                state.may_be_accepted = false;
            }
            Ok(Reply::Rejected { message }) => anyhow::bail!("{message}"),
            Err(failure) => {
                handle_exchange_failure(
                    transport,
                    activation,
                    &mut foreground,
                    launch,
                    &request,
                    failure,
                    &mut state,
                )?;
            }
        }
        std::thread::sleep(retry_after);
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
    launch: OwnerLaunch<'_>,
    request: &Request,
    failure: ExchangeFailure,
    state: &mut DeliveryState<T::Process>,
) -> anyhow::Result<()> {
    let error = match failure {
        ExchangeFailure::Encode(error) => {
            tracing::warn!(
                event = "activation.request_encoding_failed",
                intent = ?activation_id(activation),
                instance = ?state.instance,
                ?error,
            );
            return Err(error.into());
        }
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
        let spawn_token = foreground.token().cloned();
        state.child = Some(transport.spawn_owner(launch, spawn_token.as_ref())?);
        *foreground = transport.foreground_after_spawn();
        state.launches += 1;
        tracing::info!(
            event = "activation.owner_launched",
            intent = ?activation_id(activation),
            foreground = foreground.mode_label(),
            compact = launch.compact,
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

#[cfg(test)]
#[path = "delivery_tests.rs"]
mod tests;
