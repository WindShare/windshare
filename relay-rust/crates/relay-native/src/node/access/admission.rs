use super::{BoundAccount, Service, State, devices::CredentialEntry};
use crate::connection::CapacityTier;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use std::sync::Arc;
use windshare_relay_access::{
    Attribution, CredentialId, Digest,
    entitlement::{Allowance, Class},
    ticket::{MAX_TICKET_BYTES, Ticket, VerificationError, VerifiedTicket},
    trust::Error,
};
use windshare_relay_core::{access::RegistrationDecision, identifiers::ShareId};

const ENCODED_SIGNATURE_BYTES: usize = (ed25519_dalek::SIGNATURE_LENGTH * 4).div_ceil(3);
const MAX_ENCODED_TICKET_BYTES: usize = (MAX_TICKET_BYTES * 4).div_ceil(3);

#[derive(Clone)]
pub struct Bearer {
    digest: Digest,
    ticket: TicketEvidence,
}

#[derive(Clone)]
enum TicketEvidence {
    Absent,
    Unverified(Arc<str>),
    Verified(Arc<VerifiedTicket>),
}

impl Bearer {
    pub(crate) fn new(token: &str) -> Self {
        let ticket =
            if (ENCODED_SIGNATURE_BYTES + 1..=MAX_ENCODED_TICKET_BYTES).contains(&token.len()) {
                TicketEvidence::Unverified(token.into())
            } else {
                TicketEvidence::Absent
            };
        Self {
            digest: Digest::of(token.as_bytes()),
            ticket,
        }
    }

    fn ticket_proof(
        &self,
        access: &Service,
        now: u64,
    ) -> Result<Arc<VerifiedTicket>, VerificationError> {
        match &self.ticket {
            TicketEvidence::Absent => Err(Error::Encoding.into()),
            TicketEvidence::Verified(ticket) => Ok(Arc::clone(ticket)),
            TicketEvidence::Unverified(encoded) => {
                let signed = URL_SAFE_NO_PAD
                    .decode(encoded.as_bytes())
                    .map_err(|_| Error::Encoding)?;
                VerifiedTicket::verify_with(&signed, now, |issuer| {
                    let state = access.read();
                    if state.active_issuers.contains(&issuer) {
                        state.authorities.trusted.generation(issuer)
                    } else {
                        None
                    }
                })
                .map(Arc::new)
            }
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum RefusalReason {
    ConnectionMissing,
    AnonymousDisabled,
    CredentialInactive,
    TicketEncoding,
    TicketLifetime,
    TicketSignature,
    TicketExpired,
    TicketUntrusted,
    TicketGenerationMismatch,
    NodePublicDisabled,
    NodeDraining,
    IssuerInactive,
    ShareBlocked,
    AccountBlocked,
    CredentialRevoked,
    PublicDailyBudgetExhausted,
    AttributionMismatch,
    PrincipalShareLimit,
    AnonymousSourceShareLimit,
    ResidentShareCapacity,
}

impl RefusalReason {
    pub(crate) const fn as_str(self) -> &'static str {
        match self {
            Self::ConnectionMissing => "connection_missing",
            Self::AnonymousDisabled => "anonymous_disabled",
            Self::CredentialInactive => "credential_inactive",
            Self::TicketEncoding => "ticket_encoding",
            Self::TicketLifetime => "ticket_lifetime",
            Self::TicketSignature => "ticket_signature",
            Self::TicketExpired => "ticket_expired",
            Self::TicketUntrusted => "ticket_untrusted",
            Self::TicketGenerationMismatch => "ticket_generation_mismatch",
            Self::NodeDraining => "node_draining",
            Self::NodePublicDisabled => "node_public_disabled",
            Self::IssuerInactive => "issuer_inactive",
            Self::ShareBlocked => "share_blocked",
            Self::AccountBlocked => "account_blocked",
            Self::CredentialRevoked => "credential_revoked",
            Self::PublicDailyBudgetExhausted => "public_daily_budget_exhausted",
            Self::AttributionMismatch => "attribution_mismatch",
            Self::PrincipalShareLimit => "principal_share_limit",
            Self::AnonymousSourceShareLimit => "anonymous_source_share_limit",
            Self::ResidentShareCapacity => "resident_share_capacity",
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub struct Refusal {
    pub decision: RegistrationDecision,
    pub reason: RefusalReason,
}

impl Refusal {
    pub const fn denied(reason: RefusalReason) -> Self {
        Self {
            decision: RegistrationDecision::Denied,
            reason,
        }
    }

    pub const fn unavailable(reason: RefusalReason) -> Self {
        Self {
            decision: RegistrationDecision::SERVICE_UNAVAILABLE,
            reason,
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub enum Authorization {
    Granted {
        attribution: Attribution,
        class: Class,
        allowance: Option<Allowance>,
    },
    Refused(Refusal),
}

enum AdmissionRefusal {
    Denied(RefusalReason),
    Ticket(VerificationError),
}

enum AuthorizedIdentity<'a> {
    Anonymous,
    Local {
        attribution: Attribution,
        entry: &'a CredentialEntry,
    },
    Ticket(Ticket),
}

impl AuthorizedIdentity<'_> {
    const fn attribution(&self) -> Attribution {
        match self {
            Self::Anonymous => Attribution::Anonymous,
            Self::Local { attribution, .. } => *attribution,
            Self::Ticket(ticket) => ticket.attribution(),
        }
    }
}

impl Service {
    // Pairing has no share identity. Only the local credential index may
    // establish device ownership, never a relay ticket or a claimed ID.
    pub(crate) fn pairing_grant(
        &self,
        credential: Option<Digest>,
        now: std::time::Duration,
    ) -> Result<windshare_relay_pairing::Grant, RefusalReason> {
        use windshare_relay_pairing::Grant;
        const VALIDITY: std::time::Duration = std::time::Duration::from_secs(60);
        let state = self.read();
        if state.admission() == super::NodeAdmission::Draining {
            return Err(RefusalReason::NodeDraining);
        }
        let Some(digest) = credential else {
            return state
                .anonymous()
                .then_some(Grant::Anonymous)
                .ok_or(RefusalReason::AnonymousDisabled);
        };
        let inactive = RefusalReason::CredentialInactive;
        let entry = state.credentials.get(digest).ok_or(inactive)?;
        let attribution = state.local_attribution(entry).ok_or(inactive)?;
        if let Some(reason) = state.denial(super::Resource::Pairing, attribution) {
            return Err(reason);
        }
        let principal = entry.value.principal;
        drop(state);
        Ok(Grant::Device {
            principal,
            valid_until: now.saturating_add(VALIDITY),
        })
    }

    pub(crate) fn control_tier(
        &self,
        share: ShareId,
        bearer: Option<&mut Bearer>,
        now: u64,
    ) -> CapacityTier {
        let state = self.read();
        if let Some(tier) = state.known_control_tier(share, bearer.as_deref()) {
            return tier;
        }
        drop(state);
        let Some(bearer) = bearer else {
            return CapacityTier::Anonymous;
        };
        let Ok(proof) = bearer.ticket_proof(self, now) else {
            return CapacityTier::Anonymous;
        };

        let state = self.read();
        let tier = state
            .known_control_tier(share, Some(bearer))
            .unwrap_or_else(|| {
                state
                    .authorized_identity(share, Some(bearer), Some(Ok(proof.as_ref())), now)
                    .map_or(CapacityTier::Anonymous, |identity| {
                        state.policy.tier_for(identity.attribution())
                    })
            });
        drop(state);
        // Keep proof of the signature on this connection. Policy is checked again at REGISTER.
        bearer.ticket = TicketEvidence::Verified(proof);
        tier
    }

    pub(crate) fn may_offer_owner_reserve(&self, share: ShareId) -> bool {
        // An owner's STOP or RESUME can arrive while an actor is being rebuilt.
        // A hint never grants capacity: the retry must present a valid owner key.
        let state = self.read();
        state
            .resident_attribution(share)
            .is_none_or(|attribution| state.policy.owner(attribution))
    }

    pub(crate) fn egress_owner(
        &self,
        share: ShareId,
        bearer: Option<&Bearer>,
        forwarded: Option<Attribution>,
    ) -> Option<bool> {
        let state = self.read();
        // Receivers normally present no owner key. Once a share is registered,
        // its sender's attribution governs both directions and their controls.
        // An explicit bearer that does not match an active local credential
        // (such as an official account ticket) cannot represent an owner share.
        let attribution = forwarded
            .or_else(|| state.resident_attribution(share))
            .or_else(|| {
                let entry = state.credentials.get(bearer?.digest)?;
                state
                    .local_attribution(entry)
                    .filter(|value| !state.denied(share, *value))
            });
        let owner = attribution
            .map(|value| state.policy.owner(value))
            .or_else(|| bearer.map(|_| false));
        drop(state);
        owner
    }

    pub(crate) fn authorize(
        &self,
        share: ShareId,
        bearer: Option<&Bearer>,
        now: u64,
    ) -> Authorization {
        // A previously untrusted signing generation may have become available since upgrade.
        let proof = bearer.map(|bearer| bearer.ticket_proof(self, now));
        let proof = proof
            .as_ref()
            .map(|result| result.as_deref().map_err(|error| *error));
        let mut state = self.write();
        if state.admission() == super::NodeAdmission::Draining {
            return Authorization::Refused(Refusal::unavailable(RefusalReason::NodeDraining));
        }
        let identity = match state.authorized_identity(share, bearer, proof, now) {
            Ok(identity) => identity,
            Err(AdmissionRefusal::Denied(reason)) => {
                return Authorization::Refused(Refusal::denied(reason));
            }
            Err(AdmissionRefusal::Ticket(error)) => {
                return Authorization::Refused(state.ticket_refusal(share, error));
            }
        };
        let attribution = identity.attribution();
        match identity {
            AuthorizedIdentity::Anonymous => {}
            AuthorizedIdentity::Local { entry, .. } => entry.record_use(now.saturating_mul(1000)),
            AuthorizedIdentity::Ticket(ticket) => {
                if state.quotas.advance(
                    (ticket.issuer, ticket.account),
                    super::Quota::from_snapshot(ticket.entitlement, now),
                    now,
                ) {
                    self.bump_class_revision();
                }
            }
        }
        let (class, allowance) = state.scheduling_policy(attribution).class(now);
        drop(state);
        Authorization::Granted {
            attribution,
            class,
            allowance,
        }
    }
}

impl State {
    fn resident_attribution(&self, share: ShareId) -> Option<Attribution> {
        self.residents
            .get(&share)
            .map(super::residency::Resident::attribution)
    }

    fn known_control_tier(&self, share: ShareId, bearer: Option<&Bearer>) -> Option<CapacityTier> {
        let local = bearer.and_then(|bearer| self.credentials.get(bearer.digest));
        if let Some(attribution) = local
            .and_then(|entry| self.local_attribution(entry))
            .filter(|value| !self.denied(share, *value))
        {
            return Some(self.policy.tier_for(attribution));
        }

        // JOIN, RESUME and STOP normally arrive without a node credential. A
        // registered share can give them headroom over anonymous traffic, but
        // only the caller's own local credential can spend the owner reserve.
        if self.resident_attribution(share).is_some_and(|attribution| {
            attribution != Attribution::Anonymous && !self.denied(share, attribution)
        }) {
            return Some(CapacityTier::Standard);
        }
        local.map(|_| CapacityTier::Anonymous)
    }

    fn authorized_identity(
        &self,
        share: ShareId,
        bearer: Option<&Bearer>,
        proof: Option<Result<&VerifiedTicket, VerificationError>>,
        now: u64,
    ) -> Result<AuthorizedIdentity<'_>, AdmissionRefusal> {
        let identity = match bearer {
            None if self.anonymous() => AuthorizedIdentity::Anonymous,
            None => return Err(AdmissionRefusal::Denied(RefusalReason::AnonymousDisabled)),
            Some(bearer) => {
                if let Some(entry) = self.credentials.get(bearer.digest) {
                    AuthorizedIdentity::Local {
                        attribution: self
                            .local_attribution(entry)
                            .ok_or(AdmissionRefusal::Denied(RefusalReason::CredentialInactive))?,
                        entry,
                    }
                } else {
                    let ticket = proof
                        .ok_or(AdmissionRefusal::Denied(RefusalReason::TicketEncoding))?
                        .and_then(|proof| proof.current(&self.authorities.trusted, now))
                        .map_err(AdmissionRefusal::Ticket)?;
                    AuthorizedIdentity::Ticket(ticket)
                }
            }
        };
        if let Some(reason) = self.denial_reason(share, identity.attribution()) {
            return Err(AdmissionRefusal::Denied(reason));
        }
        Ok(identity)
    }

    fn ticket_refusal(&self, share: ShareId, error: VerificationError) -> Refusal {
        let VerificationError::GenerationMismatch {
            issuer,
            presented_generation,
            installed_generation,
        } = error
        else {
            let VerificationError::Invalid(error) = error else {
                unreachable!("non-mismatch verification error must be Invalid");
            };
            return Refusal::denied(match error {
                Error::Encoding => RefusalReason::TicketEncoding,
                Error::Lifetime => RefusalReason::TicketLifetime,
                Error::Signature => RefusalReason::TicketSignature,
                Error::Expired => RefusalReason::TicketExpired,
                Error::Untrusted | Error::Rollback => RefusalReason::TicketUntrusted,
            });
        };
        if !self.active_issuers.contains(&issuer) {
            return Refusal::denied(RefusalReason::IssuerInactive);
        }
        if matches!(
            self.admission(),
            super::NodeAdmission::AuthorityDisabled | super::NodeAdmission::ContributionDisabled
        ) {
            return Refusal::denied(RefusalReason::NodePublicDisabled);
        }
        if self.share_blocked(share) {
            return Refusal::denied(RefusalReason::ShareBlocked);
        }

        let direction = if presented_generation > installed_generation {
            "ticket_ahead"
        } else {
            "ticket_behind"
        };
        tracing::debug!(
            event = "ticket_generation_mismatch",
            ?share,
            ?issuer,
            presented_generation,
            installed_generation,
            direction,
        );
        Refusal::unavailable(RefusalReason::TicketGenerationMismatch)
    }

    // Device login binds a local key to account billing. It still follows
    // local device revocation, even when the account issuer is also trusted.
    pub(super) fn local_credential(&self, attribution: Attribution) -> Option<CredentialId> {
        match attribution {
            Attribution::Credential { credential, .. } => Some(credential),
            Attribution::Account {
                issuer,
                account,
                credential,
            } if self.credentials.account(credential) == Some(BoundAccount { issuer, account }) => {
                Some(credential)
            }
            _ => None,
        }
    }

    fn local_attribution(&self, entry: &CredentialEntry) -> Option<Attribution> {
        let key = &entry.value;
        let attribution = key.active_attribution()?;
        Some(
            self.credentials
                .account(key.id)
                .map_or(attribution, |binding| Attribution::Account {
                    issuer: binding.issuer,
                    account: binding.account,
                    credential: key.id,
                }),
        )
    }
}
