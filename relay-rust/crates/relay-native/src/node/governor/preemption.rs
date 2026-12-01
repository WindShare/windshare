use std::{
    sync::atomic::{AtomicU64, Ordering},
    time::Duration,
};
use tokio::time::Instant;

// A full-size transfer creates sustained writes on this scale. Heartbeats and
// occasional receiver acknowledgements should never take a public rate lease.
const SAMPLE: Duration = Duration::from_millis(250);
const ACTIVE_RATE: u64 = 32 * 1024;
const SIGNAL_FLOOR: u64 = 8 * 1024;
const PROBE_INTERVAL: Duration = Duration::from_secs(2);
// After Restore confirms contention by lifting public egress for one sample,
// owner TCP congestion control and local queues may need up to two samples
// (500 ms) to climb back above the release threshold.
const RESTORE_RECOVERY_SAMPLES: u8 = 2;
const RAMP_DIVISOR: u64 = 4;
const UPLINK_MARGIN_DIVISOR: u64 = 20;
const PROBE_GAIN_DIVISOR: u64 = 5;
const RESTORE_DROP_DIVISOR: u64 = 10;
const RELEASE_NUMERATOR: u128 = 2;
const RELEASE_DENOMINATOR: u128 = 3;

#[derive(Default)]
pub(super) struct Egress {
    owner: AtomicU64,
    public: AtomicU64,
}

impl Egress {
    pub fn record(&self, owner: bool, bytes: u64) {
        if owner { &self.owner } else { &self.public }.fetch_add(bytes, Ordering::Relaxed);
    }

    fn drain(&self) -> (u64, u64) {
        (
            self.owner.swap(0, Ordering::Relaxed),
            self.public.swap(0, Ordering::Relaxed),
        )
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct Transition {
    pub mode: &'static str,
    pub previous_phase: &'static str,
    pub phase: &'static str,
    pub owner_bytes_per_second: u64,
    pub public_bytes_per_second: u64,
    pub previous_limit: Option<u64>,
    pub public_limit: Option<u64>,
}

/// How preemption asks the public pacer to apply its current ceiling.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum PublicPacing {
    /// No public rate cap; clear any active token bucket.
    Unlimited,
    /// Entering or re-engaging a backoff (`Ramp`, `Probe`, `Recover`) on an
    /// active public stream: start with zero credit so neither cold-start burst
    /// nor surplus credit from an unbinding cap masks the backoff window.
    Engage(u64),
    /// Continuing or relaxing an already-governed limit: settle earned credit
    /// at the prior rate so routine updates neither lose tick credit nor starve
    /// full-size frames.
    Adjust(u64),
}

impl PublicPacing {
    pub(super) const fn limit(self) -> Option<u64> {
        match self {
            Self::Unlimited => None,
            Self::Engage(rate) | Self::Adjust(rate) => Some(rate),
        }
    }

    const fn adjust(limit: Option<u64>) -> Self {
        match limit {
            Some(rate) => Self::Adjust(rate),
            None => Self::Unlimited,
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct SampleOutcome {
    pub pacing: PublicPacing,
    pub transition: Option<Transition>,
}

#[derive(Clone, Copy)]
struct Sample {
    owner: u64,
    public: u64,
    now: Instant,
}

#[derive(Clone, Copy)]
struct ProtectedLimit {
    rate: u64,
    limit: u64,
}

#[derive(Clone, Copy)]
struct ProbeState {
    previous_owner: u64,
    previous_public: u64,
    limit: u64,
    prior: Option<ProtectedLimit>,
}

#[derive(Clone, Copy, Default)]
enum HintedPhase {
    #[default]
    Idle,
    Ramp {
        limit: u64,
    },
    Tracking {
        limit: u64,
    },
}

impl HintedPhase {
    const fn name(self) -> &'static str {
        match self {
            Self::Idle => "idle",
            Self::Ramp { .. } => "ramp",
            Self::Tracking { .. } => "tracking",
        }
    }

    const fn limit(self, cap: Option<u64>) -> Option<u64> {
        match self {
            Self::Idle => cap,
            Self::Ramp { limit } | Self::Tracking { limit } => Some(limit),
        }
    }

    fn step(&mut self, cap: Option<u64>, uplink: u64, owner: u64) -> PublicPacing {
        let floor = cap.map_or(SIGNAL_FLOOR, |c| SIGNAL_FLOOR.min(c));
        if owner < ACTIVE_RATE {
            *self = Self::Idle;
            PublicPacing::adjust(cap)
        } else if matches!(self, Self::Idle) {
            let effective = cap.map_or(uplink, |c| c.min(uplink));
            let limit = floor.max(effective / RAMP_DIVISOR);
            *self = Self::Ramp { limit };
            PublicPacing::Engage(limit)
        } else {
            let target = uplink
                .saturating_sub(owner)
                .saturating_sub(uplink / UPLINK_MARGIN_DIVISOR)
                .max(floor);
            let limit = cap.map_or(target, |c| c.min(target));
            *self = Self::Tracking { limit };
            PublicPacing::Adjust(limit)
        }
    }
}

#[derive(Clone, Copy, Default)]
enum AdaptivePhase {
    #[default]
    Idle,
    Cooldown {
        until: Instant,
    },
    Probe(ProbeState),
    Tracking {
        protected_rate: u64,
        limit: u64,
    },
    Recover {
        protected_rate: u64,
        hold_until: Instant,
        remaining_samples: u8,
        limit: u64,
    },
    Hold {
        until: Instant,
        protected_rate: u64,
        limit: u64,
    },
    Restore {
        owner: u64,
        retained: u64,
    },
}

impl AdaptivePhase {
    const fn name(self) -> &'static str {
        match self {
            Self::Idle => "idle",
            Self::Cooldown { .. } => "cooldown",
            Self::Probe(_) => "probe",
            Self::Tracking { .. } => "tracking",
            Self::Recover { .. } => "recover",
            Self::Hold { .. } => "hold",
            Self::Restore { .. } => "restore",
        }
    }

    const fn limit(self, cap: Option<u64>) -> Option<u64> {
        match self {
            Self::Idle | Self::Cooldown { .. } | Self::Restore { .. } => cap,
            Self::Probe(probe) => Some(probe.limit),
            Self::Tracking { limit, .. }
            | Self::Recover { limit, .. }
            | Self::Hold { limit, .. } => Some(limit),
        }
    }

    fn step(&mut self, cap: Option<u64>, sample: Sample) -> PublicPacing {
        if sample.owner < ACTIVE_RATE {
            *self = Self::Idle;
            return PublicPacing::adjust(cap);
        }
        match *self {
            Self::Cooldown { until } if sample.now < until => PublicPacing::adjust(cap),
            Self::Idle | Self::Cooldown { .. } => self.probe_or_cooldown(cap, sample),
            Self::Probe(probe) => self.evaluate_probe(cap, probe, sample),
            Self::Tracking {
                protected_rate,
                limit,
            } => self.evaluate_tracking(cap, limit, protected_rate, sample),
            Self::Recover {
                protected_rate,
                hold_until,
                remaining_samples,
                limit,
            } => self.evaluate_recover(
                cap,
                limit,
                protected_rate,
                hold_until,
                remaining_samples,
                sample,
            ),
            Self::Hold {
                until,
                protected_rate,
                limit,
            } => self.evaluate_hold(cap, limit, until, protected_rate, sample),
            Self::Restore { owner, retained } => {
                self.evaluate_restore(cap, owner, retained, sample)
            }
        }
    }

    fn probe_or_cooldown(&mut self, cap: Option<u64>, sample: Sample) -> PublicPacing {
        let floor = cap.map_or(SIGNAL_FLOOR, |c| SIGNAL_FLOOR.min(c));
        if sample.public > floor && cap.is_none_or(|c| c > floor) {
            PublicPacing::Engage(self.begin_probe(cap, floor, None, sample))
        } else {
            *self = Self::Cooldown {
                until: sample.now + PROBE_INTERVAL,
            };
            PublicPacing::adjust(cap)
        }
    }

    fn begin_probe(
        &mut self,
        current: Option<u64>,
        floor: u64,
        prior: Option<ProtectedLimit>,
        sample: Sample,
    ) -> u64 {
        let baseline = current.map_or(sample.public, |c| sample.public.min(c));
        let limit = (baseline / 2).max(floor);
        *self = Self::Probe(ProbeState {
            previous_owner: sample.owner,
            previous_public: sample.public,
            limit,
            prior,
        });
        limit
    }

    fn evaluate_probe(
        &mut self,
        cap: Option<u64>,
        probe: ProbeState,
        sample: Sample,
    ) -> PublicPacing {
        if probe
            .prior
            .is_some_and(|prior| below_release_threshold(sample.owner, prior.rate))
        {
            *self = Self::Idle;
            return PublicPacing::adjust(cap);
        }
        // Keep a reduction only when the owner used a material part of the
        // reclaimed bandwidth. A remote slow writer fails this test.
        let gain = probe.previous_public.saturating_sub(probe.limit) / PROBE_GAIN_DIVISOR;
        if sample.owner
            > probe
                .previous_owner
                .saturating_add(gain.max(ACTIVE_RATE / 2))
        {
            *self = Self::Tracking {
                protected_rate: sample.owner,
                limit: probe.limit,
            };
            PublicPacing::Adjust(probe.limit)
        } else if let Some(prior) = probe.prior {
            *self = Self::Hold {
                until: sample.now + PROBE_INTERVAL,
                protected_rate: prior.rate,
                limit: prior.limit,
            };
            PublicPacing::Adjust(prior.limit)
        } else {
            *self = Self::Cooldown {
                until: sample.now + PROBE_INTERVAL,
            };
            PublicPacing::adjust(cap)
        }
    }

    fn evaluate_tracking(
        &mut self,
        cap: Option<u64>,
        current: u64,
        protected_rate: u64,
        sample: Sample,
    ) -> PublicPacing {
        if below_release_threshold(sample.owner, protected_rate) {
            *self = Self::Idle;
            return PublicPacing::adjust(cap);
        }
        let floor = cap.map_or(SIGNAL_FLOOR, |c| SIGNAL_FLOOR.min(c));
        if sample.public > floor && current > floor {
            PublicPacing::Engage(self.begin_probe(
                Some(current),
                floor,
                Some(ProtectedLimit {
                    rate: protected_rate,
                    limit: current,
                }),
                sample,
            ))
        } else {
            *self = Self::Hold {
                until: sample.now + PROBE_INTERVAL,
                protected_rate,
                limit: current,
            };
            PublicPacing::Adjust(current)
        }
    }

    fn evaluate_recover(
        &mut self,
        cap: Option<u64>,
        current: u64,
        protected_rate: u64,
        hold_until: Instant,
        remaining_samples: u8,
        sample: Sample,
    ) -> PublicPacing {
        if sample.now >= hold_until {
            if below_release_threshold(sample.owner, protected_rate) {
                *self = Self::Idle;
            } else {
                *self = Self::Restore {
                    owner: sample.owner,
                    retained: current,
                };
            }
            return PublicPacing::adjust(cap);
        }
        if !below_release_threshold(sample.owner, protected_rate) || remaining_samples <= 1 {
            *self = Self::Hold {
                until: hold_until,
                protected_rate,
                limit: current,
            };
        } else {
            *self = Self::Recover {
                protected_rate,
                hold_until,
                remaining_samples: remaining_samples - 1,
                limit: current,
            };
        }
        PublicPacing::Adjust(current)
    }

    fn evaluate_hold(
        &mut self,
        cap: Option<u64>,
        current: u64,
        until: Instant,
        protected_rate: u64,
        sample: Sample,
    ) -> PublicPacing {
        if below_release_threshold(sample.owner, protected_rate) {
            *self = Self::Idle;
            PublicPacing::adjust(cap)
        } else if sample.now < until {
            PublicPacing::Adjust(current)
        } else {
            *self = Self::Restore {
                owner: sample.owner,
                retained: current,
            };
            PublicPacing::adjust(cap)
        }
    }

    fn evaluate_restore(
        &mut self,
        cap: Option<u64>,
        protected: u64,
        retained: u64,
        sample: Sample,
    ) -> PublicPacing {
        let drop = (protected / RESTORE_DROP_DIVISOR).max(ACTIVE_RATE / 8);
        if sample.owner < protected.saturating_sub(drop) {
            *self = Self::Recover {
                protected_rate: protected,
                hold_until: sample.now + PROBE_INTERVAL,
                remaining_samples: RESTORE_RECOVERY_SAMPLES,
                limit: retained,
            };
            PublicPacing::Engage(retained)
        } else {
            *self = Self::Cooldown {
                until: sample.now + PROBE_INTERVAL,
            };
            PublicPacing::adjust(cap)
        }
    }
}

/// Dynamic owner-preemption policy for non-owner egress.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(super) enum Policy {
    #[default]
    Disabled,
    Hinted {
        cap: Option<u64>,
        uplink: u64,
    },
    Adaptive {
        cap: Option<u64>,
    },
}

#[derive(Default)]
enum Mode {
    #[default]
    Disabled,
    Hinted {
        cap: Option<u64>,
        uplink: u64,
        phase: HintedPhase,
    },
    Adaptive {
        cap: Option<u64>,
        phase: AdaptivePhase,
    },
}

const fn same_opt_u64(a: Option<u64>, b: Option<u64>) -> bool {
    match (a, b) {
        (None, None) => true,
        (Some(left), Some(right)) => left == right,
        _ => false,
    }
}

impl Mode {
    const fn current(&self) -> Option<u64> {
        match *self {
            Self::Disabled => None,
            Self::Hinted { cap, phase, .. } => phase.limit(cap),
            Self::Adaptive { cap, phase } => phase.limit(cap),
        }
    }

    const fn mode_name(&self) -> &'static str {
        match *self {
            Self::Disabled => "disabled",
            Self::Hinted { .. } => "hinted",
            Self::Adaptive { .. } => "adaptive",
        }
    }

    const fn phase_name(&self) -> &'static str {
        match *self {
            Self::Disabled => "disabled",
            Self::Hinted { phase, .. } => phase.name(),
            Self::Adaptive { phase, .. } => phase.name(),
        }
    }

    const fn matches_policy(&self, policy: Policy) -> bool {
        match (self, policy) {
            (Self::Disabled, Policy::Disabled) => true,
            (
                Self::Hinted {
                    cap: a_cap,
                    uplink: a_uplink,
                    ..
                },
                Policy::Hinted {
                    cap: b_cap,
                    uplink: b_uplink,
                },
            ) => same_opt_u64(*a_cap, b_cap) && *a_uplink == b_uplink,
            (Self::Adaptive { cap: a_cap, .. }, Policy::Adaptive { cap: b_cap }) => {
                same_opt_u64(*a_cap, b_cap)
            }
            _ => false,
        }
    }
}

#[derive(Default)]
pub(super) struct Preemption {
    mode: Mode,
    measured: Option<Instant>,
}

impl Preemption {
    pub const fn configure(&mut self, policy: Policy) -> bool {
        if self.mode.matches_policy(policy) {
            return false;
        }
        self.mode = match policy {
            Policy::Disabled => Mode::Disabled,
            Policy::Hinted { cap, uplink } => Mode::Hinted {
                cap,
                uplink,
                phase: HintedPhase::Idle,
            },
            Policy::Adaptive { cap } => Mode::Adaptive {
                cap,
                phase: AdaptivePhase::Idle,
            },
        };
        self.measured = None;
        true
    }

    pub const fn is_enabled(&self) -> bool {
        !matches!(self.mode, Mode::Disabled)
    }

    pub const fn mode_name(&self) -> &'static str {
        self.mode.mode_name()
    }

    pub fn sample(&mut self, wire: &Egress, now: Instant) -> Option<SampleOutcome> {
        if matches!(self.mode, Mode::Disabled) {
            return None;
        }
        let Some(last) = self.measured else {
            // Discard bytes recorded before this sampling window opened
            // (startup, bypass traffic, or prior settings) so the first window
            // cannot inflate into a phantom spike.
            let _ = wire.drain();
            self.measured = Some(now);
            return Some(SampleOutcome {
                pacing: PublicPacing::adjust(self.mode.current()),
                transition: None,
            });
        };
        let elapsed = now.duration_since(last);
        if elapsed < SAMPLE {
            return Some(SampleOutcome {
                pacing: PublicPacing::adjust(self.mode.current()),
                transition: None,
            });
        }
        self.measured = Some(now);
        let (owner_bytes, public_bytes) = wire.drain();
        let sample = Sample {
            owner: rate_per_second(owner_bytes, elapsed),
            public: rate_per_second(public_bytes, elapsed),
            now,
        };
        let mode = self.mode.mode_name();
        let previous_phase = self.mode.phase_name();
        let previous = self.mode.current();
        let pacing = match &mut self.mode {
            Mode::Disabled => return None,
            Mode::Hinted { cap, uplink, phase } => phase.step(*cap, *uplink, sample.owner),
            Mode::Adaptive { cap, phase } => phase.step(*cap, sample),
        };
        let next = pacing.limit();
        let next_phase = self.mode.phase_name();
        // Owner-only transfers with no competing public traffic cycle between
        // idle and cooldown at full cap; suppress that no-op churn so debug
        // traces stay focused on contention and release outcomes.
        let idle_cooldown_churn = previous == next
            && matches!(
                (previous_phase, next_phase),
                ("idle", "cooldown") | ("cooldown", "idle")
            );
        let transition = (previous != next
            || (previous_phase != next_phase && !idle_cooldown_churn))
            .then_some(Transition {
                mode,
                previous_phase,
                phase: next_phase,
                owner_bytes_per_second: sample.owner,
                public_bytes_per_second: sample.public,
                previous_limit: previous,
                public_limit: next,
            });
        Some(SampleOutcome { pacing, transition })
    }
}

fn rate_per_second(bytes: u64, elapsed: Duration) -> u64 {
    u64::try_from(u128::from(bytes) * 1_000_000_000 / elapsed.as_nanos()).unwrap_or(u64::MAX)
}

fn below_release_threshold(owner: u64, protected_rate: u64) -> bool {
    u128::from(owner) < u128::from(protected_rate) * RELEASE_NUMERATOR / RELEASE_DENOMINATOR
}

#[cfg(test)]
#[path = "preemption_tests.rs"]
mod tests;
