use super::{Admission, AdmissionPriority, ConnectionLimits, pools::Pool};
use std::{collections::BTreeMap, net::IpAddr};
use windshare_relay_core::{
    identifiers::ShareId,
    lifecycle::ConnectionRef,
    registration::{RegisterInit, Registration, RegistrationMode},
};

// A replacement may arrive before the old TCP stream releases its slot.
// Bound the overlap separately so retries cannot occupy every STOP slot.
const HANDOVER_DIVISOR: usize = 4;

#[derive(Default)]
pub(super) struct Senders {
    by_share: BTreeMap<ShareId, Vec<Sender>>,
    overlaps: usize,
}

struct Sender {
    connection: ConnectionRef,
    source: IpAddr,
    priority: AdmissionPriority,
    registration: Registration,
    replacement: Option<ConnectionRef>,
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
        source_controls: usize,
    ) -> bool {
        if init.mode() != RegistrationMode::Resume
            || self.overlaps >= limits.controls / HANDOVER_DIVISOR
            || source_controls > limits.controls_per_source / HANDOVER_DIVISOR
        {
            return false;
        }
        let share = init.registration().route().share_id();
        let Some(senders) = self.by_share.get_mut(&share) else {
            return false;
        };
        let [old] = senders.as_mut_slice() else {
            return false;
        };
        let new = Sender::new(admission, init);
        // Only interchangeable charges can be handed off. The kernel still
        // authenticates the resume proof and decides which socket survives.
        if old.replacement.is_some()
            || old.source != new.source
            || old.priority != new.priority
            || old.registration != new.registration
        {
            return false;
        }
        old.replacement = Some(new.connection);
        self.overlaps += 1;
        true
    }

    /// Both transports remain charged. Until either one is destroyed, the
    /// pair owns one sender slot and the new connection's initial control slot.
    pub(super) fn release(&mut self, share: ShareId, connection: ConnectionRef) -> Pool {
        let senders = self.by_share.get_mut(&share).expect("sender share");
        let index = senders
            .iter()
            .position(|s| s.connection == connection || s.replacement == Some(connection))
            .expect("sender lease");
        let sender = &mut senders[index];
        if let Some(replacement) = sender.replacement.take() {
            if sender.connection == connection {
                sender.connection = replacement;
            }
            self.overlaps -= 1;
            return Pool::Control;
        }
        senders.swap_remove(index);
        if senders.is_empty() {
            self.by_share.remove(&share);
        }
        Pool::Sender
    }
}
