use super::{Attribution, Refusal, RefusalReason, Service, ShareId, State};
use crate::connection::CapacityTier;
use std::{
    net::IpAddr,
    sync::atomic::{AtomicBool, Ordering},
};
use windshare_relay_access::source::SourceBucket;
use windshare_relay_core::access::RegistrationDecision;

// Leave room for other networks while accommodating many senders behind one NAT.
const ANONYMOUS_SOURCE_DIVISOR: usize = 4;

pub(super) const fn anonymous_source_limit(capacity: usize) -> usize {
    capacity.div_ceil(ANONYMOUS_SOURCE_DIVISOR)
}

#[derive(Clone, Copy, Default)]
pub(in crate::node) struct ResidentRefusals {
    pub global: u64,
    pub principal: u64,
    pub anonymous_source: u64,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum ResidentOwner {
    Attributed(Attribution),
    // The original sender's bucket outlives its socket but never goes to disk;
    // restored anonymous shares remain unbound until a proven sender resume.
    Anonymous(Option<SourceBucket>),
}

impl ResidentOwner {
    const fn attribution(self) -> Attribution {
        match self {
            Self::Attributed(attribution) => attribution,
            Self::Anonymous(_) => Attribution::Anonymous,
        }
    }

    const fn from_restored(attribution: Attribution) -> Self {
        match attribution {
            Attribution::Anonymous => Self::Anonymous(None),
            other => Self::Attributed(other),
        }
    }

    const fn anonymous_bucket(self) -> Option<SourceBucket> {
        match self {
            Self::Anonymous(bucket) => bucket,
            Self::Attributed(_) => None,
        }
    }

    const fn source_bound(self) -> bool {
        !matches!(self, Self::Anonymous(None))
    }
}

pub(super) struct Resident {
    owner: ResidentOwner,
    references: usize,
}

impl Resident {
    pub(super) const fn attribution(&self) -> Attribution {
        self.owner.attribution()
    }
}

struct AdmitFailure {
    refusal: Refusal,
    source_limit: Option<(SourceBucket, usize)>,
}

/// A resident share owns its slot across receiver joins and sender reconnects.
pub struct Residency {
    access: Service,
    share: ShareId,
    attribution: Attribution,
    // Fresh reserves and attributed shares need no write-lock update on REGISTERED.
    source_bound: AtomicBool,
}

impl Residency {
    pub const fn attribution(&self) -> Attribution {
        self.attribution
    }

    pub(crate) fn role_tier(&self) -> CapacityTier {
        self.access.read().policy.tier_for(self.attribution)
    }

    pub(crate) fn sender_registered(&self, source: IpAddr) {
        if self.source_bound.load(Ordering::Acquire) {
            return;
        }
        // A restored share has no source until a sender proves ownership. Never
        // refuse its resume or move a live charge when the sender changes networks.
        let bucket = SourceBucket::from_ip(source);
        let mut state = self.access.write();
        let bound_now = if let ResidentOwner::Anonymous(slot @ None) = &mut state
            .residents
            .get_mut(&self.share)
            .expect("resident lease")
            .owner
        {
            *slot = Some(bucket);
            true
        } else {
            false
        };
        drop(state);
        self.source_bound.store(true, Ordering::Release);
        if bound_now {
            tracing::debug!(
                event = "restored_anonymous_share_source_bound",
                share = ?self.share,
                %source,
                %bucket,
            );
        }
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
        let entry = state.residents.entry(share).or_insert_with(|| Resident {
            owner: ResidentOwner::from_restored(attribution),
            references: 0,
        });
        if entry.attribution() != attribution {
            return Err(RegistrationDecision::Denied);
        }
        entry.references += 1;
        let source_bound = entry.owner.source_bound();
        drop(state);
        Ok(Residency {
            access: self.clone(),
            share,
            attribution,
            source_bound: AtomicBool::new(source_bound),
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
        let source_bound = if let Some(existing) = state.residents.get_mut(&share) {
            if existing.attribution() != attribution {
                return Err(Refusal::denied(RefusalReason::AttributionMismatch));
            }
            existing.references += 1;
            existing.owner.source_bound()
        } else {
            match state.admit_new_resident(share, attribution, source) {
                Ok(resident) => {
                    let bound = resident.owner.source_bound();
                    state.residents.insert(share, resident);
                    bound
                }
                Err(failure) => {
                    drop(state);
                    if let Some((bucket, limit)) = failure.source_limit {
                        tracing::debug!(
                            event = "anonymous_source_share_limit_reached",
                            ?share,
                            %source,
                            %bucket,
                            limit,
                        );
                    }
                    return Err(failure.refusal);
                }
            }
        };
        drop(state);
        Ok(Residency {
            access: self.clone(),
            share,
            attribution,
            source_bound: AtomicBool::new(source_bound),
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
        &mut self,
        share: ShareId,
        attribution: Attribution,
        source: IpAddr,
    ) -> Result<Resident, AdmitFailure> {
        let tier = self.policy.tier_for(attribution);
        if tier == CapacityTier::Standard {
            let principal = attribution.principal(*share.as_bytes());
            if self.at_resident_limit(self.policy.shares_per_principal, |id, resident| {
                resident.attribution().principal(*id.as_bytes()) == principal
            }) {
                self.resident_refusals.principal += 1;
                return Err(AdmitFailure {
                    refusal: Refusal::unavailable(RefusalReason::PrincipalShareLimit),
                    source_limit: None,
                });
            }
        }
        let capacity = self.share_limit(tier);
        if self.residents.len() >= capacity {
            self.resident_refusals.global += 1;
            return Err(AdmitFailure {
                refusal: Refusal::unavailable(RefusalReason::ResidentShareCapacity),
                source_limit: None,
            });
        }
        let owner = if attribution == Attribution::Anonymous {
            let bucket = SourceBucket::from_ip(source);
            let limit = anonymous_source_limit(capacity);
            if self.at_resident_limit(limit, |_, resident| {
                resident.owner.anonymous_bucket() == Some(bucket)
            }) {
                self.resident_refusals.anonymous_source += 1;
                return Err(AdmitFailure {
                    refusal: Refusal::unavailable(RefusalReason::AnonymousSourceShareLimit),
                    source_limit: Some((bucket, limit)),
                });
            }
            ResidentOwner::Anonymous(Some(bucket))
        } else {
            ResidentOwner::Attributed(attribution)
        };
        Ok(Resident {
            owner,
            references: 1,
        })
    }
}
