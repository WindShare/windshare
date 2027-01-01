use crate::{
    Control, Mode, Rejection, SLOT_COUNT, SourceBucket,
    rate::{Pool, Registrations},
};
use core::time::Duration;
use windshare_relay_access::{AccountId, Issuer};

#[derive(Clone, Copy)]
pub enum Anonymous {
    Denied,
    Single,
    Both,
}

#[derive(Clone, Copy)]
pub enum Policy {
    Official,
    SelfHosted { anonymous: Anonymous },
}

/// Issued by the host after verifying a pairing ticket or checking local
/// device access. A relay ticket or a client-supplied ID is never a grant.
#[derive(Clone, Copy)]
pub enum Grant {
    Anonymous,
    Account {
        issuer: Issuer,
        account: AccountId,
        valid_until: Duration,
    },
    Device {
        principal: [u8; 16],
        valid_until: Duration,
    },
}

#[derive(Clone, Copy, Eq, PartialEq)]
pub enum Owner {
    Anonymous(SourceBucket),
    Account(Issuer, AccountId),
    Device([u8; 16]),
}

impl Owner {
    pub(crate) fn matches(self, other: Self) -> bool {
        // Roaming still requires the bearer token. Keep the original source
        // charged so a reconnect neither needs a free slot nor frees one.
        matches!((self, other), (Self::Anonymous(_), Self::Anonymous(_))) || self == other
    }
}

impl Policy {
    pub(crate) fn admit(
        self,
        now: Duration,
        source: SourceBucket,
        grant: Grant,
    ) -> Result<Owner, Rejection> {
        match (self, grant) {
            (
                Self::SelfHosted {
                    anonymous: Anonymous::Denied,
                },
                Grant::Anonymous,
            ) => Err(Rejection::Forbidden),
            (_, Grant::Anonymous) => Ok(Owner::Anonymous(source)),
            (
                Self::Official,
                Grant::Account {
                    issuer,
                    account,
                    valid_until,
                },
            ) if now < valid_until => Ok(Owner::Account(issuer, account)),
            (
                Self::SelfHosted { .. },
                Grant::Device {
                    principal,
                    valid_until,
                },
            ) if now < valid_until => Ok(Owner::Device(principal)),
            _ => Err(Rejection::Forbidden),
        }
    }

    pub(crate) fn authorize(
        self,
        now: Duration,
        source: SourceBucket,
        grant: Grant,
        command: Control,
        registrations: &mut Pool<Registrations>,
    ) -> Result<Control, Rejection> {
        // Stale grants may still give capacity back, never extend it.
        if matches!(command, Control::Release(_)) {
            return Ok(command);
        }
        let owner = self.admit(now, source, grant)?;
        if let Control::Register(mode) = command {
            if !self.permits(owner, mode) {
                return Err(Rejection::Forbidden);
            }
            if !registrations.register(now, source) {
                return Err(Rejection::Throttled);
            }
        }
        Ok(command)
    }

    fn permits(self, owner: Owner, mode: Mode) -> bool {
        !matches!((owner, mode), (Owner::Anonymous(_), Mode::Reusable))
            || matches!(
                self,
                Self::SelfHosted {
                    anonymous: Anonymous::Both
                }
            )
    }
}

/// Occupancy includes pending activation and detached leases until expiry.
#[derive(Clone, Copy)]
pub struct Quotas {
    pub anonymous_per_source: u16,
    pub per_account: u16,
    pub per_device: u16,
    pub reusable: u16,
}

impl Default for Quotas {
    fn default() -> Self {
        Self {
            anonymous_per_source: 4,
            per_account: 16,
            per_device: 16,
            reusable: SLOT_COUNT / 2,
        }
    }
}

impl Quotas {
    pub(crate) fn limit(self, owner: Owner) -> usize {
        usize::from(match owner {
            Owner::Anonymous(_) => self.anonymous_per_source,
            Owner::Account(..) => self.per_account,
            Owner::Device(_) => self.per_device,
        })
    }
}
