use super::{AccountFormError, AccountPage, EmailPurpose};
use crate::localization::Text;
use windshare_host::{AccountRecovery, AccountState, Model, SelectedDevice};

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct AccountFailureHandoff {
    pub request_id: String,
    pub error: AccountFormError,
}

// Only request identity crosses surfaces. Always read the latest receipt so
// a delayed disk read or an external switch can retire the original advice.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum AccountSetup {
    Registration(String),
    Login(String),
}

impl AccountSetup {
    fn unresolved(model: &Model) -> Option<Self> {
        if let Some(id) = model.unresolved_login_id() {
            return Some(Self::Login(id.to_owned()));
        }
        model
            .in_flight_registration_id()
            .map(|id| Self::Registration(id.to_owned()))
    }

    fn id(&self) -> &str {
        match self {
            Self::Registration(id) | Self::Login(id) => id,
        }
    }

    const fn owns_page(&self, page: AccountPage) -> bool {
        match self {
            Self::Registration(_) => matches!(
                page,
                AccountPage::Registration | AccountPage::Email(EmailPurpose::Registration, _)
            ),
            Self::Login(_) => matches!(page, AccountPage::Login),
        }
    }

    fn feedback(&self, model: &Model) -> Option<AccountFormError> {
        let view = model.account.as_ref()?;
        let error = AccountFormError::for_request(model, self.id())?;
        let visible = match (self, &error) {
            (Self::Registration(_), AccountFormError::Command { receipt, .. }) => {
                receipt.belongs_to_registration(&view.status)
            }
            (Self::Registration(_), _) => view.status.signed_out(),
            (Self::Login(_), AccountFormError::Command { receipt, .. }) => {
                !receipt.issue.selection_changed
            }
            (Self::Login(_), _) => true,
        };
        visible.then_some(error)
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum AccountSettingsState {
    #[default]
    Idle,
    Inline(AccountSetup),
    Background(AccountSetup),
    Refresh {
        id: String,
        device: SelectedDevice,
    },
}

impl AccountSettingsState {
    pub fn clear(&mut self) {
        *self = Self::Idle;
    }

    pub(super) fn track_registration(&mut self, request_id: Option<String>) {
        *self = request_id.map_or(Self::Idle, |id| {
            Self::Inline(AccountSetup::Registration(id))
        });
    }

    pub(super) fn track_refresh(&mut self, request_id: Option<String>, device: SelectedDevice) {
        *self = request_id.map_or(Self::Idle, |id| Self::Refresh { id, device });
    }

    // A dialog reattaches to a running submission itself. A settled, unseen
    // failure can be handed off once, and only to its own editor.
    pub(super) fn prepare_modal(
        &mut self,
        page: AccountPage,
        model: &Model,
    ) -> Option<AccountFailureHandoff> {
        let Self::Background(request) = std::mem::take(self) else {
            return None;
        };
        let error = request.feedback(model);
        if request.owns_page(page) {
            return error.map(|error| AccountFailureHandoff {
                request_id: request.id().to_owned(),
                error,
            });
        }
        if error.is_some() || AccountSetup::unresolved(model).as_ref() == Some(&request) {
            *self = Self::Background(request);
        }
        None
    }

    fn attach(&mut self, request: AccountSetup, visible: bool) -> Option<&str> {
        let next = if visible {
            Self::Inline(request)
        } else {
            Self::Background(request)
        };
        if *self == next {
            return None;
        }
        *self = next;
        match self {
            Self::Inline(request) | Self::Background(request) => Some(request.id()),
            _ => None,
        }
    }

    pub(super) fn observe_overlay_dismissed(
        &mut self,
        model: &Model,
        settings_visible: bool,
    ) -> Option<&str> {
        if let Some(request) = AccountSetup::unresolved(model) {
            return self.attach(request, settings_visible);
        }
        if settings_visible && matches!(self, Self::Background(_)) {
            return self.enter_settings(model);
        }
        None
    }

    pub(super) fn enter_settings(&mut self, model: &Model) -> Option<&str> {
        if let Some(request) = AccountSetup::unresolved(model) {
            return self.attach(request, true);
        }
        if let Self::Background(request) = std::mem::take(self)
            && request.feedback(model).is_some()
        {
            return self.attach(request, true);
        }
        None
    }

    pub(super) fn leave_settings(&mut self, model: &Model) -> Option<&str> {
        if let Some(request) = AccountSetup::unresolved(model) {
            return self.attach(request, false);
        }
        if !matches!(self, Self::Background(_)) {
            *self = Self::Idle;
        }
        None
    }

    // The first failure can require a reload. Notify again only when that
    // read establishes the outcome while the user is still away.
    pub(crate) fn background_login_changed(&self, previous: &Model, current: &Model) -> bool {
        matches!(self, Self::Background(request @ AccountSetup::Login(_))
            if previous.unresolved_login_id() == Some(request.id())
                && (previous.account_request.is_pending() || current.unresolved_login_id().is_none())
                && request.feedback(current).is_some())
    }

    pub(super) const fn showing_login(&self) -> bool {
        matches!(self, Self::Inline(AccountSetup::Login(_)))
    }

    pub(super) fn inline_feedback(&self, model: &Model) -> Option<Result<Text, AccountFormError>> {
        let view = model.account.as_ref()?;
        match self {
            Self::Inline(request) => request.feedback(model).map(Err),
            Self::Refresh { id, device } if view.status.selected() == Some(device) => {
                // Only a refresh is about the device described by the allowance
                // card. A sign-in can fail for a different account for the same reason.
                let error = AccountFormError::for_request(model, id)?;
                if let AccountFormError::Command { receipt, .. } = &error
                    && receipt.config_failure.is_none()
                    && (receipt.recovery == Some(AccountRecovery::WaitForRetry)
                        || matches!(
                            view.status.state,
                            AccountState::Denied | AccountState::TemporarilyUnavailable
                        ) && view
                            .status
                            .failure
                            .is_some_and(|issue| issue.same_cause(receipt.issue)))
                {
                    return None;
                }
                Some(Err(error))
            }
            _ => None,
        }
    }
}
