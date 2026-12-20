use super::{
    MAX_FRAME,
    preemption::{self, PublicPacing},
};
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::entitlement::Class;

// A delayed wake can span several governor ticks. Leave room for the bytes
// earned during that delay plus any leftover credit smaller than a frame.
pub(super) const CATCH_UP_WINDOW: Duration = Duration::from_millis(25);
const CREDIT_PER_BYTE: u128 = Duration::from_secs(1).as_nanos();
const FRAME_CREDIT: u128 = MAX_FRAME as u128 * CREDIT_PER_BYTE;

#[derive(Default)]
pub(super) struct Bandwidth {
    pub(super) node: Pacing,
    pub(super) public: Pacing,
    // Static public ceiling owned separately from preemption so disabling
    // preemption keeps static pacing intact and unrelated reloads do not
    // clobber an active dynamic backoff.
    public_cap: Option<u64>,
    pub(super) preemption: preemption::Preemption,
}

#[derive(Clone, Copy)]
pub(super) struct CapacityChange {
    pub(super) changed: bool,
    pub(super) governed: bool,
    pub(super) preempting: bool,
    pub(super) preemption_mode: &'static str,
}

#[derive(Clone, Copy)]
pub(super) struct Credit {
    node: u64,
    public: u64,
    paced_public: bool,
}

const fn is_paced(paced_public: bool, class: Class) -> bool {
    paced_public && !matches!(class, Class::Owner)
}

/// A writable head cannot lose a turn until both token buckets can pay for it.
/// Keep the debt in byte-nanoseconds to avoid rounding a frame boundary or
/// dividing on every pass through the scheduler.
#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) struct CreditWait {
    missing: u128,
    rate: u64,
    frame_bytes: u64,
}

impl CreditWait {
    pub(super) fn covers(self, elapsed: Duration) -> bool {
        self.rate != 0 && elapsed.as_nanos().saturating_mul(u128::from(self.rate)) <= self.missing
    }

    pub(super) fn covers_pump(self, elapsed: Duration, pump: Duration) -> bool {
        // Slow frames can take many pumps to earn. Allow the bucket's
        // ordinary catch-up credit, but never an extra frame's worth of
        // lateness on a fast link. Use the full frame cost so a poll just
        // before it becomes affordable cannot shrink the allowance.
        let frame = u128::from(self.frame_bytes) * CREDIT_PER_BYTE;
        let slack = if frame > u128::from(self.rate) * CATCH_UP_WINDOW.as_nanos() {
            CATCH_UP_WINDOW.max(pump)
        } else {
            pump
        };
        self.covers(elapsed.saturating_sub(slack))
    }

    fn for_bucket(pacing: &Pacing, bytes: u64) -> Option<Self> {
        let cost = u128::from(bytes) * CREDIT_PER_BYTE;
        let bucket = pacing.bucket.as_ref()?;
        (bucket.credit < cost).then(|| Self {
            missing: cost - bucket.credit,
            frame_bytes: bytes,
            rate: bucket.bytes_per_second,
        })
    }
}

impl Bandwidth {
    pub(super) fn credit_wait(&self, bytes: u64) -> CreditWait {
        let public = CreditWait::for_bucket(&self.public, bytes);
        let node = CreditWait::for_bucket(&self.node, bytes);
        match (node, public) {
            // Both budgets must be ready. Frame-sized deficits fit in a
            // u64 even in byte-nanoseconds, so the cross products fit u128.
            (Some(a), Some(b))
                if a.missing * u128::from(b.rate) > b.missing * u128::from(a.rate) =>
            {
                a
            }
            (_, Some(b)) => b,
            (Some(a), None) => a,
            (None, None) => unreachable!("writable head was denied bandwidth"),
        }
    }

    pub(super) fn configure(
        &mut self,
        bytes_per_second: Option<u64>,
        public_bytes_per_second: Option<u64>,
        host_uplink: Option<u64>,
        preempt_public: bool,
        now: Instant,
    ) -> CapacityChange {
        let node_changed = self.node.configure(bytes_per_second, now);
        let cap = match (public_bytes_per_second, bytes_per_second) {
            (Some(a), Some(b)) => Some(a.min(b)),
            (a, b) => a.or(b),
        };
        let cap_changed = self.public_cap != cap;
        self.public_cap = cap;
        let policy = match (preempt_public, host_uplink) {
            (false, _) => preemption::Policy::Disabled,
            (true, Some(uplink)) => preemption::Policy::Hinted { cap, uplink },
            (true, None) => preemption::Policy::Adaptive { cap },
        };
        let preemption_changed = self.preemption.configure(policy);
        if cap_changed || preemption_changed {
            self.public.configure(cap, now);
        }
        let preempting = self.preemption.is_enabled();
        let governed = cap.is_some() || preempting;
        CapacityChange {
            changed: node_changed || cap_changed || preemption_changed,
            governed,
            preempting,
            preemption_mode: self.preemption.mode_name(),
        }
    }

    const fn paced_public(&self) -> bool {
        self.node.capacity().is_some() || self.public.capacity().is_some()
    }

    pub(super) const fn paced(&self, class: Class) -> bool {
        is_paced(self.paced_public(), class)
    }

    pub(super) fn observe_wire(
        &mut self,
        wire: &preemption::Egress,
        now: Instant,
    ) -> Option<preemption::Transition> {
        let outcome = self.preemption.sample(wire, now)?;
        self.public.apply_preemption(outcome.pacing, now);
        outcome.transition
    }

    pub(super) fn replenish(&mut self, now: Instant) -> Credit {
        let paced_public = self.paced_public();
        Credit {
            node: self.node.replenish(now),
            public: self.public.replenish(now),
            paced_public,
        }
    }

    pub(super) fn charge(&mut self, before: &Credit, after: &Credit) {
        self.node.charge(before.node - after.node);
        self.public.charge(before.public - after.public);
    }
}

impl Credit {
    pub(super) fn public_bytes(&self) -> u64 {
        self.node.min(self.public)
    }

    pub(super) const fn paced(&self, class: Class) -> bool {
        is_paced(self.paced_public, class)
    }

    pub(super) fn fits(&self, class: Class, bytes: u64) -> bool {
        matches!(class, Class::Owner) || bytes <= self.public_bytes()
    }

    pub(super) fn reserve(&mut self, class: Class, bytes: u64) -> bool {
        if class == Class::Owner {
            return true;
        }
        if !self.fits(class, bytes) {
            return false;
        }
        self.node -= bytes;
        self.public -= bytes;
        true
    }
}

#[derive(Default)]
pub(super) struct Pacing {
    bucket: Option<Bucket>,
}

struct Bucket {
    bytes_per_second: u64,
    // Byte-nanoseconds preserve fractional bytes across wakes and frame charges.
    credit: u128,
    burst_limit: u128,
    updated: Instant,
}

impl Bucket {
    fn new(bytes_per_second: u64, credit: u128, now: Instant) -> Self {
        let burst_limit = FRAME_CREDIT + u128::from(bytes_per_second) * CATCH_UP_WINDOW.as_nanos();
        Self {
            bytes_per_second,
            credit: credit.min(burst_limit),
            burst_limit,
            updated: now,
        }
    }

    fn settle(&mut self, now: Instant) {
        let elapsed = now.duration_since(self.updated);
        let earned = elapsed
            .as_nanos()
            .saturating_mul(u128::from(self.bytes_per_second));
        self.credit = self.credit.saturating_add(earned).min(self.burst_limit);
        self.updated = now;
    }
}

impl Pacing {
    pub(super) const fn capacity(&self) -> Option<u64> {
        match &self.bucket {
            Some(bucket) => Some(bucket.bytes_per_second),
            None => None,
        }
    }

    pub(super) fn configure(&mut self, bytes_per_second: Option<u64>, now: Instant) -> bool {
        if bytes_per_second == self.capacity() {
            return false;
        }

        self.bucket = bytes_per_second.map(|rate| {
            // Administrative setup grants one full frame on cold start so an
            // idle node forwards immediately, while rate changes discard
            // catch-up credit accumulated at the old rate.
            let credit = self
                .bucket
                .as_ref()
                .map_or(FRAME_CREDIT, |bucket| bucket.credit.min(FRAME_CREDIT));
            Bucket::new(rate, credit, now)
        });
        true
    }

    pub(super) fn apply_preemption(&mut self, pacing: PublicPacing, now: Instant) -> bool {
        if pacing.limit() == self.capacity() {
            return false;
        }

        self.bucket = match pacing {
            PublicPacing::Unlimited => None,
            PublicPacing::Engage(rate) => Some(Bucket::new(rate, 0, now)),
            PublicPacing::Adjust(rate) => {
                // Settle credit earned since the last wake at the prior rate
                // before switching so routine 250 ms adjustments neither drop
                // tick credit nor starve full-size frames.
                let credit = self.bucket.as_mut().map_or(0, |bucket| {
                    bucket.settle(now);
                    bucket.credit
                });
                Some(Bucket::new(rate, credit, now))
            }
        };
        true
    }

    pub(super) fn replenish(&mut self, now: Instant) -> u64 {
        let Some(bucket) = &mut self.bucket else {
            return u64::MAX;
        };

        bucket.settle(now);
        u64::try_from(bucket.credit / CREDIT_PER_BYTE).expect("burst limit fits in bytes")
    }

    pub(super) fn charge(&mut self, bytes: u64) {
        if let Some(bucket) = &mut self.bucket {
            bucket.credit -= u128::from(bytes) * CREDIT_PER_BYTE;
        }
    }
}

#[cfg(test)]
#[path = "pacing_tests.rs"]
mod tests;
