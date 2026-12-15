mod dialog;
mod dialog_view;
mod failure;
mod host;
mod notice;
mod registration;
mod review;
mod settings;

pub use dialog::{
    AccountDialog, AccountDialogEvent, AccountOrigin, AccountSource, PreviewAccountEdit,
};
pub use notice::account_status_summary;

use crate::localization::Text;
use registration::RegistrationIntent;
use review::ProfileField;
use windshare_host::{
    AccountAction, AccountFailure, AccountRecovery, AccountRequest, AccountState,
    AccountSubmissionError, AccountView, LoginContext, Model,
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
    PendingLogin,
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
            Self::PendingLogin => AccountScreen::PendingLogin,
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

const fn login_completion_label(context: LoginContext) -> Text {
    match context {
        LoginContext::SelectedOnly | LoginContext::ShareReady => Text::FinishSwitch,
        LoginContext::SignedOut | LoginContext::SameAccount | LoginContext::SelectionUnknown => {
            Text::FinishLogin
        }
    }
}

impl<Target> AccountScreen<Target> {
    pub(crate) const fn entry(view: &AccountView) -> (Self, Text) {
        if let Some(pending) = &view.status.pending_login {
            return (Self::PendingLogin, login_completion_label(pending.context));
        }
        let intent = RegistrationIntent::for_view(view);
        if intent.is_lookup() {
            return (Self::Registration, intent.label(false));
        }
        if RegistrationIntent::needs_email(view) {
            return (EmailPurpose::Registration.entry(view), Text::AccountEmail);
        }
        match view.status.state {
            AccountState::Registering { .. } => {
                (Self::Registration, Text::ViewRegistrationProgress)
            }
            AccountState::PendingSetup
            | AccountState::RegistrationRequired
            | AccountState::TemporarilyUnavailable
                if view.status.account.is_empty() =>
            {
                (Self::Registration, Text::SetUpAccount)
            }
            _ => (Self::Overview, Text::ViewAccount),
        }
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
            Self::PendingLogin => match &view.status.pending_login {
                Some(pending) => login_completion_label(pending.context),
                None => Text::FinishLogin,
            },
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
                | (
                    Self::PendingLogin,
                    AccountAction::CompleteLogin | AccountAction::CancelLogin
                )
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
    LoginExpired,
    Submission {
        action: AccountAction,
        error: AccountSubmissionError,
    },
    Command(AccountFailure),
}

impl AccountFormError {
    fn for_request(model: &Model, tracked: &str) -> Option<Self> {
        let error = match &model.account_request {
            AccountRequest::Rejected { id, action, error } if id == tracked => {
                Some(Self::Submission {
                    action: *action,
                    error: error.clone(),
                })
            }
            AccountRequest::Failed { id, error } if id == tracked => {
                Some(Self::Command(error.clone()))
            }
            _ => None,
        }?;
        error.applies_to(model.account.as_ref()?).then_some(error)
    }

    // A newer delivery may supersede a previously suggested lookup before
    // a background result is displayed, or while its dialog is still open.
    fn applies_to(&self, view: &AccountView) -> bool {
        match self {
            Self::Command(receipt) if receipt.issue.selection_changed => true,
            Self::Command(receipt) if receipt.recovery == Some(AccountRecovery::FinishLogin) => {
                view.status.pending_login.is_some()
            }
            Self::Command(receipt) if receipt.recovery == Some(AccountRecovery::EnterEmailCode) => {
                view.status.pending_email.is_some()
                    || EmailPurpose::<()>::Registration.has_code(view)
            }
            Self::Command(receipt) if receipt.offers_registration_lookup() => {
                RegistrationIntent::for_view(view).is_lookup()
                    || view.status.state == AccountState::StorageError
            }
            _ => true,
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
        && view.status.account.is_empty()
        && !rate_limit_retry_scheduled(view)
        && match view.status.state {
            AccountState::Registering { .. } | AccountState::StorageError => false,
            AccountState::EmailRequired | AccountState::Denied => {
                RegistrationIntent::for_view(view).is_lookup()
            }
            _ => true,
        }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RegistrationFailureHandoff {
    pub request_id: String,
    pub error: AccountFormError,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum AccountSettingsState {
    #[default]
    Idle,
    /// Tracks an active or settled registration on the onboarding settings page.
    Registration(String),
    /// Retains an in-flight registration after the user dismissed its modal or
    /// navigated away from Official Account settings so an unseen failure
    /// surfaces once upon returning to check progress.
    BackgroundRegistration(String),
    /// Tracks an inline refresh started from the active account settings page.
    Refresh {
        id: String,
        account: String,
        credential: String,
    },
}

impl AccountSettingsState {
    pub fn clear(&mut self) {
        *self = Self::Idle;
    }

    pub fn track_registration(&mut self, request_id: Option<String>) {
        *self = request_id.map_or(Self::Idle, Self::Registration);
    }

    pub fn track_refresh(
        &mut self,
        request_id: Option<String>,
        account: String,
        credential: String,
    ) {
        *self = request_id.map_or(Self::Idle, |id| Self::Refresh {
            id,
            account,
            credential,
        });
    }

    pub const fn tracked_id(&self) -> Option<&str> {
        match self {
            Self::Idle => None,
            Self::Registration(id)
            | Self::BackgroundRegistration(id)
            | Self::Refresh { id, .. } => Some(id.as_str()),
        }
    }

    fn unseen_registration_failure(id: &str, model: &Model) -> Option<AccountFormError> {
        let onboarding = model
            .account
            .as_ref()
            .is_some_and(|view| view.status.account.is_empty());
        if !onboarding {
            return None;
        }
        AccountFormError::for_request(model, id)
    }

    /// Reconciles settings/background state before opening an account modal.
    ///
    /// Opening `AccountPage::Registration` shows the same registration surface
    /// as Settings, so an unseen background failure is consumed once and handed
    /// off to the dialog instead of being discarded or deferred to Settings.
    pub fn prepare_modal(
        &mut self,
        page: AccountPage,
        model: &Model,
    ) -> Option<RegistrationFailureHandoff> {
        if matches!(
            page,
            AccountPage::Registration | AccountPage::Email(EmailPurpose::Registration, _)
        ) {
            return match std::mem::take(self) {
                Self::BackgroundRegistration(request_id) => {
                    Self::unseen_registration_failure(&request_id, model)
                        .map(|error| RegistrationFailureHandoff { request_id, error })
                }
                _ => None,
            };
        }
        let retain = matches!(
            self,
            Self::BackgroundRegistration(id)
                if model.in_flight_registration_id() == Some(id.as_str())
                    || Self::unseen_registration_failure(id, model).is_some()
        );
        if !retain {
            *self = Self::Idle;
        }
        None
    }

    pub fn observe_overlay_dismissed(
        &mut self,
        model: &Model,
        settings_visible: bool,
    ) -> Option<&str> {
        if let Some(id) = model.in_flight_registration_id() {
            let next = if settings_visible {
                Self::Registration(id.to_owned())
            } else {
                Self::BackgroundRegistration(id.to_owned())
            };
            if *self != next {
                *self = next;
                return self.tracked_id();
            }
            return None;
        }
        if settings_visible && matches!(self, Self::BackgroundRegistration(_)) {
            return self.enter_settings(model);
        }
        None
    }

    pub fn enter_settings(&mut self, model: &Model) -> Option<&str> {
        if let Some(id) = model.in_flight_registration_id() {
            let next = Self::Registration(id.to_owned());
            if *self != next {
                *self = next;
                return self.tracked_id();
            }
            return None;
        }
        if let Self::BackgroundRegistration(id) = std::mem::take(self)
            && Self::unseen_registration_failure(&id, model).is_some()
        {
            *self = Self::Registration(id);
            return self.tracked_id();
        }
        *self = Self::Idle;
        None
    }

    pub fn leave_settings(&mut self, model: &Model) -> Option<&str> {
        if let Some(id) = model.in_flight_registration_id() {
            let next = Self::BackgroundRegistration(id.to_owned());
            if *self != next {
                *self = next;
                return self.tracked_id();
            }
            return None;
        }
        if !matches!(self, Self::BackgroundRegistration(_)) {
            *self = Self::Idle;
        }
        None
    }

    pub fn inline_feedback(&self, model: &Model) -> Option<Result<Text, AccountFormError>> {
        let view = model.account.as_ref()?;
        let tracked = match (self, view.status.account.is_empty()) {
            (Self::Registration(id), true) => id.as_str(),
            // A refresh can finish while another process replaces this login.
            // Its receipt remains valid only on the original account card.
            (
                Self::Refresh {
                    id,
                    account,
                    credential,
                },
                false,
            ) if account == &view.status.account && credential == &view.status.credential => {
                id.as_str()
            }
            _ => return None,
        };
        AccountFormError::for_request(model, tracked).map(Err)
    }
}
