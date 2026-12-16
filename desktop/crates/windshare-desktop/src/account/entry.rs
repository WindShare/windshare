use super::{AccountPage, AccountScreen, EmailPurpose, EmailStep, RegistrationIntent};
use crate::localization::Text;
use windshare_host::{AccountState, AccountView};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum AccountEntry {
    Overview,
    PendingLogin,
    Registration(RegistrationIntent),
    RegistrationProgress,
    Email(EmailStep),
}

impl AccountEntry {
    // A retained login is a separate offer. It never changes the setup step
    // owned by the current device, even when both can authorize a share.
    pub(super) const fn for_selection(view: &AccountView) -> Self {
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
            | AccountState::TemporarilyUnavailable
                if view.status.signed_out() =>
            {
                Self::Registration(RegistrationIntent::Create)
            }
            _ => Self::Overview,
        }
    }

    pub(super) const fn for_account(view: &AccountView) -> Self {
        if view.status.pending_login.is_some() {
            Self::PendingLogin
        } else {
            Self::for_selection(view)
        }
    }

    pub(super) fn available(self, view: &AccountView) -> bool {
        match self {
            Self::PendingLogin => view.status.pending_login.is_some(),
            _ => self == Self::for_selection(view),
        }
    }

    pub(super) const fn page<Target>(self) -> AccountScreen<Target> {
        match self {
            Self::Overview => AccountScreen::Overview,
            Self::PendingLogin => AccountScreen::PendingLogin,
            Self::Registration(_) | Self::RegistrationProgress => AccountScreen::Registration,
            Self::Email(step) => AccountScreen::Email(EmailPurpose::Registration, step),
        }
    }

    pub(crate) const fn label(self, view: &AccountView) -> Text {
        match self {
            Self::Overview => Text::ViewAccount,
            Self::PendingLogin => AccountPage::PendingLogin.title(view),
            Self::Registration(RegistrationIntent::Create) => Text::SetUpAccount,
            Self::Registration(intent) => intent.label(false),
            Self::RegistrationProgress => Text::ViewRegistrationProgress,
            Self::Email(_) => Text::AccountEmail,
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct ShareAccountEntries {
    pub(crate) primary: AccountEntry,
    pub(crate) alternative: Option<AccountEntry>,
}

impl ShareAccountEntries {
    const fn single(primary: AccountEntry) -> Self {
        Self {
            primary,
            alternative: None,
        }
    }

    pub(crate) const fn for_view(view: &AccountView) -> Self {
        use AccountEntry::{Email, PendingLogin, Registration, RegistrationProgress};

        let current = AccountEntry::for_selection(view);
        if view.status.pending_login.is_none() {
            return Self::single(current);
        }
        if !view.status.signed_out() || matches!(view.status.state, AccountState::StorageError) {
            return Self::single(PendingLogin);
        }
        // Prefer work the user has already started. A fresh challenge alone
        // is automatic discovery and says nothing about their intent to register.
        match (current, view.status.state) {
            (
                Email(EmailStep::Code)
                | Registration(RegistrationIntent::Check | RegistrationIntent::Finish),
                _,
            ) => Self {
                primary: current,
                alternative: Some(PendingLogin),
            },
            (Email(EmailStep::Address), _)
            | (Registration(RegistrationIntent::Create), AccountState::RegistrationRequired) => {
                Self {
                    primary: PendingLogin,
                    alternative: Some(current),
                }
            }
            (RegistrationProgress, _) => Self::single(current),
            _ => Self::single(PendingLogin),
        }
    }
}
