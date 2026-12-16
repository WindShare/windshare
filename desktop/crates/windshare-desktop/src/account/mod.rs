mod dialog;
mod dialog_view;
mod entry;
mod failure;
mod host;
mod notice;
mod registration;
mod review;
mod settings;
mod tracking;

pub use tracking::AccountSettingsState;

pub use dialog::{
    AccountDialog, AccountDialogEvent, AccountOrigin, AccountSource, PreviewAccountEdit,
};
pub use entry::AccountEntry;
pub use notice::account_status_summary;

use crate::localization::Text;
use registration::RegistrationIntent;
use review::ProfileField;
use windshare_host::{
    AccountAction, AccountFailure, AccountRecovery, AccountRequest, AccountState,
    AccountSubmissionError, AccountView, Model,
};

#[cfg(test)]
#[path = "account_tests.rs"]
mod tests;

// Navigation selects a page. An open editor also owns the account it was opened for.
pub type AccountPage = AccountScreen<()>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum AccountScreen<Target> {
    Overview,
    Registration,
    Login,
    Credentials(Target),
    Nickname(Target),
    Email(EmailPurpose<Target>, EmailStep),
}

impl<Target> AccountScreen<Target> {
    pub(crate) fn map_target<T>(&self, map: impl FnOnce(&Target) -> T) -> AccountScreen<T> {
        match self {
            Self::Overview => AccountScreen::Overview,
            Self::Registration => AccountScreen::Registration,
            Self::Login => AccountScreen::Login,
            Self::Credentials(target) => AccountScreen::Credentials(map(target)),
            Self::Nickname(target) => AccountScreen::Nickname(map(target)),
            Self::Email(EmailPurpose::Registration, step) => {
                AccountScreen::Email(EmailPurpose::Registration, *step)
            }
            Self::Email(EmailPurpose::Profile(target), step) => {
                AccountScreen::Email(EmailPurpose::Profile(map(target)), *step)
            }
        }
    }

    pub(crate) const fn target(&self) -> Option<&Target> {
        match self {
            Self::Credentials(target)
            | Self::Nickname(target)
            | Self::Email(EmailPurpose::Profile(target), _) => Some(target),
            _ => None,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EmailPurpose<Target = ()> {
    Registration,
    Profile(Target),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EmailStep {
    Address,
    Code,
}

impl<Target> EmailPurpose<Target> {
    pub(crate) const fn has_code(&self, view: &AccountView) -> bool {
        match self {
            Self::Registration => {
                matches!(view.status.recovery, Some(AccountRecovery::EnterEmailCode))
            }
            Self::Profile(_) => view.status.pending_email.is_some(),
        }
    }

    pub(crate) const fn step(&self, view: &AccountView) -> EmailStep {
        if self.has_code(view) {
            EmailStep::Code
        } else {
            EmailStep::Address
        }
    }

    pub(crate) const fn entry(self, view: &AccountView) -> AccountScreen<Target> {
        let step = self.step(view);
        AccountScreen::Email(self, step)
    }
}

impl AccountPage {
    pub(crate) const fn title(self, view: &AccountView) -> Text {
        if let Some(field) = ProfileField::pending(self, view) {
            return match field {
                ProfileField::Nickname => Text::ReviewNickname,
                ProfileField::Email => Text::ReviewEmail,
            };
        }
        match self {
            Self::Overview | Self::Registration => Text::Account,
            Self::Login => Text::LoginExisting,
            Self::Credentials(()) if view.status.username.is_empty() => Text::SetAccountLogin,
            Self::Credentials(()) => Text::EditAccountLogin,
            Self::Nickname(()) if view.status.profile.nickname.is_none() => Text::SetNickname,
            Self::Nickname(()) => Text::EditNickname,
            Self::Email(EmailPurpose::Profile(()), EmailStep::Address)
                if view.status.profile.email.is_empty() =>
            {
                Text::SetProfileEmail
            }
            Self::Email(EmailPurpose::Profile(()), EmailStep::Address) => Text::EditProfileEmail,
            Self::Email(_, _) => Text::AccountEmail,
        }
    }

    pub(crate) const fn matches_pending_action(self, action: AccountAction) -> bool {
        matches!(
            (self, action),
            (Self::Registration, AccountAction::Register)
                | (
                    Self::Registration | Self::Email(EmailPurpose::Registration, _),
                    AccountAction::Resume
                )
                | (Self::Login, AccountAction::Login)
                | (Self::Credentials(()), AccountAction::Password)
                | (Self::Nickname(()), AccountAction::Nickname)
                | (
                    Self::Email(EmailPurpose::Registration, EmailStep::Address),
                    AccountAction::Email
                )
                | (
                    Self::Email(EmailPurpose::Registration, EmailStep::Code),
                    AccountAction::Verify
                )
                | (
                    Self::Email(EmailPurpose::Profile(()), EmailStep::Address),
                    AccountAction::RequestProfileEmail
                )
                | (
                    Self::Email(EmailPurpose::Profile(()), EmailStep::Code),
                    AccountAction::ConfirmProfileEmail
                )
        )
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum AccountFormError {
    AccountChanged,
    Submission {
        action: AccountAction,
        error: AccountSubmissionError,
    },
    Command {
        id: String,
        receipt: AccountFailure,
    },
}

impl AccountFormError {
    fn for_request(model: &Model, tracked: &str) -> Option<Self> {
        let view = model.account.as_ref()?;
        match &model.account_request {
            AccountRequest::Rejected { id, action, error } if id == tracked => {
                Some(Self::Submission {
                    action: *action,
                    error: error.clone(),
                })
            }
            AccountRequest::Failed { id, error } if id == tracked => {
                let receipt = view.command_feedback(id, error)?;
                Some(Self::Command {
                    id: id.clone(),
                    receipt: receipt.clone(),
                })
            }
            _ => None,
        }
    }
}

const fn rate_limit_retry_scheduled(view: &AccountView) -> bool {
    matches!(view.status.recovery, Some(AccountRecovery::WaitForRetry))
        && matches!(
            view.status.failure,
            Some(windshare_host::AccountIssue {
                code: windshare_host::AccountFailureCode::RateLimited { .. },
                ..
            })
        )
}

pub const fn can_register_account(view: &AccountView, busy: bool) -> bool {
    !busy
        && view.status.signed_out()
        && !rate_limit_retry_scheduled(view)
        && match view.status.state {
            AccountState::Registering { .. } | AccountState::StorageError => false,
            AccountState::EmailRequired | AccountState::Denied => {
                RegistrationIntent::for_view(view).is_lookup()
            }
            _ => true,
        }
}
