use super::{Admission, AdmissionPriority, ConnectionLimits};
use std::{collections::BTreeMap, net::IpAddr};
use windshare_relay_core::{
    identifiers::ShareId,
    lifecycle::ConnectionRef,
    registration::{RegisterInit, Registration, RegistrationMode},
};

// Bound transient sender handover overlaps (while a displaced live socket is
// still closing) to 1/4 of the control limit (at least 1 when controls >= 2)
// globally and half of controls_per_source per IP. Overlaps are charged
// directly to the sender pool on the replacement's own source IP so they never
// borrow control/STOP slots or require deferred charge migration.
const GLOBAL_HANDOVER_DIVISOR: usize = 4;
const SOURCE_HANDOVER_DIVISOR: usize = 2;

const fn global_handover_limit(controls: usize) -> usize {
    if controls < 2 {
        0
    } else {
        let share = controls / GLOBAL_HANDOVER_DIVISOR;
        if share == 0 { 1 } else { share }
    }
}

const fn source_handover_limit(controls_per_source: usize) -> usize {
    controls_per_source / SOURCE_HANDOVER_DIVISOR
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
    const fn new(admission: &Admission, init: &RegisterInit) -> Self {
        Self {
            connection: admission.connection,
            source: admission.source(),
            priority: admission.priority(),
            registration: *init.registration(),
            replacement: None,
        }
    }
}

impl Senders {
    pub(super) const fn public_overlaps(&self) -> usize {
        self.public_overlaps
    }

    pub(super) fn insert(&mut self, admission: &Admission, init: &RegisterInit) {
        let share = init.registration().route().share_id();
        self.by_share
            .entry(share)
            .or_default()
            .push(Sender::new(admission, init));
    }

    /// Admit a bounded temporary sender overlap for a matching live `RESUME`
    /// when the sender pool or public ceiling is full. Same-IP resumes may
    /// temporarily overlap their own source limit; cross-IP roaming still
    /// requires headroom in the destination source's sender limit.
    pub(super) fn try_handover(
        &mut self,
        admission: &Admission,
        init: &RegisterInit,
        limits: ConnectionLimits,
        new_source_senders: usize,
        new_source_sender_limit: usize,
    ) -> bool {
        let source = admission.source();
        let source_overlaps = self.source_overlaps.get(&source).copied().unwrap_or(0);
        if init.mode() != RegistrationMode::Resume
            || self.overlaps >= global_handover_limit(limits.controls)
            || source_overlaps >= source_handover_limit(limits.controls_per_source)
        {
            return false;
        }
        let share = init.registration().route().share_id();
        let Some(senders) = self.by_share.get_mut(&share) else {
            return false;
        };
        let priority = admission.priority();
        let registration = *init.registration();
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
        if old.source != source && new_source_senders >= new_source_sender_limit {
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
