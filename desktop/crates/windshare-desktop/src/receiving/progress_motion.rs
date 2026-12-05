use std::{
    collections::{HashMap, HashSet},
    time::{Duration, Instant},
};
use windshare_host::{ReceiveTransfer, ReceiveTransferState};
use windshare_ui::{ProgressMotion, smooth_progress_fraction};

#[cfg(test)]
#[path = "progress_motion_tests.rs"]
mod tests;

/// Interpolate determinate bar updates slightly faster than the 250ms engine cadence
/// so consecutive updates glide continuously without lagging far behind reality.
const PROGRESS_STEP_DURATION: Duration = Duration::from_millis(200);
/// Slightly longer sweep when settling to 100% so completion reads as a deliberate finish.
const COMPLETION_SWEEP_DURATION: Duration = Duration::from_millis(260);
/// Minimum steady downloading duration before showing an ETA estimate.
pub const ETA_MIN_DOWNLOAD_DURATION: Duration = Duration::from_millis(2_500);
/// Minimum estimated remaining time before displaying ETA, preventing 1-2s tail flashes.
pub const ETA_MIN_REMAINING_SECS: u64 = 3;
/// Grace delay before revealing the global statusbar receive readout so sub-second
/// local downloads never flash the chrome.
pub const STATUSBAR_REVEAL_DELAY: Duration = Duration::from_millis(400);

const PROGRESS_CHANGE_EPSILON: f32 = 1e-4;

#[derive(Clone, Debug)]
struct TransferMotionEntry {
    indeterminate_since: Instant,
    downloading_since: Option<Instant>,
    motion: Option<ProgressMotion>,
}

/// Owns per-operation progress interpolation clocks and ETA stability state across
/// throttled host snapshots, keeping presentation smooth without mutating domain data.
#[derive(Default)]
pub struct TransferPresentationState {
    entries: HashMap<String, TransferMotionEntry>,
}

impl TransferPresentationState {
    pub fn sync(&mut self, receives: &[ReceiveTransfer], now: Instant) {
        let mut live_ids = HashSet::with_capacity(receives.len());
        for transfer in receives {
            live_ids.insert(transfer.operation_id.as_str());
            let target_fraction = transfer.progress_fraction();
            let entry = self
                .entries
                .entry(transfer.operation_id.clone())
                .or_insert_with(|| TransferMotionEntry {
                    indeterminate_since: now,
                    downloading_since: None,
                    motion: initial_motion(transfer, target_fraction, now),
                });

            if transfer.state == ReceiveTransferState::Downloading && !transfer.external_running {
                entry.downloading_since.get_or_insert(now);
            } else {
                entry.downloading_since = None;
            }

            if !transfer.is_active() && target_fraction.is_none() {
                entry.motion = None;
                continue;
            }

            match target_fraction {
                None => {
                    if !matches!(entry.motion, Some(ProgressMotion::Indeterminate { .. })) {
                        entry.indeterminate_since = now;
                        entry.motion = Some(ProgressMotion::Indeterminate {
                            started_at: Some(now),
                        });
                    }
                }
                Some(next_ratio) => {
                    let clamped = next_ratio.clamp(0.0, 1.0);
                    let current = current_fraction(entry.motion, now);
                    let current_target = target_of(entry.motion);
                    let leaving_indeterminate =
                        matches!(entry.motion, Some(ProgressMotion::Indeterminate { .. }));
                    let changed = leaving_indeterminate
                        || current_target
                            .is_none_or(|prev| (clamped - prev).abs() > PROGRESS_CHANGE_EPSILON);
                    if changed {
                        let duration = if transfer.state == ReceiveTransferState::Completed
                            || clamped >= 1.0
                        {
                            COMPLETION_SWEEP_DURATION
                        } else {
                            PROGRESS_STEP_DURATION
                        };
                        entry.motion = Some(ProgressMotion::Smooth {
                            from: current,
                            to: clamped,
                            started_at: now,
                            duration,
                        });
                    }
                }
            }
        }
        self.entries
            .retain(|operation_id, _| live_ids.contains(operation_id.as_str()));
    }

    pub fn progress_motion(&self, transfer: &ReceiveTransfer) -> Option<ProgressMotion> {
        if let Some(entry) = self.entries.get(&transfer.operation_id) {
            return entry.motion;
        }
        transfer
            .progress_fraction()
            .map(ProgressMotion::Static)
            .or_else(|| {
                transfer
                    .is_active()
                    .then_some(ProgressMotion::Indeterminate { started_at: None })
            })
    }

    pub fn should_show_eta(&self, transfer: &ReceiveTransfer, now: Instant) -> bool {
        if transfer.state != ReceiveTransferState::Downloading
            || transfer.external_running
            || !transfer.discovery_complete
            || transfer.bytes_per_second == 0
            || transfer.discovered_bytes <= transfer.completed_bytes
        {
            return false;
        }
        let Some(since) = self
            .entries
            .get(&transfer.operation_id)
            .and_then(|entry| entry.downloading_since)
        else {
            return false;
        };
        if now.saturating_duration_since(since) < ETA_MIN_DOWNLOAD_DURATION {
            return false;
        }
        let remaining = transfer
            .discovered_bytes
            .saturating_sub(transfer.completed_bytes);
        remaining.div_ceil(transfer.bytes_per_second) >= ETA_MIN_REMAINING_SECS
    }
}

const fn initial_motion(
    transfer: &ReceiveTransfer,
    target_fraction: Option<f32>,
    now: Instant,
) -> Option<ProgressMotion> {
    match target_fraction {
        // Already-settled records loaded on startup or reopen should render statically
        // instead of replaying a sweep animation.
        Some(ratio) if !transfer.is_active() => Some(ProgressMotion::Static(ratio.clamp(0.0, 1.0))),
        Some(ratio) => Some(ProgressMotion::Smooth {
            from: 0.0,
            to: ratio.clamp(0.0, 1.0),
            started_at: now,
            duration: PROGRESS_STEP_DURATION,
        }),
        None if transfer.is_active() => Some(ProgressMotion::Indeterminate {
            started_at: Some(now),
        }),
        None => None,
    }
}

const fn target_of(motion: Option<ProgressMotion>) -> Option<f32> {
    match motion {
        Some(ProgressMotion::Static(value)) => Some(value),
        Some(ProgressMotion::Smooth { to, .. }) => Some(to),
        Some(ProgressMotion::Indeterminate { .. }) | None => None,
    }
}

fn current_fraction(motion: Option<ProgressMotion>, now: Instant) -> f32 {
    match motion {
        Some(ProgressMotion::Static(value)) => value.clamp(0.0, 1.0),
        Some(ProgressMotion::Smooth {
            from,
            to,
            started_at,
            duration,
        }) => {
            smooth_progress_fraction(
                from,
                to,
                now.saturating_duration_since(started_at),
                duration,
            )
            .0
        }
        Some(ProgressMotion::Indeterminate { .. }) | None => 0.0,
    }
}
