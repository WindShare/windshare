use crate::ConnectionRefusals;
use serde::{Deserialize, Serialize};

// The listener may start after traffic reporting. Its public ceiling and
// attempt limiter can each have a shorter sampling history than the pools.
#[derive(Default, Serialize, Deserialize)]
pub struct RefusalTotals {
    pub sampled_seconds: u64,
    pub senders: u64,
    pub receivers: u64,
    pub controls: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub attempt_rate: Option<Counter>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub public: Option<Counter>,
}

#[derive(Default, Serialize, Deserialize)]
pub struct Counter {
    pub count: u64,
    pub sampled_seconds: u64,
}

impl Counter {
    fn merge(into: &mut Option<Self>, other: Option<&Self>) {
        if let Some(other) = other {
            let total = into.get_or_insert_default();
            total.count = total.count.saturating_add(other.count);
            total.sampled_seconds = total.sampled_seconds.saturating_add(other.sampled_seconds);
        }
    }
}

impl RefusalTotals {
    pub(super) fn interval(counts: ConnectionRefusals, sampled_seconds: u64) -> Self {
        let counter = |count| Counter {
            count,
            sampled_seconds,
        };
        Self {
            sampled_seconds,
            senders: counts.senders,
            receivers: counts.receivers,
            controls: counts.controls,
            attempt_rate: counts.attempt_rate.map(counter),
            public: counts.public.map(counter),
        }
    }

    pub(super) fn add(&mut self, other: &Self) {
        self.sampled_seconds = self.sampled_seconds.saturating_add(other.sampled_seconds);
        self.senders = self.senders.saturating_add(other.senders);
        self.receivers = self.receivers.saturating_add(other.receivers);
        self.controls = self.controls.saturating_add(other.controls);
        Counter::merge(&mut self.attempt_rate, other.attempt_rate.as_ref());
        Counter::merge(&mut self.public, other.public.as_ref());
    }
}
