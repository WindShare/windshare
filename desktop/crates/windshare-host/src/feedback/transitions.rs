use crate::{DiscardPrompt, Model, ReceiveTransfer, ReceiveTransferState};
use std::collections::{HashMap, HashSet};

#[cfg(test)]
#[path = "transitions_tests.rs"]
mod tests;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ReceiveChange<'a> {
    DiscardPrompt(&'a DiscardPrompt),
    Download(DownloadNotice<'a>),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DownloadNotice<'a> {
    Started,
    Completed(&'a str),
    Partial,
    Failed,
}

/// A reconnect snapshot can precede the receipt that identifies its actual row.
/// Only launches outstanding at first sight can claim that outcome.
struct Unconfirmed {
    attempt: u64,
    launches: Vec<u64>,
}

/// One cursor per subscriber. Seeing a terminal row is distinct from having
/// handled its result, even if the subscriber ultimately presents it inline.
#[derive(Default)]
pub struct ReceiveTransitions {
    awaiting: HashMap<String, Unconfirmed>,
}

impl ReceiveTransitions {
    pub fn observe<'a>(
        &mut self,
        previous: &Model,
        current: &'a Model,
        mut report: impl FnMut(&'a ReceiveTransfer, ReceiveChange<'a>),
    ) {
        if previous.session_id != current.session_id {
            self.awaiting.clear();
        }
        let accepted: HashSet<_> = current
            .action_events
            .accepted_downloads_since(&previous.action_events)
            .map(|(_, id)| id)
            .collect();
        let mut awaiting = std::mem::take(&mut self.awaiting);
        for (index, transfer) in current.receives.iter().enumerate() {
            // Progress snapshots normally keep the same order, including long histories.
            let prior = previous
                .receives
                .get(index)
                .filter(|old| old.operation_id == transfer.operation_id)
                .or_else(|| {
                    previous
                        .receives
                        .iter()
                        .find(|old| old.operation_id == transfer.operation_id)
                });
            if let Some(prompt) = &transfer.discard_prompt
                && prior.and_then(|old| old.discard_prompt.as_ref()) != Some(prompt)
            {
                report(transfer, ReceiveChange::DiscardPrompt(prompt));
                continue;
            }
            let id = transfer.operation_id.as_str();
            if let Some(notice) = transfer_notice(prior, transfer, accepted.contains(id)) {
                report(transfer, ReceiveChange::Download(notice));
                continue;
            }
            if let Some((key, early)) = awaiting.remove_entry(id) {
                if early.attempt != transfer.attempt {
                    continue;
                }
                let Some(notice) = outcome(transfer) else {
                    continue;
                };
                if early.confirmed(previous, current, id) {
                    tracing::debug!(
                        event = "desktop.download_result_confirmed",
                        session_id = ?current.session_id, revision = current.revision,
                        transfer_id = id, attempt = transfer.attempt, state = ?transfer.state,
                    );
                    report(transfer, ReceiveChange::Download(notice));
                } else if early
                    .launches
                    .iter()
                    .any(|launch| current.pending_receive_starts.contains_key(launch))
                {
                    self.awaiting.insert(key, early);
                }
            } else if prior.is_none()
                && !current.pending_receive_starts.is_empty()
                && outcome(transfer).is_some()
            {
                self.awaiting.insert(
                    id.to_owned(),
                    Unconfirmed {
                        attempt: transfer.attempt,
                        launches: current.pending_receive_starts.keys().copied().collect(),
                    },
                );
            }
        }
    }
}

impl Unconfirmed {
    fn confirmed(&self, previous: &Model, current: &Model, transfer_id: &str) -> bool {
        current
            .action_events
            .download_receipts_since(&previous.action_events)
            .any(|(_, id, launch)| id == transfer_id && self.launches.contains(&launch))
    }
}

fn outcome(transfer: &ReceiveTransfer) -> Option<DownloadNotice<'_>> {
    // A refused discard restores the old terminal state while awaiting confirmation.
    if transfer.retained || transfer.external_running || transfer.discard_prompt.is_some() {
        return None;
    }
    match transfer.state {
        ReceiveTransferState::Completed => {
            Some(DownloadNotice::Completed(transfer.reveal_target()))
        }
        ReceiveTransferState::Partial => Some(DownloadNotice::Partial),
        ReceiveTransferState::Failed => Some(DownloadNotice::Failed),
        _ => None,
    }
}

fn transfer_notice<'a>(
    prior: Option<&ReceiveTransfer>,
    transfer: &'a ReceiveTransfer,
    accepted: bool,
) -> Option<DownloadNotice<'a>> {
    let was_active = prior.is_some_and(ReceiveTransfer::is_active);
    if transfer.is_active() {
        return (accepted
            && !was_active
            && !transfer.retained
            && !transfer.external_running
            && transfer.discard_prompt.is_none()
            && transfer.state != ReceiveTransferState::Pausing)
            .then_some(DownloadNotice::Started);
    }
    // A retry may settle between two snapshots, even into the same failure.
    let new_attempt = prior.map_or(accepted, |old| transfer.attempt > old.attempt);
    if was_active || new_attempt {
        outcome(transfer)
    } else {
        None
    }
}
