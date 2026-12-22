use super::{Attribution, Refusal, RefusalReason, Service, ShareId, State};
use crate::connection::CapacityTier;
use std::net::IpAddr;
use windshare_relay_access::source::bucket_ip;
use windshare_relay_core::access::RegistrationDecision;

// Leave room for other networks while accommodating many senders behind one NAT.
const ANONYMOUS_SOURCE_DIVISOR: usize = 4;

pub(super) struct Resident {
    pub(super) attribution: Attribution,
    references: usize,
    // The original sender's bucket outlives its socket but never goes to disk.
    anonymous_source: Option<String>,
}

/// A resident share owns its slot across receiver joins and sender reconnects.
pub struct Residency {
    access: Service,
    share: ShareId,
    attribution: Attribution,
}

impl Residency {
    pub const fn attribution(&self) -> Attribution {
        self.attribution
    }

    pub(crate) fn role_tier(&self) -> CapacityTier {
        self.access.read().tier_for(self.attribution)
    }

    pub(crate) fn sender_registered(&self, source: IpAddr) {
        if self.attribution != Attribution::Anonymous {
            return;
        }
        // A restored share has no source until a sender proves ownership. Never
        // refuse its resume or move a live charge when the sender changes networks.
        self.access
            .write()
            .residents
            .get_mut(&self.share)
            .expect("resident lease")
            .anonymous_source
            .get_or_insert_with(|| bucket_ip(source));
    }
}

impl Drop for Residency {
    fn drop(&mut self) {
        let mut state = self.access.write();
        if let Some(resident) = state.residents.get_mut(&self.share) {
            resident.references -= 1;
            if resident.references == 0 {
                state.residents.remove(&self.share);
            }
        }
    }
}

impl Service {
    pub(crate) fn restore(
        &self,
        share: ShareId,
        attribution: Attribution,
    ) -> Result<Residency, RegistrationDecision> {
        let mut state = self.write();
        let entry = state.residents.entry(share).or_insert(Resident {
            attribution,
            references: 0,
            anonymous_source: None,
        });
        if entry.attribution != attribution {
            return Err(RegistrationDecision::Denied);
        }
        entry.references += 1;
        drop(state);
        Ok(Residency {
            access: self.clone(),
            share,
            attribution,
        })
    }

    pub(crate) fn reserve(
        &self,
        share: ShareId,
        attribution: Attribution,
        source: IpAddr,
    ) -> Result<Residency, Refusal> {
        let mut state = self.write();
        if state.admission() == super::NodeAdmission::Draining {
            return Err(Refusal::unavailable(RefusalReason::NodeDraining));
        }
        if let Some(reason) = state.denial_reason(share, attribution) {
            return Err(Refusal::denied(reason));
        }
        if let Some(existing) = state.residents.get_mut(&share) {
            if existing.attribution != attribution {
                return Err(Refusal::denied(RefusalReason::AttributionMismatch));
            }
            existing.references += 1;
        } else {
            let resident = state.admit_new_resident(share, attribution, source)?;
            state.residents.insert(share, resident);
        }
        drop(state);
        Ok(Residency {
            access: self.clone(),
            share,
            attribution,
        })
    }
}

impl State {
    // Count the bounded inventory itself so overlapping leases, policy reloads
    // and grace expiry cannot drift from a separate set of quota counters.
    fn at_resident_limit(
        &self,
        limit: usize,
        matches: impl Fn(&ShareId, &Resident) -> bool,
    ) -> bool {
        self.residents.len() >= limit
            && self
                .residents
                .iter()
                .filter(|(id, resident)| matches(id, resident))
                .take(limit)
                .count()
                == limit
    }

    fn admit_new_resident(
        &self,
        share: ShareId,
        attribution: Attribution,
        source: IpAddr,
    ) -> Result<Resident, Refusal> {
        let tier = self.tier_for(attribution);
        if tier == CapacityTier::Standard {
            let principal = attribution.principal(*share.as_bytes());
            if self.at_resident_limit(self.policy.shares_per_principal, |id, resident| {
                resident.attribution.principal(*id.as_bytes()) == principal
            }) {
                return Err(Refusal::unavailable(RefusalReason::PrincipalShareLimit));
            }
        }
        let capacity = self.share_limit(tier);
        if self.residents.len() >= capacity {
            return Err(Refusal::unavailable(RefusalReason::ResidentShareCapacity));
        }
        let anonymous_source = if tier == CapacityTier::Anonymous {
            let bucket = bucket_ip(source);
            let limit = capacity.div_ceil(ANONYMOUS_SOURCE_DIVISOR);
            if self.at_resident_limit(limit, |_, resident| {
                resident.anonymous_source.as_ref() == Some(&bucket)
            }) {
                return Err(Refusal::unavailable(
                    RefusalReason::AnonymousSourceShareLimit,
                ));
            }
            Some(bucket)
        } else {
            None
        };
        Ok(Resident {
            attribution,
            references: 1,
            anonymous_source,
        })
    }
}
