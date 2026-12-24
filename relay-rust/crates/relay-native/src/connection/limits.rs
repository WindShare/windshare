use super::{CapacityTier, admission::admission_limit};
use anyhow::{Result, ensure};

// Waiting publishers should not consume the headroom for a recipient opening a link.
const DEFAULT_SENDERS: usize = 512;
const DEFAULT_RECEIVERS: usize = 256;
const DEFAULT_CONTROLS: usize = 32;
const DEFAULT_ROLE_PER_SOURCE: usize = 128;
const DEFAULT_CONTROLS_PER_SOURCE: usize = 8;

/// Concurrent relay resources, charged until the last transport owner is destroyed.
#[derive(Clone, Copy, Debug, serde::Deserialize, serde::Serialize)]
#[serde(default, deny_unknown_fields)]
pub struct ConnectionLimits {
    pub senders: usize,
    pub receivers: usize,
    pub controls: usize,
    pub senders_per_source: usize,
    pub receivers_per_source: usize,
    pub controls_per_source: usize,
}

impl Default for ConnectionLimits {
    fn default() -> Self {
        Self {
            senders: DEFAULT_SENDERS,
            receivers: DEFAULT_RECEIVERS,
            controls: DEFAULT_CONTROLS,
            senders_per_source: DEFAULT_ROLE_PER_SOURCE,
            receivers_per_source: DEFAULT_ROLE_PER_SOURCE,
            controls_per_source: DEFAULT_CONTROLS_PER_SOURCE,
        }
    }
}

impl ConnectionLimits {
    pub(crate) const fn sender_limit(self, tier: CapacityTier) -> usize {
        admission_limit(self.senders, tier)
    }

    pub(crate) const fn receiver_limit(self, tier: CapacityTier) -> usize {
        admission_limit(self.receivers, tier)
    }

    /// # Errors
    /// Rejects zero capacity and source budgets larger than their global budget.
    pub fn validate(self) -> Result<()> {
        for (role, global, source) in [
            ("sender", self.senders, self.senders_per_source),
            ("receiver", self.receivers, self.receivers_per_source),
            ("control", self.controls, self.controls_per_source),
        ] {
            ensure!(
                (1..=global).contains(&source),
                "{role} connection limits require 0 < per-source <= global"
            );
        }
        Ok(())
    }
}
