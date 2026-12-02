use super::payments::Payment;
use crate::localization::Text;
use std::{
    num::NonZeroU32,
    time::{Duration, SystemTime},
};

pub const CONFIRM_DELAY: Duration = Duration::from_millis(2400);
pub const ENABLE_DELAY: Duration = Duration::from_millis(1600);
pub const REDEEM_DELAY: Duration = Duration::from_millis(1800);
pub const MONTH_DURATION: Duration = Duration::from_hours(30 * 24);
pub const PREVIEW_CODE: &str = "SUPER-PREVIEW";
pub const OFFLINE_CODE: &str = "OFFLINE-PREVIEW";

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Plan {
    Month,
    #[default]
    LongTerm,
}

impl Plan {
    pub const fn label(self) -> Text {
        match self {
            Self::Month => Text::SuperMonth,
            Self::LongTerm => Text::SuperLongTerm,
        }
    }

    pub const fn price(self) -> &'static str {
        match self {
            Self::Month => "4.9",
            Self::LongTerm => "9.9",
        }
    }

    pub const fn code(self) -> &'static str {
        match self {
            Self::Month => "month",
            Self::LongTerm => "long_term",
        }
    }

    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "month" => Some(Self::Month),
            "long_term" => Some(Self::LongTerm),
            _ => None,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Attempt {
    Initial,
    Retry,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Confirmation {
    Ready,
    Checking { operation: usize, attempt: Attempt },
    Unconfirmed,
}

impl Confirmation {
    pub const fn busy(self) -> bool {
        matches!(self, Self::Checking { .. })
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Redemption {
    Ready,
    Checking,
    AlreadyLongTerm,
    RateLimited {
        retry_after_seconds: Option<NonZeroU32>,
    },
    Invalid,
    Unavailable,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FocusTarget {
    Primary,
    CodeInput,
    Container,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Entitlement {
    Month { expires: SystemTime },
    LongTerm,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ExpirationCheck {
    NoDeadline,
    Pending { remaining: Duration },
    Expired,
}

impl Entitlement {
    pub const fn plan(self) -> Plan {
        match self {
            Self::Month { .. } => Plan::Month,
            Self::LongTerm => Plan::LongTerm,
        }
    }

    pub fn is_active(self, now: SystemTime) -> bool {
        match self {
            Self::Month { expires } => now < expires,
            Self::LongTerm => true,
        }
    }

    fn extend(existing: Option<Self>, plan: Plan, now: SystemTime) -> Self {
        let base = match (existing, plan) {
            (Some(Self::LongTerm), _) | (_, Plan::LongTerm) => return Self::LongTerm,
            (Some(Self::Month { expires }), Plan::Month) => expires.max(now),
            (None, Plan::Month) => now,
        };
        // Promote to LongTerm rather than panicking if wall-clock addition overflows SystemTime.
        base.checked_add(MONTH_DURATION)
            .map_or(Self::LongTerm, |expires| Self::Month { expires })
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Activation {
    Purchased {
        entitlement: Entitlement,
        payment: Payment,
    },
    Redeemed {
        entitlement: Entitlement,
    },
}

impl Activation {
    #[cfg(test)]
    pub fn new(plan: Plan, payment: Payment, now: SystemTime) -> Self {
        Self::extend(None, plan, payment, now)
    }

    pub fn extend(existing: Option<Self>, plan: Plan, payment: Payment, now: SystemTime) -> Self {
        let entitlement = Entitlement::extend(existing.map(Self::entitlement), plan, now);
        Self::Purchased {
            entitlement,
            payment,
        }
    }

    pub const fn plan(self) -> Plan {
        self.entitlement().plan()
    }

    pub const fn entitlement(self) -> Entitlement {
        match self {
            Self::Purchased { entitlement, .. } | Self::Redeemed { entitlement } => entitlement,
        }
    }

    pub const fn payment(self) -> Option<Payment> {
        match self {
            Self::Purchased { payment, .. } => Some(payment),
            Self::Redeemed { .. } => None,
        }
    }

    pub fn is_active(self, now: SystemTime) -> bool {
        self.entitlement().is_active(now)
    }
}

#[derive(Clone, Copy, Debug, Default)]
pub struct State {
    pub page: Page,
    // Browsing another purchase must not replace the activation restored by the avatar entry.
    activation: Option<Activation>,
}

impl State {
    pub fn with_activation(activation: Option<Activation>) -> Self {
        Self {
            page: Page::default(),
            activation,
        }
    }

    pub const fn enabled(self) -> bool {
        self.activation.is_some()
    }

    pub const fn activation(self) -> Option<Activation> {
        self.activation
    }

    pub fn has_deadline(self) -> bool {
        matches!(
            self.activation.map(Activation::entitlement),
            Some(Entitlement::Month { .. })
        )
    }

    pub fn has_long_term(self) -> bool {
        self.activation.map(Activation::plan) == Some(Plan::LongTerm)
    }

    pub fn check_expiration(&mut self, now: SystemTime) -> ExpirationCheck {
        let Some(Entitlement::Month { expires }) = self.activation.map(Activation::entitlement)
        else {
            return ExpirationCheck::NoDeadline;
        };
        if let Ok(remaining) = expires.duration_since(now)
            && !remaining.is_zero()
        {
            return ExpirationCheck::Pending { remaining };
        }
        self.activation = None;
        if matches!(
            self.page,
            Page::Enabled { .. } | Page::ActivationComplete(_)
        ) {
            self.page = Page::default();
        }
        ExpirationCheck::Expired
    }

    pub const fn enter(&mut self) {
        if let Some(activation) = self.activation {
            self.page = Page::Enabled {
                plan: activation.plan(),
                payment: activation.payment(),
            };
        }
    }

    pub const fn can_start_sharing(self) -> bool {
        matches!(self.page, Page::ActivationComplete(_))
    }

    pub const fn open_checkout(&mut self, plan: Plan, payment: Payment) {
        self.page = Page::Checkout {
            plan,
            payment,
            confirmation: Confirmation::Ready,
        };
    }

    pub const fn return_to_checkout(&mut self, default_payment: Payment) -> bool {
        let Page::Enabled { plan, payment } = self.page else {
            return false;
        };
        let payment = match payment {
            Some(payment) => payment,
            None => default_payment,
        };
        self.open_checkout(plan, payment);
        true
    }

    pub fn enable(&mut self, plan: Plan, payment: Payment, now: SystemTime) -> Activation {
        let activation = Activation::extend(self.activation, plan, payment, now);
        self.install(activation)
    }

    pub fn redeem(&mut self, plan: Plan, now: SystemTime) -> Activation {
        // A late redemption cannot improve an existing long-term entitlement;
        // preserve the original activation record (including any payment method).
        if let Some(existing) = self.activation
            && existing.entitlement() == Entitlement::LongTerm
        {
            return self.install(existing);
        }
        let entitlement =
            Entitlement::extend(self.activation.map(Activation::entitlement), plan, now);
        self.install(Activation::Redeemed { entitlement })
    }

    const fn install(&mut self, activation: Activation) -> Activation {
        self.activation = Some(activation);
        self.page = Page::ActivationComplete(activation.plan());
        activation
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Page {
    Offer(Plan),
    Checkout {
        plan: Plan,
        payment: Payment,
        confirmation: Confirmation,
    },
    Redeem {
        plan: Plan,
    },
    ActivationComplete(Plan),
    Enabled {
        plan: Plan,
        payment: Option<Payment>,
    },
}

impl Default for Page {
    fn default() -> Self {
        Self::Offer(Plan::default())
    }
}

impl Page {
    pub const fn plan(self) -> Plan {
        match self {
            Self::Offer(plan)
            | Self::ActivationComplete(plan)
            | Self::Enabled { plan, .. }
            | Self::Checkout { plan, .. }
            | Self::Redeem { plan, .. } => plan,
        }
    }

    pub const fn operation(self) -> Option<usize> {
        match self {
            Self::Checkout {
                confirmation: Confirmation::Checking { operation, .. },
                ..
            } => Some(operation),
            _ => None,
        }
    }

    pub const fn cancel_pending(&mut self) {
        if let Self::Checkout { confirmation, .. } = self
            && let Confirmation::Checking { attempt, .. } = *confirmation
        {
            *confirmation = match attempt {
                Attempt::Initial => Confirmation::Ready,
                Attempt::Retry => Confirmation::Unconfirmed,
            };
        }
    }

    pub const fn focus_target(self, can_edit_code: bool) -> FocusTarget {
        match self {
            Self::Offer(_) | Self::ActivationComplete(_) | Self::Enabled { .. } => {
                FocusTarget::Primary
            }
            Self::Checkout { confirmation, .. } => {
                if confirmation.busy() {
                    FocusTarget::Container
                } else {
                    FocusTarget::Primary
                }
            }
            Self::Redeem { .. } => {
                if can_edit_code {
                    FocusTarget::CodeInput
                } else {
                    FocusTarget::Container
                }
            }
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub enum Action {
    SelectPlan(Plan),
    Checkout,
    SelectPayment(Payment),
    Confirm,
    Back,
    Redeem,
    SubmitCode,
    StartSharing,
    ReturnToCheckout,
}

#[cfg(test)]
#[path = "state_tests.rs"]
mod tests;
