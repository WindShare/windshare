use super::{AccountScreen, EmailPurpose, EmailStep, RegistrationIntent};
use crate::localization::Text;
use windshare_host::{AccountState, AccountView};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum AccountEntry {
    Overview,
    Registration(RegistrationIntent),
    RegistrationProgress,
    Email(EmailStep),
}

impl AccountEntry {
    pub(crate) const fn for_view(view: &AccountView) -> Self {
        let intent = RegistrationIntent::for_view(view);
        if intent.is_lookup() {
            return Self::Registration(intent);
        }
        if RegistrationIntent::needs_email(view) {
            return Self::Email(EmailPurpose::<()>::Registration.step(view));
        }
        match view.status.state {
            AccountState::Registering { .. } => Self::RegistrationProgress,
            AccountState::PendingSetup
            | AccountState::RegistrationRequired
            | AccountState::RegistrationPaused
            | AccountState::TemporarilyUnavailable
                if view.status.signed_out() =>
            {
                Self::Registration(intent)
            }
            _ => Self::Overview,
        }
    }

    pub(super) fn available(self, view: &AccountView) -> bool {
        self == Self::for_view(view)
    }

    pub(super) const fn page<Target>(self) -> AccountScreen<Target> {
        match self {
            Self::Overview => AccountScreen::Overview,
            Self::Registration(_) | Self::RegistrationProgress => AccountScreen::Registration,
            Self::Email(step) => AccountScreen::Email(EmailPurpose::Registration, step),
        }
    }

    pub(crate) const fn label(self) -> Text {
        match self {
            Self::Overview => Text::ViewAccount,
            Self::Registration(RegistrationIntent::Create) => Text::SetUpAccount,
            Self::Registration(intent) => intent.label(false),
            Self::RegistrationProgress => Text::ViewRegistrationProgress,
            Self::Email(_) => Text::AccountEmail,
        }
    }
}
