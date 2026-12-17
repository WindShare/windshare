use super::{
    Admission, AdmissionPriority, ConnectionLimits, admission::admission_limit,
    pools::public_sender_limit,
};
use std::{collections::BTreeMap, net::IpAddr};
use windshare_relay_core::{
    identifiers::ShareId, lifecycle::ConnectionRef, registration::Registration,
};

// Bound transient sender handover overlaps (while a displaced live socket is
// still closing) to 1/8 of the corresponding sender budget (global, per-source,
// and public ceiling), rounded up so even a 1-sender pool or 1-sender-per-source
// limit can replace its live socket without touching control/STOP capacity.
const HANDOVER_OVERLAP_DIVISOR: usize = 8;

const fn handover_limit(senders: usize) -> usize {
    senders.div_ceil(HANDOVER_OVERLAP_DIVISOR)
}

#[derive(Clone, Copy)]
pub(super) struct HandoverBudget {
    pub(super) limits: ConnectionLimits,
    pub(super) public_limit: usize,
    pub(super) new_source_senders: usize,
    pub(super) new_source_sender_limit: usize,
}

/// Formal per-source accounting scope for an admitted sender handover.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum HandoverScope {
    /// Same-IP handover reuses the incumbent's existing per-source formal slot.
    SameSource,
    /// Cross-IP roaming claims a formal slot on the destination IP immediately
    /// because either socket may survive handover.
    CrossSource,
}

/// Formal sender-pool charges freed when one sender connection drops.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(super) struct ReleaseCharge {
    pub(super) total: bool,
    pub(super) source: Option<IpAddr>,
    pub(super) public: bool,
}

#[derive(Default)]
pub(super) struct Senders {
    by_share: BTreeMap<ShareId, Vec<Sender>>,
    overlaps: usize,
    public_overlaps: usize,
    source_overlaps: BTreeMap<IpAddr, usize>,
}

#[derive(Clone, Copy)]
struct Lease {
    connection: ConnectionRef,
    source: IpAddr,
    priority: AdmissionPriority,
}

impl Lease {
    const fn from_admission(admission: &Admission) -> Self {
        Self {
            connection: admission.connection,
            source: admission.source(),
            priority: admission.priority(),
        }
    }

    const fn is_public(self) -> bool {
        !matches!(self.priority, AdmissionPriority::Owner)
    }
}

struct Sender {
    active: Lease,
    registration: Registration,
    replacement: Option<Lease>,
}

impl Sender {
    const fn new(admission: &Admission, registration: Registration) -> Self {
        Self {
            active: Lease::from_admission(admission),
            registration,
            replacement: None,
        }
    }
}

impl Senders {
    pub(super) const fn overlaps(&self) -> usize {
        self.overlaps
    }

    #[cfg(test)]
    pub(super) const fn public_overlaps(&self) -> usize {
        self.public_overlaps
    }

    #[cfg(test)]
    pub(super) fn source_overlaps(&self, source: IpAddr) -> usize {
        self.source_overlaps.get(&source).copied().unwrap_or(0)
    }

    pub(super) fn insert(&mut self, admission: &Admission, registration: Registration) {
        let share = registration.route().share_id();
        self.by_share
            .entry(share)
            .or_default()
            .push(Sender::new(admission, registration));
    }

    /// Admit a bounded temporary sender overlap for a lifecycle-validated live
    /// `RESUME` when the sender pool or public ceiling is full. Same-IP resumes
    /// reuse their source's formal slot; cross-IP roaming claims a formal slot
    /// on the destination IP immediately to prevent per-source TOCTOU.
    pub(super) fn try_handover(
        &mut self,
        admission: &Admission,
        registration: Registration,
        budget: HandoverBudget,
    ) -> Option<HandoverScope> {
        let incoming = Lease::from_admission(admission);
        let source_overlaps = self
            .source_overlaps
            .get(&incoming.source)
            .copied()
            .unwrap_or(0);
        // Reserve high-priority handover headroom with the same 1/8 tiering used
        // for primary pools; floor division keeps small caps (1..=7) unstarved.
        if self.overlaps
            >= admission_limit(handover_limit(budget.limits.senders), incoming.priority)
            || source_overlaps
                >= admission_limit(
                    handover_limit(budget.limits.senders_per_source),
                    incoming.priority,
                )
        {
            return None;
        }
        let share = registration.route().share_id();
        let senders = self.by_share.get_mut(&share)?;
        // Match by exact registration (which commits the sender-only 256-bit
        // resume_token_hash) rather than requiring a single entry in by_share,
        // so unrelated handshakes cannot block a live sender's recovery.
        let mut matches = senders
            .iter_mut()
            .filter(|sender| sender.registration == registration);
        let old = matches.next()?;
        // Allow same-tier or upgraded priority (e.g., ticket generation synced
        // after initial upgrade, or owner promotion) while rejecting downgrades
        // so a lower-priority socket cannot hijack a higher-priority slot or
        // bypass a saturated public ceiling.
        if matches.next().is_some()
            || old.replacement.is_some()
            || incoming.priority < old.active.priority
        {
            return None;
        }
        let creates_public_overlap = old.active.is_public() && incoming.is_public();
        if creates_public_overlap
            && budget.public_limit < usize::MAX
            && self.public_overlaps >= handover_limit(public_sender_limit(budget.public_limit))
        {
            return None;
        }
        let scope = if old.active.source == incoming.source {
            HandoverScope::SameSource
        } else {
            if budget.new_source_senders >= budget.new_source_sender_limit {
                return None;
            }
            HandoverScope::CrossSource
        };
        old.replacement = Some(incoming);
        self.overlaps += 1;
        if creates_public_overlap {
            self.public_overlaps += 1;
        }
        *self.source_overlaps.entry(incoming.source).or_default() += 1;
        Some(scope)
    }

    pub(super) fn release(&mut self, share: ShareId, connection: ConnectionRef) -> ReleaseCharge {
        let senders = self.by_share.get_mut(&share).expect("sender share");
        let index = senders
            .iter()
            .position(|sender| {
                sender.active.connection == connection
                    || sender
                        .replacement
                        .is_some_and(|next| next.connection == connection)
            })
            .expect("sender lease");
        let sender = &mut senders[index];
        if let Some(replacement) = sender.replacement.take() {
            self.overlaps -= 1;
            if sender.active.is_public() && replacement.is_public() {
                self.public_overlaps -= 1;
            }
            let count = self
                .source_overlaps
                .get_mut(&replacement.source)
                .expect("source overlap");
            *count -= 1;
            if *count == 0 {
                self.source_overlaps.remove(&replacement.source);
            }
            let (closing, survivor) = if sender.active.connection == connection {
                (
                    std::mem::replace(&mut sender.active, replacement),
                    replacement,
                )
            } else {
                (replacement, sender.active)
            };
            return ReleaseCharge {
                total: false,
                source: (closing.source != survivor.source).then_some(closing.source),
                // Release the share's public slot only when the closing public
                // socket leaves behind an Owner survivor (not counted in public).
                public: closing.is_public() && !survivor.is_public(),
            };
        }
        let removed = senders.swap_remove(index);
        if senders.is_empty() {
            self.by_share.remove(&share);
        }
        ReleaseCharge {
            total: true,
            source: Some(removed.active.source),
            public: removed.active.is_public(),
        }
    }
}
