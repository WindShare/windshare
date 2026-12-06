use std::collections::HashMap;
use windshare_host::{
    Model, ReceiveContinuation, ReceiveRecoveryIntent, ReceiveSession, ReceiveTransfer,
    ReceiveTransferState,
};

#[cfg(test)]
#[path = "transfer_binding_tests.rs"]
mod tests;

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum EntryTransferBadge {
    Downloading,
    Paused { operation_id: String },
    NeedsRedownload { operation_id: String },
    NeedsNewLink { reveal_target: Option<String> },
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
    if transfer.continuation == ReceiveContinuation::SourceChanged
        && transfer.state != ReceiveTransferState::Cancelled
    {
        // Preserve direct access to already-published files in a partially completed
        // directory while still flagging the entry as needing a new link.
        let reveal_target = transfer
            .can_reveal_output()
            .then(|| transfer.reveal_target())
            .filter(|target| !target.is_empty())
            .map(str::to_owned);
        return Some(EntryTransferBadge::NeedsNewLink { reveal_target });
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

const fn badge_priority(badge: &EntryTransferBadge) -> u8 {
    match badge {
        EntryTransferBadge::Downloading => 0,
        EntryTransferBadge::Paused { .. }
        | EntryTransferBadge::NeedsRedownload { .. }
        | EntryTransferBadge::NeedsNewLink { .. } => 1,
        EntryTransferBadge::Downloaded { .. } => 2,
    }
}

fn merge_entry_badge(current: &mut Option<EntryTransferBadge>, candidate: EntryTransferBadge) {
    if current
        .as_ref()
        .is_none_or(|existing| badge_priority(&candidate) < badge_priority(existing))
    {
        *current = Some(candidate);
    }
}

/// Derives an entry's transfer badge directly from host-authoritative transfers and
/// in-flight launch fences so state survives link reopens, dedup, and command rejections.
pub fn host_entry_transfer_badge(
    model: &Model,
    session: &ReceiveSession,
    canonical_path: &str,
) -> Option<EntryTransferBadge> {
    if session.share_instance.is_empty() || canonical_path.is_empty() {
        return None;
    }
    if model.has_pending_receive_start(&session.share_instance, canonical_path) {
        return Some(EntryTransferBadge::Downloading);
    }
    let mut best: Option<EntryTransferBadge> = None;
    for transfer in &model.receives {
        if transfer.share_instance != session.share_instance
            || transfer.target_path != canonical_path
        {
            continue;
        }
        if let Some(badge) = transfer_to_entry_badge(transfer) {
            if matches!(badge, EntryTransferBadge::Downloading) {
                return Some(badge);
            }
            merge_entry_badge(&mut best, badge);
        }
    }
    best
}

/// Builds a single-pass `canonical_path -> EntryTransferBadge` index for the active
/// share instance so rendering `N` explorer rows stays O(N + M) instead of O(N * M).
pub fn host_entry_transfer_badges<'a>(
    model: &'a Model,
    session: &ReceiveSession,
) -> HashMap<&'a str, EntryTransferBadge> {
    if session.share_instance.is_empty()
        || (model.receives.is_empty() && model.pending_receive_starts.is_empty())
    {
        return HashMap::new();
    }
    let mut badges: HashMap<&'a str, EntryTransferBadge> = HashMap::new();
    for target in model.pending_receive_starts.values() {
        if target.share_instance == session.share_instance && !target.target_path.is_empty() {
            badges.insert(target.target_path.as_str(), EntryTransferBadge::Downloading);
        }
    }
    for transfer in &model.receives {
        if transfer.share_instance != session.share_instance || transfer.target_path.is_empty() {
            continue;
        }
        let Some(candidate) = transfer_to_entry_badge(transfer) else {
            continue;
        };
        let path = transfer.target_path.as_str();
        match badges.get_mut(path) {
            Some(existing) if badge_priority(&candidate) < badge_priority(existing) => {
                *existing = candidate;
            }
            Some(_) => {}
            None => {
                badges.insert(path, candidate);
            }
        }
    }
    badges
}

/// Resolves the transfer shown inline on the single-file receive stage.
/// Keeps active, paused, partial, and failed transfers attached in-session even
/// after `share_stopped` or `source_changed` disables recovery, while leaving
/// stale completed history and resumable retained checkpoints (owned by the top
/// resume banner) unattached.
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

/// Reports whether the active single-file share has an in-session transfer settled as
/// `SourceChanged`, proving the sole shared file is no longer readable on this link.
pub fn has_single_file_source_changed_transfer(
    inline_op: Option<&str>,
    model: &Model,
    session: &ReceiveSession,
) -> bool {
    if session.single_file.is_none() {
        return false;
    }
    find_inline_single_file_transfer(inline_op, model, session).is_some_and(|transfer| {
        transfer.continuation == ReceiveContinuation::SourceChanged
            && transfer.state != ReceiveTransferState::Cancelled
    })
}
