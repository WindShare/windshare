use windshare_host::{
    Model, ReceiveRecoveryIntent, ReceiveSession, ReceiveTransfer, ReceiveTransferState,
};

#[cfg(test)]
#[path = "transfer_binding_tests.rs"]
mod tests;

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum EntryTransferBadge {
    Downloading,
    Paused { operation_id: String },
    NeedsRedownload { operation_id: String },
    Downloaded { reveal_target: String },
}

pub fn transfer_to_entry_badge(transfer: &ReceiveTransfer) -> Option<EntryTransferBadge> {
    if transfer.is_active() {
        return Some(EntryTransferBadge::Downloading);
    }
    if transfer.state == ReceiveTransferState::Completed {
        return Some(EntryTransferBadge::Downloaded {
            reveal_target: transfer.reveal_target().to_owned(),
        });
    }
    match transfer.recovery_intent() {
        ReceiveRecoveryIntent::Resume if transfer.state == ReceiveTransferState::Paused => {
            Some(EntryTransferBadge::Paused {
                operation_id: transfer.operation_id.clone(),
            })
        }
        ReceiveRecoveryIntent::Redownload | ReceiveRecoveryIntent::RedownloadOrRetry
            if transfer.state != ReceiveTransferState::Cancelled =>
        {
            Some(EntryTransferBadge::NeedsRedownload {
                operation_id: transfer.operation_id.clone(),
            })
        }
        _ => None,
    }
}

/// Derives an entry's transfer badge directly from host-authoritative transfers so
/// state survives link reopens, cross-restart checkpoints, and host-side dedup.
pub fn host_entry_transfer_badge(
    model: &Model,
    session: &ReceiveSession,
    canonical_path: &str,
) -> Option<EntryTransferBadge> {
    if session.share_instance.is_empty() || canonical_path.is_empty() {
        return None;
    }
    let mut actionable: Option<EntryTransferBadge> = None;
    let mut completed: Option<EntryTransferBadge> = None;
    for transfer in &model.receives {
        if transfer.share_instance != session.share_instance
            || transfer.target_path != canonical_path
        {
            continue;
        }
        match transfer_to_entry_badge(transfer) {
            Some(EntryTransferBadge::Downloading) => return Some(EntryTransferBadge::Downloading),
            Some(
                badge @ (EntryTransferBadge::Paused { .. }
                | EntryTransferBadge::NeedsRedownload { .. }),
            ) if actionable.is_none() => {
                actionable = Some(badge);
            }
            Some(badge @ EntryTransferBadge::Downloaded { .. }) if completed.is_none() => {
                completed = Some(badge);
            }
            _ => {}
        }
    }
    actionable.or(completed)
}

/// Resolves the transfer shown inline on the single-file receive stage.
/// Keeps paused/failed transfers attached even after `share_stopped` disables recovery,
/// while avoiding re-attaching stale completed transfers on a fresh link open.
pub fn find_inline_single_file_transfer<'a>(
    inline_op: Option<&str>,
    model: &'a Model,
    session: &ReceiveSession,
) -> Option<&'a ReceiveTransfer> {
    if let Some(op_id) = inline_op
        && let Some(transfer) = model
            .receives
            .iter()
            .find(|transfer| transfer.operation_id == op_id)
    {
        return Some(transfer);
    }
    if session.share_instance.is_empty() {
        return None;
    }
    model
        .receives
        .iter()
        .find(|transfer| {
            transfer.is_active()
                && !transfer.retained
                && transfer.share_instance == session.share_instance
        })
        .or_else(|| {
            model.receives.iter().find(|transfer| {
                !transfer.retained
                    && transfer.share_instance == session.share_instance
                    && !matches!(
                        transfer.state,
                        ReceiveTransferState::Completed | ReceiveTransferState::Cancelled
                    )
            })
        })
}

/// Latches `inline_transfer_op` to the host's authoritative operation ID across link
/// reopens, host-side dedup/retained promotion, and single-tick completions so the
/// inline single-file stage never snaps back to "Receive file" or fires duplicate toasts.
pub fn reconcile_inline_single_file_op(
    current_op: Option<&str>,
    previous: &Model,
    current: &Model,
) -> Option<String> {
    let Some(session) = current.receive_session.as_ref() else {
        return current_op.map(str::to_owned);
    };
    if session.single_file.is_none() || session.share_instance.is_empty() {
        return current_op.map(str::to_owned);
    }
    if let Some(op_id) = current_op
        && current
            .receives
            .iter()
            .any(|transfer| transfer.operation_id == op_id)
    {
        return Some(op_id.to_owned());
    }
    let removed_bound_op = current_op.is_some_and(|op_id| {
        previous
            .receives
            .iter()
            .any(|transfer| transfer.operation_id == op_id)
    });
    if let Some(matched) = find_inline_single_file_transfer(None, current, session) {
        return Some(matched.operation_id.clone());
    }
    let pending_client_op = current_op.is_some() && !removed_bound_op;
    if let Some(just_completed) = current.receives.iter().find(|transfer| {
        !transfer.retained
            && transfer.share_instance == session.share_instance
            && transfer.state == ReceiveTransferState::Completed
            && previous
                .receives
                .iter()
                .find(|old| old.operation_id == transfer.operation_id)
                .map_or(pending_client_op, |old| {
                    old.is_active()
                        || (pending_client_op && old.state != ReceiveTransferState::Completed)
                })
    }) {
        return Some(just_completed.operation_id.clone());
    }
    if removed_bound_op {
        None
    } else {
        current_op.map(str::to_owned)
    }
}
