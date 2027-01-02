use crate::request::{Command, Request};
use crate::{
    Connection, SenderTraceChange, Shared, Snapshot,
    abi::{Endpoint, Host},
};
use anyhow::{Context as _, Result, bail};
use registered_socket::RegisteredSocket;
use serde::Deserialize;
use std::{
    collections::BTreeMap,
    io::ErrorKind,
    net::{SocketAddr, TcpStream},
    sync::{atomic::Ordering, mpsc::Receiver},
    time::{Duration, Instant},
};
use tungstenite::{Message, WebSocket, client::IntoClientRequest};

mod registered_socket;

#[cfg(test)]
#[path = "connection_tests.rs"]
mod tests;

#[cfg(test)]
#[path = "connection_feedback_tests.rs"]
mod feedback_tests;

#[cfg(test)]
#[path = "connection_receive_tests.rs"]
mod receive_tests;

#[cfg(test)]
#[path = "socket_tests.rs"]
mod socket_tests;

const IO_TIMEOUT: Duration = Duration::from_secs(2);
const RETRY_INTERVAL: Duration = Duration::from_millis(500);
pub const MAX_PENDING: usize = 32;

#[derive(Deserialize)]
struct Envelope {
    version: u32,
    #[serde(default)]
    id: String,
    snapshot: Option<Snapshot>,
    pickup_code: Option<String>,
    download_transfer_id: Option<String>,
    receive_blocker: Option<crate::ReceiveBlocker>,
    conflict_page: Option<Vec<crate::ReceiveItemFailure>>,
    relay_recovery: Option<crate::RelayRecovery>,
    error: Option<crate::Failure>,
}

pub fn check_host() -> Result<()> {
    let host = Host::start()?;
    let result = (|| {
        let mut socket = connect(&host.endpoint)?;
        socket.get_ref().set_read_timeout(Some(IO_TIMEOUT))?;
        let initial = socket.read()?.into_text()?;
        let message: Envelope = serde_json::from_str(initial.as_str())?;
        if message
            .snapshot
            .as_ref()
            .is_none_or(|snapshot| snapshot.session_id != host.endpoint.session_id)
        {
            bail!("host session mismatch");
        }
        Ok(())
    })();
    let closed = host.close();
    result.and_then(|()| closed.map_err(Into::into))
}

fn connect(endpoint: &Endpoint) -> Result<WebSocket<TcpStream>> {
    let address: SocketAddr = endpoint.address.parse()?;
    let stream = TcpStream::connect_timeout(&address, IO_TIMEOUT)?;
    stream.set_read_timeout(Some(IO_TIMEOUT))?;
    stream.set_write_timeout(Some(IO_TIMEOUT))?;
    let mut request = format!("ws://{}/control", endpoint.address).into_client_request()?;
    request.headers_mut().insert(
        "Authorization",
        format!("Bearer {}", endpoint.token).parse()?,
    );
    let (socket, _) = tungstenite::client(request, stream)?;
    Ok(socket)
}

pub fn run(shared: &Shared, commands: &Receiver<Command>) -> Result<(), crate::HostFailure> {
    let host = Host::start().context("start local engine host")?;
    publish_host_endpoint(shared, &host.endpoint);
    let mut sequence = 0_u64;
    let mut pending = BTreeMap::new();
    while !shared.closing.load(Ordering::Acquire) {
        let result = connection_loop(
            &host.endpoint,
            shared,
            commands,
            &mut pending,
            &mut sequence,
        );
        if shared.closing.load(Ordering::Acquire) {
            break;
        }
        let error = result
            .err()
            .map_or_else(|| "control connection closed".into(), |e| format!("{e:#}"));
        shared.update(|draft| draft.set_connection(Connection::Reconnecting(error.clone())));
        tracing::warn!(event = "desktop.control_reconnecting", session_id = %host.endpoint.session_id, %error);
        shared
            .wake
            .wait(&mut polling::Events::new(), Some(RETRY_INTERVAL))
            .context("waiting for host reconnection")?;
    }
    shutdown_host(shared, host)
}

fn publish_host_endpoint(shared: &Shared, endpoint: &Endpoint) {
    *shared.endpoint.lock().expect("endpoint lock") = Some(endpoint.clone());
    tracing::info!(
        event = "desktop.host_started",
        session_id = %endpoint.session_id,
        log_directory = %endpoint.log_directory
    );
    shared.update(|draft| {
        let session_id = Some(endpoint.session_id.clone());
        let log_directory =
            (!endpoint.log_directory.is_empty()).then(|| endpoint.log_directory.as_str().into());
        if draft.read().session_id != session_id || draft.read().log_directory != log_directory {
            let model = draft.write();
            model.session_id = session_id;
            model.log_directory = log_directory;
        }
    });
}

fn shutdown_host(shared: &Shared, host: Host) -> Result<(), crate::HostFailure> {
    *shared.endpoint.lock().expect("endpoint lock") = None;
    shared.update(|draft| draft.set_connection(Connection::Closing));
    let session_id = host.endpoint.session_id.clone();
    let started = Instant::now();
    tracing::info!(event = "desktop.host_shutdown_started", %session_id);
    let result = host.close();
    tracing::info!(
        event = "desktop.host_joined",
        %session_id,
        elapsed_ms = started.elapsed().as_millis(),
        success = result.is_ok()
    );
    result
}

fn connection_loop(
    endpoint: &Endpoint,
    shared: &Shared,
    commands: &Receiver<Command>,
    pending: &mut BTreeMap<u64, Request>,
    sequence: &mut u64,
) -> Result<()> {
    let socket = connect(endpoint)?;
    socket.get_ref().set_read_timeout(None)?;
    socket.get_ref().set_write_timeout(None)?;
    socket.get_ref().set_nonblocking(true)?;
    let mut socket = RegisteredSocket::new(socket, &shared.wake, &endpoint.session_id)?;
    let result = pump(endpoint, shared, commands, pending, sequence, &mut socket);
    let removed = socket.close();
    result.and_then(|()| removed.map_err(Into::into))
}

fn pump(
    endpoint: &Endpoint,
    shared: &Shared,
    commands: &Receiver<Command>,
    pending: &mut BTreeMap<u64, Request>,
    sequence: &mut u64,
    socket: &mut RegisteredSocket<'_>,
) -> Result<()> {
    // Visibility is owned by each socket. Replay only application commands.
    pending.retain(|_, request| {
        !matches!(request.command, Command::SetAccountView { .. })
            && !request.command.abandoned_pickup_read()
    });
    for command in pending.values() {
        send(socket, command)?;
    }
    shared.update(|draft| draft.set_connection(Connection::Connected));
    let mut visible = false;
    while !shared.closing.load(Ordering::Acquire) {
        while pending.len() < MAX_PENDING {
            let desired = shared.account_view_visible.load(Ordering::Acquire);
            let command = if desired != visible {
                visible = desired;
                Command::SetAccountView {
                    account_view_visible: visible,
                }
            } else if let Ok(command) = commands.try_recv() {
                command
            } else {
                break;
            };
            if command.abandoned_pickup_read() {
                continue;
            }
            *sequence += 1;
            let request = Request {
                id: sequence.to_string(),
                command,
            };
            request.log_submission(&endpoint.session_id);
            // Numeric ordering preserves command order when reconnecting after
            // the tenth request; a lost reply reuses the original operation.
            pending.insert(*sequence, request);
            send(socket, &pending[sequence])?;
        }
        let pending_before_read = pending.len();
        loop {
            match socket.read() {
                Ok(Message::Text(text)) => receive(shared, pending, text.as_str())?,
                Ok(Message::Close(_)) => bail!("host closed control connection"),
                Ok(_) => {}
                Err(error) if would_block(&error) => break,
                Err(error) => return Err(error.into()),
            }
        }
        let writable = match socket.flush() {
            Ok(()) => false,
            Err(error) if would_block(&error) => true,
            Err(error) => return Err(error.into()),
        };
        socket.rearm(writable)?;
        if pending.len() < pending_before_read {
            continue;
        }
        if !shared.closing.load(Ordering::Acquire) {
            shared.wake.wait(&mut polling::Events::new(), None)?;
        }
    }
    // HostStop owns closing sockets; waiting for a close handshake here would
    // add a second shutdown authority and delay joining the engine.
    Ok(())
}

fn would_block(error: &tungstenite::Error) -> bool {
    matches!(error, tungstenite::Error::Io(error) if error.kind() == ErrorKind::WouldBlock)
}

fn send(socket: &mut RegisteredSocket<'_>, request: &Request) -> Result<()> {
    match socket.send(Message::Text(serde_json::to_string(request)?.into())) {
        // Tungstenite retains an accepted frame until the next writable event.
        Ok(()) => Ok(()),
        Err(error) if would_block(&error) => Ok(()),
        Err(error) => Err(error.into()),
    }
}

fn receive(shared: &Shared, pending: &mut BTreeMap<u64, Request>, text: &str) -> Result<()> {
    let mut message: Envelope = serde_json::from_str(text)?;
    if message.version != 1 {
        bail!("unsupported host control protocol");
    }
    let acknowledged = message
        .id
        .parse::<u64>()
        .ok()
        .and_then(|id| pending.remove(&id));
    // Request-scoped results must not overwrite the current setup or produce
    // a shared model update. Dropping the sender communicates failure.
    match acknowledged.as_ref().map(|request| &request.command) {
        Some(Command::Pickup { pickup, reply, .. }) => {
            let response = crate::PickupReply::from_host(
                *pickup,
                message.pickup_code.take(),
                message.error.as_ref(),
            );
            if !matches!(pickup, crate::PickupAction::Read { .. }) && message.snapshot.is_some() {
                shared.update(|draft| apply_reply(draft, None, message));
            }
            let _ = reply.try_send(response);
            return Ok(());
        }
        Some(Command::ReceiveConflictPage { reply, .. }) => {
            if message.error.is_none()
                && let Some(items) = message.conflict_page
                && !items.is_empty()
            {
                let _ = reply.try_send(items);
            }
            return Ok(());
        }
        Some(Command::RelayRecovery { reply }) => {
            if message.error.is_none()
                && let Some(view) = message.relay_recovery
            {
                let _ = reply.try_send(view);
            }
            return Ok(());
        }
        Some(Command::RetryRelayRevocations { reply, .. }) => {
            if message.error.is_none() {
                let _ = reply.try_send(());
            }
            return Ok(());
        }
        _ => {}
    }
    if acknowledged.is_none() && message.error.is_none() && message.snapshot.is_none() {
        return Ok(());
    }
    shared.update(|draft| {
        apply_reply(draft, acknowledged.map(|request| request.command), message);
    });
    Ok(())
}

fn apply_reply(draft: &mut crate::ModelDraft<'_>, command: Option<Command>, message: Envelope) {
    let mut cancel_acknowledged = None;
    let mut guest_acknowledged = None;
    let stop_acknowledged = message.error.is_none()
        && matches!(command, Some(Command::Stop { .. } | Command::Cancel { .. }));
    let pending_receive_id = command.as_ref().and_then(Command::pending_receive_id);
    // A reply can settle feedback even when no snapshot revision changed.
    if message.error.is_none()
        && let Some(request) = &command
    {
        let ack = match (request, message.download_transfer_id) {
            (Command::ReceiveDownload { pending_id, .. }, Some(transfer_id)) => {
                crate::ActionAck::Download {
                    pending_id: *pending_id,
                    transfer_id,
                }
            }
            (Command::ReceiveRedownload { .. }, _) => crate::ActionAck::Redownload {
                request_id: message.id,
            },
            _ => crate::ActionAck::Accepted,
        };
        draft.settle_feedback(request.feedback_route(), Ok(ack));
    }
    if matches!(command, Some(Command::SetSenderTrace { .. })) {
        let next = if message.error.is_some() {
            SenderTraceChange::Failed
        } else {
            SenderTraceChange::Idle
        };
        if draft.read().sender_trace_change != next {
            draft.write().sender_trace_change = next;
        }
    } else if let Some(error) = message.error {
        apply_command_error(draft, command, error, message.receive_blocker);
    } else if let Some(
        Command::ReceiveOpen { pending_id, .. } | Command::ReceiveRetrySession { pending_id, .. },
    ) = &command
    {
        settle_receive_open_reply(draft, *pending_id);
    } else if let Some(Command::CancelSetup { setup_id }) = &command
        && let crate::SetupRequest::Pending {
            id,
            operation_id,
            kind:
                crate::SetupRequestKind::Cancel {
                    acknowledged: false,
                },
        } = &draft.read().setup_request
        && id == setup_id
    {
        let operation_id = operation_id.clone();
        draft.write().setup_request = crate::SetupRequest::Pending {
            id: setup_id.clone(),
            operation_id,
            kind: crate::SetupRequestKind::Cancel { acknowledged: true },
        };
        cancel_acknowledged = Some(setup_id.clone());
    } else if let Some(Command::GuestSetup { setup_id }) = &command
        && matches!(
            &draft.read().setup_request,
            crate::SetupRequest::Pending {
                id,
                kind: crate::SetupRequestKind::Guest,
                ..
            } if id == setup_id
        )
    {
        guest_acknowledged = Some(setup_id.clone());
    }
    if let Some(snapshot) = message.snapshot {
        if draft.read().accepts_snapshot(&snapshot) {
            let model = draft.write();
            model.reconcile(snapshot);
            if let Some(id) = pending_receive_id {
                model.pending_receive_starts.remove(&id);
            }
            return;
        }
        if draft.read().matches_session(&snapshot) {
            settle_unchanged_setup_reply(
                draft,
                cancel_acknowledged.as_deref(),
                guest_acknowledged.as_deref(),
            );
            if stop_acknowledged && !draft.read().stopping_operations.is_empty() {
                draft.write().prune_stopping_operations();
            }
        }
    }
    if let Some(id) = pending_receive_id
        && draft.read().pending_receive_starts.contains_key(&id)
    {
        // Once the host acknowledges this request ID, release its local fence even
        // when revision did not advance or no snapshot was attached so unfinished
        // work cannot stick.
        draft.write().pending_receive_starts.remove(&id);
    }
}

fn settle_unchanged_setup_reply(
    draft: &mut crate::ModelDraft<'_>,
    cancel_acknowledged: Option<&str>,
    guest_acknowledged: Option<&str>,
) {
    if let Some(setup_id) = cancel_acknowledged {
        // An idempotent CancelSetup reply can echo the current revision after
        // the setup already reached a terminal state or was superseded.
        let model = draft.write();
        model.reconcile_setup_request();
        tracing::debug!(
            event = "desktop.setup_cancel_settled_on_reply",
            session_id = ?model.session_id,
            setup_id = %setup_id,
            revision = model.revision,
            setup_state = model.setup.state_name(),
            pending = model.setup_pending(),
        );
    } else if let Some(setup_id) = guest_acknowledged {
        // An idempotent GuestSetup reply can echo the current revision after
        // the setup already switched to guest access, settled, or was superseded.
        let model = draft.write();
        model.setup_request = crate::SetupRequest::Idle;
        tracing::debug!(
            event = "desktop.setup_guest_settled_on_reply",
            session_id = ?model.session_id,
            setup_id = %setup_id,
            revision = model.revision,
            setup_state = model.setup.state_name(),
            pending = model.setup_pending(),
        );
    }
}

fn apply_command_error(
    draft: &mut crate::ModelDraft<'_>,
    command: Option<Command>,
    error: crate::Failure,
    blocker: Option<crate::ReceiveBlocker>,
) {
    let Some(command) = command else {
        // Replayed or unsolicited frames have no user action to attribute a new event to.
        tracing::warn!(event = "desktop.unmatched_command_error", session_id = ?draft.read().session_id, code = %error.code);
        return;
    };
    // Only the matching pending request may release its form, even when
    // unrelated refreshes fail or snapshots coalesce.
    match command {
        Command::Create { operation_id, .. } | Command::Repeat { operation_id, .. } => {
            if draft.read().can_reject(&operation_id, &error) {
                draft.write().reject(&operation_id, error);
            }
        }
        Command::RedeemSupershareCode {
            operation_id,
            supershare,
        } => reject_supershare_redemption(draft, &operation_id, &supershare, &error),
        Command::Account { operation_id, .. } => {
            if let crate::AccountRequest::Pending { id, action } = &draft.read().account_request
                && id == &operation_id
            {
                draft.write().account_request = crate::AccountRequest::Rejected {
                    id: operation_id,
                    action: *action,
                    error: error.into(),
                };
            }
        }
        Command::Configure { setup, .. } => {
            reject_setup_request(draft, setup.id, error, |_| true);
        }
        Command::GuestSetup { setup_id } => {
            reject_setup_request(draft, setup_id, error, |kind| {
                matches!(kind, crate::SetupRequestKind::Guest)
            });
        }
        Command::CancelSetup { setup_id } => {
            reject_setup_request(draft, setup_id, error, |_| true);
        }
        Command::ReceiveOpen { pending_id, .. }
        | Command::ReceiveRetrySession { pending_id, .. } => {
            settle_receive_open_error(draft, pending_id, error);
        }
        _ => {
            release_rejected_fences(draft, &command, &error);
            draft.settle_feedback(
                command.feedback_route(),
                Err(crate::ActionRejection::new(error, blocker)),
            );
        }
    }
}

fn reject_supershare_redemption(
    draft: &mut crate::ModelDraft<'_>,
    operation_id: &str,
    supershare: &crate::supershare::SuperShareInput,
    error: &crate::Failure,
) {
    let model = draft.read();
    let pending = model.supershare_request.pending_id() == Some(operation_id);
    let reason = sanitize_redemption_rejection(&error.message, supershare);
    tracing::warn!(
        event = "desktop.supershare_redeem_rejected",
        session_id = ?model.session_id,
        operation_id = %operation_id,
        error_code = %error.code,
        reason,
        pending,
    );
    if pending {
        draft.write().supershare_request.fail(operation_id);
    }
}

fn reject_setup_request(
    draft: &mut crate::ModelDraft<'_>,
    setup_id: String,
    error: crate::Failure,
    kind_matches: impl FnOnce(&crate::SetupRequestKind) -> bool,
) {
    if matches!(
        &draft.read().setup_request,
        crate::SetupRequest::Pending { id, kind, .. } if id == &setup_id && kind_matches(kind)
    ) {
        draft.write().setup_request = crate::SetupRequest::Rejected {
            id: setup_id,
            error,
        };
    }
}

fn release_rejected_fences(
    draft: &mut crate::ModelDraft<'_>,
    command: &Command,
    error: &crate::Failure,
) {
    match command {
        Command::Cancel { operation_id } => {
            clear_rejected_stop_fence(draft, operation_id, None, error);
        }
        Command::Stop {
            operation_id,
            task_id,
        } => clear_rejected_stop_fence(draft, operation_id, Some(task_id), error),
        Command::ReceiveDownload {
            operation_id,
            pending_id,
            ..
        } => clear_rejected_receive_fence(
            draft,
            "receive_download",
            operation_id,
            *pending_id,
            error,
        ),
        Command::ReceiveResume {
            launch, pending_id, ..
        } => {
            clear_rejected_receive_fence(
                draft,
                "receive_resume",
                &launch.transfer_id,
                *pending_id,
                error,
            );
        }
        Command::ReceiveRedownload {
            launch, pending_id, ..
        } => clear_rejected_receive_fence(
            draft,
            "receive_redownload",
            &launch.transfer_id,
            *pending_id,
            error,
        ),
        _ => {}
    }
}

fn settle_receive_open_reply(draft: &mut crate::ModelDraft<'_>, pending_id: u64) {
    if draft
        .read()
        .receive_open_request
        .matches_pending(pending_id)
    {
        draft
            .write()
            .receive_open_request
            .settle_success(pending_id);
    } else {
        tracing::debug!(
            event = "desktop.receive_open_stale_reply_ignored",
            session_id = ?draft.read().session_id,
            pending_id,
            active_pending_id = draft.read().receive_open_request.pending_id(),
        );
    }
}

fn settle_receive_open_error(
    draft: &mut crate::ModelDraft<'_>,
    pending_id: u64,
    error: crate::Failure,
) {
    if draft
        .read()
        .receive_open_request
        .matches_pending(pending_id)
    {
        draft
            .write()
            .receive_open_request
            .settle_failure(pending_id, error);
    } else {
        tracing::debug!(
            event = "desktop.receive_open_stale_error_ignored",
            session_id = ?draft.read().session_id,
            pending_id,
            active_pending_id = draft.read().receive_open_request.pending_id(),
            error_code = %error.code,
        );
    }
}

fn clear_rejected_receive_fence(
    draft: &mut crate::ModelDraft<'_>,
    command: &'static str,
    operation_id: &str,
    pending_id: u64,
    error: &crate::Failure,
) {
    let cleared_fence = draft
        .read()
        .pending_receive_starts
        .contains_key(&pending_id)
        && {
            draft.write().pending_receive_starts.remove(&pending_id);
            true
        };
    if cleared_fence {
        // Never log target_path here: user filenames stay out of host control logs.
        tracing::warn!(
            event = "desktop.receive_start_rejected",
            session_id = ?draft.read().session_id,
            command,
            %operation_id,
            error_code = %error.code,
            cleared_fence,
        );
    }
}

fn clear_rejected_stop_fence(
    draft: &mut crate::ModelDraft<'_>,
    operation_id: &str,
    task_id: Option<&str>,
    error: &crate::Failure,
) {
    let cleared_fence = draft.read().stopping_operations.contains(operation_id);
    if cleared_fence {
        draft.write().clear_operation_stopping(operation_id);
    }
    tracing::warn!(
        event = "desktop.share_stop_rejected",
        session_id = ?draft.read().session_id,
        %operation_id,
        task_id,
        error_code = %error.code,
        cleared_fence,
    );
}

fn sanitize_redemption_rejection<'a>(
    message: &'a str,
    input: &crate::supershare::SuperShareInput,
) -> &'a str {
    // Defense in depth: never let an unexpected host message echo the bearer code
    // or replay key into local support logs.
    if (!input.code.is_empty() && message.contains(&input.code))
        || (!input.idempotency_key.is_empty() && message.contains(&input.idempotency_key))
    {
        return "redacted";
    }
    message
}
