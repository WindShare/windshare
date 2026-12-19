use super::{ReceiveTransfer, ReceiveTransferState};

impl ReceiveTransfer {
    /// True when a Transfers list row should display a live or paused progress bar.
    /// Uncontinuable transfers (`ShareStopped`, `SourceChanged`) can never resume,
    /// so they never present a frozen/paused bar.
    pub const fn shows_row_progress_bar(&self) -> bool {
        self.is_active()
            || (matches!(self.state, ReceiveTransferState::Paused)
                && !self.continuation.cannot_continue_on_link())
    }

    pub const fn display_bytes(&self) -> u64 {
        self.completed_bytes
            .saturating_add(self.pending_resume_bytes)
    }

    /// Unchecked history can overstate or understate the remaining network work.
    pub const fn remaining_transfer_bytes(&self) -> Option<u64> {
        if self.discovery_complete && self.counters_exact && self.pending_resume_bytes == 0 {
            self.discovered_bytes.checked_sub(self.completed_bytes)
        } else {
            None
        }
    }

    #[allow(clippy::cast_precision_loss, clippy::cast_possible_truncation)]
    pub fn progress_fraction(&self) -> Option<f32> {
        if self.state == ReceiveTransferState::Completed {
            return Some(1.0);
        }
        // Uncontinuable transfers (ShareStopped, SourceChanged) can no longer
        // advance toward completion; suppress percentages and bar fills so
        // retired checkpoints never animate backward or display a dead 0%.
        if self.continuation.cannot_continue_on_link() {
            return None;
        }
        // Progressive folder discovery grows discovered_bytes as subdirectories
        // are scanned; suppress percentages until the total is settled so the
        // bar and ETA never jump backwards.
        if !self.discovery_complete || self.discovered_bytes == 0 {
            return None;
        }
        let ratio = (self.display_bytes() as f64 / self.discovered_bytes as f64).clamp(0.0, 1.0);
        Some(ratio as f32)
    }
}
