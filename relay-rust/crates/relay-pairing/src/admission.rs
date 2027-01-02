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
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
pub enum Grant {
    Anonymous,
    Account {
        issuer: Issuer,
        generation: u64,
        account: AccountId,
        valid_until: Duration,
    },
    Device {
        principal: [u8; 16],
        valid_until: Duration,
    },
}

#[derive(Clone, Copy, Eq, PartialEq)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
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
    fn accepts(self, owner: Owner) -> bool {
        match owner {
            Owner::Anonymous(_) => !matches!(
                self,
                Self::SelfHosted {
                    anonymous: Anonymous::Denied
                }
            ),
            Owner::Account(..) => matches!(self, Self::Official),
            Owner::Device(_) => matches!(self, Self::SelfHosted { .. }),
        }
    }

    pub(crate) fn admit(
        self,
        now: Duration,
        source: SourceBucket,
        grant: Grant,
    ) -> Result<Owner, Rejection> {
        let owner = match grant {
            Grant::Anonymous => Owner::Anonymous(source),
            Grant::Account {
                issuer,
                account,
                valid_until,
                ..
            } if now < valid_until => Owner::Account(issuer, account),
            Grant::Device {
                principal,
                valid_until,
            } if now < valid_until => Owner::Device(principal),
            _ => return Err(Rejection::Forbidden),
        };
        self.accepts(owner)
            .then_some(owner)
            .ok_or(Rejection::Forbidden)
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

    pub(crate) fn permits(self, owner: Owner, mode: Mode) -> bool {
        if matches!((owner, mode), (Owner::Anonymous(_), Mode::Reusable)) {
            matches!(
                self,
                Self::SelfHosted {
                    anonymous: Anonymous::Both
                }
            )
        } else {
            self.accepts(owner)
        }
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
