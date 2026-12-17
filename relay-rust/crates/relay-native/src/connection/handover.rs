use super::{Admission, AdmissionPriority, ConnectionLimits, pools::Pool};
use std::{collections::BTreeMap, net::IpAddr};
use windshare_relay_core::{
    identifiers::ShareId,
    lifecycle::ConnectionRef,
    registration::{RegisterInit, Registration, RegistrationMode},
};

// Bound global handover overlaps to 1/4 of the control pool (at least 1 when
// controls >= 2) and per-source overlaps to half of controls_per_source so
// concurrent multi-share reconnects succeed while leaving dedicated STOP headroom.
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

pub(super) enum Release {
    Pool {
        source: IpAddr,
        pool: Pool,
    },
    Transfer {
        old_source: IpAddr,
        new_source: IpAddr,
    },
}

#[derive(Default)]
pub(super) struct Senders {
    by_share: BTreeMap<ShareId, Vec<Sender>>,
    overlaps: usize,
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
    pub(super) fn insert(&mut self, admission: &Admission, init: &RegisterInit) {
        let share = init.registration().route().share_id();
        self.by_share
            .entry(share)
            .or_default()
            .push(Sender::new(admission, init));
    }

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
        // so unrelated handshakes cannot block a live sender's recovery and
        // cross-IP roaming can hand over once destination per-source capacity allows.
        let mut matches = senders
            .iter_mut()
            .filter(|sender| sender.priority == priority && sender.registration == registration);
        let Some(old) = matches.next() else {
            return false;
        };
        if matches.next().is_some() || old.replacement.is_some() {
            return false;
        }
        if old.source != source
            && new_source_senders.saturating_add(source_overlaps) >= new_source_sender_limit
        {
            return false;
        }
        old.replacement = Some(Replacement {
            connection: admission.connection,
            source,
        });
        self.overlaps += 1;
        *self.source_overlaps.entry(source).or_default() += 1;
        true
    }

    /// Both transports remain charged. Until either one is destroyed, the pair
    /// owns one sender slot on the original source and one control slot on the
    /// replacement source. If the original closes first, ownership transfers to
    /// the replacement source and the temporary control slot is freed.
    pub(super) fn release(&mut self, share: ShareId, connection: ConnectionRef) -> Release {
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
            let count = self
                .source_overlaps
                .get_mut(&replacement.source)
                .expect("source overlap");
            *count -= 1;
            if *count == 0 {
                self.source_overlaps.remove(&replacement.source);
            }
            if sender.connection == connection {
                let old_source = sender.source;
                sender.connection = replacement.connection;
                sender.source = replacement.source;
                return Release::Transfer {
                    old_source,
                    new_source: replacement.source,
                };
            }
            return Release::Pool {
                source: replacement.source,
                pool: Pool::Control,
            };
        }
        let source = sender.source;
        senders.swap_remove(index);
        if senders.is_empty() {
            self.by_share.remove(&share);
        }
        Release::Pool {
            source,
            pool: Pool::Sender,
        }
    }
}
