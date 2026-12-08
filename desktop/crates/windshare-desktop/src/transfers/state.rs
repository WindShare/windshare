use crate::{
    localization::Text,
    model::{Transfer, TransferState},
};
use windshare_host::{
    ReceiveContentPath, ReceiveContinuation, ReceiveTransfer, ReceiveTransferState,
};
use windshare_ui::Tone;

#[cfg(test)]
#[path = "state_tests.rs"]
mod tests;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum TransferFilter {
    #[default]
    All,
    Active,
    Pending,
    Completed,
}

impl TransferFilter {
    pub const ALL: [Self; 4] = [Self::All, Self::Active, Self::Pending, Self::Completed];

    pub const fn label(self) -> Text {
        match self {
            Self::All => Text::All,
            Self::Active => Text::TransfersActive,
            Self::Pending => Text::TransfersPending,
            Self::Completed => Text::Complete,
        }
    }

    pub const fn matches_section(self, section: TransferSection) -> bool {
        match self {
            Self::All => true,
            Self::Active => matches!(section, TransferSection::Active),
            Self::Pending => matches!(section, TransferSection::Pending),
            Self::Completed => matches!(section, TransferSection::Completed),
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TransferSection {
    Active,
    Pending,
    Completed,
}

impl TransferSection {
    pub const ORDER: [Self; 3] = [Self::Active, Self::Pending, Self::Completed];

    pub const fn title(self) -> Text {
        match self {
            Self::Active => Text::TransfersSectionActive,
            Self::Pending => Text::TransfersSectionPending,
            Self::Completed => Text::TransfersSectionCompleted,
        }
    }

    pub const fn dot_tone(self) -> Tone {
        match self {
            Self::Active => Tone::Lavender,
            Self::Pending => Tone::Peach,
            Self::Completed => Tone::Mint,
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct TransferCounts {
    pub total: usize,
    pub active: usize,
    pub pending: usize,
    pub completed: usize,
    pub clearable_completed: usize,
}

impl TransferCounts {
    pub fn from_receives(receives: &[ReceiveTransfer]) -> Self {
        let mut counts = Self::default();
        for item in receives {
            counts.total += 1;
            match classify_receive(item) {
                TransferSection::Active => counts.active += 1,
                TransferSection::Pending => counts.pending += 1,
                TransferSection::Completed => {
                    counts.completed += 1;
                    if item.is_clearable_completed() {
                        counts.clearable_completed += 1;
                    }
                }
            }
        }
        counts
    }

    pub fn from_preview(transfers: &[Transfer]) -> Self {
        let mut counts = Self::default();
        for item in transfers {
            counts.total += 1;
            match classify_preview(item) {
                TransferSection::Active => counts.active += 1,
                TransferSection::Pending => counts.pending += 1,
                TransferSection::Completed => counts.completed += 1,
            }
        }
        counts
    }

    pub const fn count_for(self, filter: TransferFilter) -> usize {
        match filter {
            TransferFilter::All => self.total,
            TransferFilter::Active => self.active,
            TransferFilter::Pending => self.pending,
            TransferFilter::Completed => self.completed,
        }
    }

    pub const fn distinct_sections(self) -> usize {
        (self.active > 0) as usize + (self.pending > 0) as usize + (self.completed > 0) as usize
    }

    pub const fn show_filters(self) -> bool {
        self.distinct_sections() >= 2
    }

    pub const fn effective_filter(self, selected: TransferFilter) -> TransferFilter {
        if self.show_filters() {
            selected
        } else {
            TransferFilter::All
        }
    }
}

pub const fn classify_receive(transfer: &ReceiveTransfer) -> TransferSection {
    if transfer.is_active() {
        TransferSection::Active
    } else if matches!(transfer.state, ReceiveTransferState::Completed) {
        TransferSection::Completed
    } else {
        TransferSection::Pending
    }
}

pub const fn classify_preview(transfer: &Transfer) -> TransferSection {
    match transfer.state {
        TransferState::Running => TransferSection::Active,
        TransferState::Paused => TransferSection::Pending,
        TransferState::Complete => TransferSection::Completed,
    }
}

pub fn partition_receives(
    receives: &[ReceiveTransfer],
    filter: TransferFilter,
) -> Vec<(TransferSection, Vec<&ReceiveTransfer>)> {
    let mut groups = Vec::new();
    for section in TransferSection::ORDER {
        if !filter.matches_section(section) {
            continue;
        }
        let items: Vec<&ReceiveTransfer> = receives
            .iter()
            .filter(|item| classify_receive(item) == section)
            .collect();
        if !items.is_empty() {
            groups.push((section, items));
        }
    }
    groups
}

pub fn partition_preview_transfers(
    transfers: &[Transfer],
    filter: TransferFilter,
) -> Vec<(TransferSection, Vec<(usize, &Transfer)>)> {
    let mut groups = Vec::new();
    for section in TransferSection::ORDER {
        if !filter.matches_section(section) {
            continue;
        }
        let items: Vec<(usize, &Transfer)> = transfers
            .iter()
            .enumerate()
            .filter(|(_, item)| classify_preview(item) == section)
            .collect();
        if !items.is_empty() {
            groups.push((section, items));
        }
    }
    groups
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct ActiveReceiveSummary {
    pub count: usize,
    pub bytes_per_second: u64,
}

/// Tracks which transfer row currently has its details drawer open.
///
/// The drawer has no collapse toggle once `ReceiveTransfer::has_details` turns
/// `false`, so visibility, toggle admission, and host-update pruning all enforce
/// that only an existing transfer with details can stay expanded.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct TransferDetailsExpansion {
    operation_id: Option<String>,
}

impl TransferDetailsExpansion {
    pub fn is_expanded(&self, transfer: &ReceiveTransfer) -> bool {
        transfer.has_details()
            && self.operation_id.as_deref() == Some(transfer.operation_id.as_str())
    }

    pub fn toggle(&mut self, operation_id: &str, receives: &[ReceiveTransfer]) {
        if self.operation_id.as_deref() == Some(operation_id) {
            self.operation_id = None;
        } else if receives
            .iter()
            .any(|transfer| transfer.operation_id == operation_id && transfer.has_details())
        {
            self.operation_id = Some(operation_id.to_owned());
        }
    }

    pub fn prune(&mut self, receives: &[ReceiveTransfer]) -> Option<String> {
        let id = self.operation_id.as_deref()?;
        if receives
            .iter()
            .any(|transfer| transfer.operation_id == id && transfer.has_details())
        {
            return None;
        }
        self.operation_id.take()
    }
}

pub fn summarize_active_receives(receives: &[ReceiveTransfer]) -> Option<ActiveReceiveSummary> {
    let mut count = 0usize;
    let mut bytes_per_second = 0u64;
    for transfer in receives {
        if transfer.is_active() {
            count += 1;
            if transfer.state == ReceiveTransferState::Downloading {
                bytes_per_second = bytes_per_second.saturating_add(transfer.bytes_per_second);
            }
        }
    }
    (count > 0).then_some(ActiveReceiveSummary {
        count,
        bytes_per_second,
    })
}

#[derive(Clone, Copy, Debug)]
pub struct TransferStatusPresentation {
    pub caption: Option<Text>,
    pub route: Option<ReceiveContentPath>,
    pub status_badge: Option<(Text, Tone)>,
    pub continuation_badge: Option<(Text, Tone)>,
}

/// Chooses the discard button tooltip/label for transfers that still own
/// on-disk scratch state (`can_discard == true`). Uncontinuable records whose
/// checkpoints already auto-retired use `can_dismiss` instead, so any
/// remaining discard action genuinely removes or retries cleanup of disk data.
pub fn discard_action_tooltip(transfer: &ReceiveTransfer) -> Text {
    if transfer.is_cleanup_pending() {
        Text::RetryCleanup
    } else {
        Text::DiscardPartial
    }
}

/// Derives non-overlapping status text and badges so attention states
/// (`cleanup_pending`, `needs_attention`) never render duplicated labels.
pub fn transfer_status_presentation(transfer: &ReceiveTransfer) -> TransferStatusPresentation {
    let route = transfer
        .is_active()
        .then_some(transfer.content_path)
        .flatten();

    if transfer.external_running {
        return TransferStatusPresentation {
            caption: Some(Text::RunningElsewhere),
            route: None,
            status_badge: None,
            continuation_badge: None,
        };
    }

    let inactive_non_completed =
        !transfer.is_active() && transfer.state != ReceiveTransferState::Completed;
    let status_badge = if transfer.is_cleanup_pending() {
        Some((Text::NeedsCleanup, Tone::Peach))
    } else if !transfer.attention.is_empty() {
        Some((Text::NeedsAttention, Tone::Rose))
    } else {
        None
    };
    let continuation_badge = if inactive_non_completed {
        match transfer.continuation {
            ReceiveContinuation::ShareStopped => Some((Text::ShareEnded, Tone::Neutral)),
            ReceiveContinuation::SourceChanged => {
                // Keep link-exhaustion visible alongside cleanup/attention badges,
                // demoting tone to Neutral so two warm status pills do not compete.
                let tone = if status_badge.is_some() {
                    Tone::Neutral
                } else {
                    Tone::Peach
                };
                Some((Text::NewLinkNeeded, tone))
            }
            ReceiveContinuation::Ready | ReceiveContinuation::ReopenNeeded => None,
        }
    } else {
        None
    };

    if status_badge.is_some() {
        return TransferStatusPresentation {
            caption: None,
            route: None,
            status_badge,
            continuation_badge,
        };
    }
    if transfer.continuation.needs_reopen() && !transfer.is_active() {
        return TransferStatusPresentation {
            caption: Some(Text::OpenLinkToResume),
            route: None,
            status_badge: None,
            continuation_badge: None,
        };
    }
    let caption = match transfer.state {
        ReceiveTransferState::Preparing => Text::PreparingDownload,
        ReceiveTransferState::Downloading => Text::Transferring,
        ReceiveTransferState::Reconnecting => Text::Reconnecting,
        ReceiveTransferState::Pausing => Text::Pausing,
        ReceiveTransferState::Paused if transfer.continuation.cannot_continue_on_link() => {
            if transfer.published_files > 0 && transfer.error.is_none() {
                Text::PartialTransfer
            } else {
                Text::TransferFailed
            }
        }
        ReceiveTransferState::Paused => Text::Paused,
        ReceiveTransferState::Completed => Text::Complete,
        ReceiveTransferState::Partial => Text::PartialTransfer,
        ReceiveTransferState::Failed => Text::TransferFailed,
        ReceiveTransferState::Cancelled => Text::TransferCancelled,
    };
    TransferStatusPresentation {
        caption: Some(caption),
        route,
        status_badge: None,
        continuation_badge,
    }
}
