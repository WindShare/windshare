use super::payments::Payment;
use crate::localization::Text;
use std::time::{Duration, SystemTime};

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
    Checking { operation: usize },
    Invalid,
    Unavailable,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Expiration {
    Never,
    At(SystemTime),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ExpirationCheck {
    NoDeadline,
    Pending { remaining: Duration },
    Expired,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Activation {
    pub plan: Plan,
    pub payment: Payment,
    pub expires: Expiration,
}

impl Activation {
    pub fn new(plan: Plan, payment: Payment, now: SystemTime) -> Self {
        let expires = match plan {
            Plan::Month => Expiration::At(now + MONTH_DURATION),
            Plan::LongTerm => Expiration::Never,
        };
        Self {
            plan,
            payment,
            expires,
        }
    }

    pub fn is_active(self, now: SystemTime) -> bool {
        match self.expires {
            Expiration::Never => true,
            Expiration::At(deadline) => now < deadline,
        }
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

    pub const fn has_deadline(self) -> bool {
        matches!(
            self.activation,
            Some(Activation {
                expires: Expiration::At(_),
                ..
            })
        )
    }

    pub fn check_expiration(&mut self, now: SystemTime) -> ExpirationCheck {
        let Some(Activation {
            expires: Expiration::At(deadline),
            ..
        }) = self.activation
        else {
            return ExpirationCheck::NoDeadline;
        };
        if let Ok(remaining) = deadline.duration_since(now)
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
        if let Some(Activation { plan, payment, .. }) = self.activation {
            self.page = Page::Enabled { plan, payment };
        }
    }

    pub fn enable(&mut self, plan: Plan, payment: Payment, now: SystemTime) -> Activation {
        let activation = Activation::new(plan, payment, now);
        self.activation = Some(activation);
        self.page = Page::ActivationComplete(plan);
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
        status: Redemption,
    },
    ActivationComplete(Plan),
    Enabled {
        plan: Plan,
        payment: Payment,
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
            }
            | Self::Redeem {
                status: Redemption::Checking { operation },
                ..
            } => Some(operation),
            _ => None,
        }
    }

    pub const fn cancel_pending(&mut self) {
        match self {
            Self::Checkout { confirmation, .. } => {
                if let Confirmation::Checking { attempt, .. } = *confirmation {
                    *confirmation = match attempt {
                        Attempt::Initial => Confirmation::Ready,
                        Attempt::Retry => Confirmation::Unconfirmed,
                    };
                }
            }
            Self::Redeem { status, .. } if matches!(status, Redemption::Checking { .. }) => {
                *status = Redemption::Ready;
            }
            _ => {}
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
