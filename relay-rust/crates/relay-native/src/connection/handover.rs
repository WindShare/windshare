use super::{Admission, AdmissionPriority, ConnectionLimits, pools::public_sender_limit};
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

#[derive(Default)]
pub(super) struct Senders {
    by_share: BTreeMap<ShareId, Vec<Sender>>,
    overlaps: usize,
    public_overlaps: usize,
    source_overlaps: BTreeMap<IpAddr, usize>,
}

struct Replacement {
    connection: ConnectionRef,
    source: IpAddr,
}

struct Sender {
    connection: ConnectionRef,
    source: IpAddr,
    priority: AdmissionPriority,
    registration: Registration,
    replacement: Option<Replacement>,
}

impl Sender {
    const fn new(admission: &Admission, registration: Registration) -> Self {
        Self {
            connection: admission.connection,
            source: admission.source(),
            priority: admission.priority(),
            registration,
            replacement: None,
        }
    }
}

impl Senders {
    pub(super) const fn public_overlaps(&self) -> usize {
        self.public_overlaps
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
    /// may temporarily overlap their own source limit; cross-IP roaming still
    /// requires headroom in the destination source's sender limit.
    pub(super) fn try_handover(
        &mut self,
        admission: &Admission,
        registration: Registration,
        budget: HandoverBudget,
    ) -> bool {
        let source = admission.source();
        let priority = admission.priority();
        let source_overlaps = self.source_overlaps.get(&source).copied().unwrap_or(0);
        let public_capped = priority != AdmissionPriority::Owner
            && budget.public_limit < usize::MAX
            && self.public_overlaps >= handover_limit(public_sender_limit(budget.public_limit));
        if self.overlaps >= handover_limit(budget.limits.senders)
            || source_overlaps >= handover_limit(budget.limits.senders_per_source)
            || public_capped
        {
            return false;
        }
        let share = registration.route().share_id();
        let Some(senders) = self.by_share.get_mut(&share) else {
            return false;
        };
        // Match by exact registration (which commits the sender-only 256-bit
        // resume_token_hash) rather than requiring a single entry in by_share,
        // so unrelated handshakes cannot block a live sender's recovery.
        let mut matches = senders
            .iter_mut()
            .filter(|sender| sender.priority == priority && sender.registration == registration);
        let Some(old) = matches.next() else {
            return false;
        };
        if matches.next().is_some() || old.replacement.is_some() {
            return false;
        }
        if old.source != source && budget.new_source_senders >= budget.new_source_sender_limit {
            return false;
        }
        old.replacement = Some(Replacement {
            connection: admission.connection,
            source,
        });
        self.overlaps += 1;
        if priority != AdmissionPriority::Owner {
            self.public_overlaps += 1;
        }
        *self.source_overlaps.entry(source).or_default() += 1;
        true
    }

    pub(super) fn release(&mut self, share: ShareId, connection: ConnectionRef) {
        let senders = self.by_share.get_mut(&share).expect("sender share");
        let index = senders
            .iter()
            .position(|sender| {
                sender.connection == connection
                    || sender
                        .replacement
                        .as_ref()
                        .is_some_and(|next| next.connection == connection)
            })
            .expect("sender lease");
        let sender = &mut senders[index];
        if let Some(replacement) = sender.replacement.take() {
            self.overlaps -= 1;
            if sender.priority != AdmissionPriority::Owner {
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
            if sender.connection == connection {
                sender.connection = replacement.connection;
                sender.source = replacement.source;
            }
            return;
        }
        senders.swap_remove(index);
        if senders.is_empty() {
            self.by_share.remove(&share);
        }
    }
}
