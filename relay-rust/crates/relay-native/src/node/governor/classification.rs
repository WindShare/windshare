use windshare_relay_access::{
    Principal,
    entitlement::{Allowance, Class, DAY_SECONDS, Entitlement},
};

/// Local reservations can change scheduling without invalidating the signed
/// allowance or triggering an entitlement lookup.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum SchedulingDecision {
    Fixed(Class),
    Authority(Allowance),
    LocalPriorityExhausted,
}

impl SchedulingDecision {
    pub(super) const fn class(self) -> Class {
        match self {
            Self::Fixed(class) => class,
            Self::Authority(allowance) => Entitlement::class(allowance),
            Self::LocalPriorityExhausted => Class::Standard,
        }
    }

    pub(super) const fn authority_allowance(self) -> Option<Allowance> {
        match self {
            Self::Fixed(_) => None,
            Self::Authority(allowance) => Some(allowance),
            Self::LocalPriorityExhausted => Some(Allowance::Available),
        }
    }

    pub(super) const fn reason(self) -> &'static str {
        match self {
            Self::Fixed(_) => "fixed_policy",
            Self::Authority(Allowance::Available) => "priority_available",
            Self::Authority(Allowance::PrioritySpent) => "authority_priority_exhausted",
            Self::Authority(Allowance::Spent) => "daily_data_exhausted",
            Self::Authority(Allowance::Stale) => "stale_entitlement",
            Self::LocalPriorityExhausted => "local_priority_exhausted",
        }
    }
}

#[derive(Default)]
pub(super) struct ClassChanges {
    pub(super) pruning: crate::node::access::QuotaPruning,
    pub(super) reclassified: Vec<Reclassification>,
}

#[derive(Debug, Eq, PartialEq)]
pub(super) struct Reclassification {
    pub(super) principal: Principal,
    pub(super) from: Class,
    pub(super) decision: SchedulingDecision,
    pub(super) applied_at: u64,
}

impl Reclassification {
    pub(super) fn log(self) {
        let Self {
            principal,
            from,
            decision,
            applied_at,
        } = self;
        if let Principal::Account { issuer, account } = principal {
            tracing::info!(
                event = "governor_principal_reclassified",
                ?issuer, ?account, day = applied_at / DAY_SECONDS,
                applied_at, ?from,
                authority_allowance = ?decision.authority_allowance(),
                effective_class = ?decision.class(),
                reason = decision.reason(),
            );
        } else {
            tracing::info!(
                event = "governor_principal_reclassified",
                ?principal, ?from, effective_class = ?decision.class(), applied_at,
            );
        }
    }
}
