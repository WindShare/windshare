use crate::{
    Activation, DispatchAck, DispatchEnvelope, protocol::EncodedMessage, transport::Channel,
};
use std::{
    io,
    process::{Child, ExitStatus},
    time::{Duration, Instant},
};

pub const RECEIPT_TIMEOUT: Duration = Duration::from_secs(5);
pub const REJECT_REAP_GRACE: Duration = Duration::from_millis(250);
const REAP_POLL_INTERVAL: Duration = Duration::from_millis(2);

pub enum SendError {
    /// Dispatcher cooperatively rejected the handoff and is exiting cleanly.
    Rejected(String),
    /// Transport, peer verification, or timeout failure before an explicit reply.
    Transport(anyhow::Error),
}

/// Transfers a shell handoff envelope and waits for explicit acceptance or rejection.
/// # Errors
/// Distinguishes a cooperative [`DispatchAck::Rejected`] from transport failures so
/// callers can let a cleanly exiting dispatcher flush diagnostics before reaping it.
pub fn send<C: Channel>(
    channel: &C,
    envelope: EncodedMessage,
    deadline: Instant,
) -> Result<(), SendError> {
    channel
        .send_encoded(envelope, deadline)
        .map_err(SendError::Transport)?;
    match channel
        .receive::<DispatchAck>(deadline)
        .map_err(SendError::Transport)?
    {
        DispatchAck::Accepted => channel.send(&(), deadline).map_err(SendError::Transport),
        DispatchAck::Rejected(message) => {
            let reason = DispatchAck::normalize_rejection_message(message);
            tracing::warn!(event = "activation.dispatcher_rejected", reason = %reason);
            Err(SendError::Rejected(reason))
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
pub fn receive<C: Channel, F>(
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
        intent.validate()?;
    }
    before_ack()?;
    Ok(envelope)
}

/// Polls a direct child process until it exits or `deadline` elapses.
/// # Errors
/// Returns OS errors from `Child::try_wait`.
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
#[path = "handoff_tests.rs"]
mod tests;
