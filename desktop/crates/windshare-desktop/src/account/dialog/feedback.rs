use super::{
    AccountDialog, AccountFormError, AccountScreen, EmailPurpose, EmailStep, ProfileReview,
    RegistrationIntent,
};
use gpui::Context;
use std::num::NonZeroU64;
use windshare_host::{AccountCommand, AccountRecovery, AccountView, Model};

#[derive(PartialEq, Eq)]
pub(super) enum CodeDelivery {
    Registration(NonZeroU64),
    Profile {
        account_id: String,
        challenge: String,
    },
}

impl CodeDelivery {
    pub(super) fn for_editor(page: &AccountScreen<String>, view: &AccountView) -> Option<Self> {
        match page {
            AccountScreen::Email(EmailPurpose::Registration, EmailStep::Code) => {
                NonZeroU64::new(view.status.registration_code_revision).map(Self::Registration)
            }
            AccountScreen::Email(EmailPurpose::Profile(account_id), EmailStep::Code) => {
                let pending = view.status.pending_email.as_ref()?;
                Some(Self::Profile {
                    account_id: account_id.clone(),
                    challenge: pending.challenge.id.clone(),
                })
            }
            _ => None,
        }
    }

    pub(super) fn command(&self, code: String) -> AccountCommand {
        match self {
            Self::Registration(delivery_revision) => AccountCommand::Verify {
                delivery_revision: *delivery_revision,
                code,
            },
            Self::Profile {
                account_id,
                challenge,
            } => AccountCommand::ConfirmProfileEmail {
                account_id: account_id.clone(),
                challenge: challenge.clone(),
                code,
            },
        }
    }
}

impl AccountDialog {
    // The code belongs to the delivery displayed when editing began. A newer
    // host snapshot may arrive before its notification reaches this dialog.
    pub(super) fn reconcile_delivery(&mut self, view: &AccountView, cx: &mut Context<Self>) {
        let current = CodeDelivery::for_editor(&self.page, view);
        if self.delivery == current {
            return;
        }
        if self.delivery.is_some() && current.is_some() && self.in_flight_id.is_none() {
            self.review = ProfileReview::Idle;
        }
        self.delivery = current;
        self.code.update(cx, |input, cx| input.set_value("", cx));
    }

    pub(super) fn reconcile_feedback(
        &mut self,
        previous: &AccountView,
        model: &Model,
        view: &AccountView,
        cx: &mut Context<Self>,
    ) {
        if self.in_flight_id.is_some() {
            return;
        }
        if previous.operation != view.operation
            && let Some(Err(AccountFormError::Command { id, .. })) = &self.feedback
        {
            self.feedback = AccountFormError::for_request(model, id).map(Err);
            if let Some(Err(AccountFormError::Command { receipt, .. })) = &self.feedback
                && receipt.recovery == Some(AccountRecovery::FinishLogin)
                && view.status.pending_login.is_some()
            {
                self.page = AccountScreen::PendingLogin;
                self.clear_secrets(cx);
            }
        }
    }

    pub(super) fn show_failure(
        &mut self,
        model: &Model,
        id: &str,
        view: &AccountView,
        switched: bool,
        cx: &mut Context<Self>,
    ) {
        let Some(AccountFormError::Command { id, receipt }) =
            AccountFormError::for_request(model, id)
        else {
            return;
        };
        // A page can close before its command completes. Navigation must not
        // rewrite the operation's identity or the engine's recovery decision.
        if switched || receipt.ends_edit() {
            self.leave_editor(cx);
        }
        if receipt.recovery == Some(AccountRecovery::FinishLogin)
            && view.status.pending_login.is_some()
        {
            self.page = AccountScreen::PendingLogin;
            self.clear_secrets(cx);
        } else if receipt.offers_registration_lookup()
            && RegistrationIntent::for_view(view).is_lookup()
        {
            self.page = AccountScreen::Registration;
            self.clear_secrets(cx);
        } else if receipt.delivered_code()
            && let AccountScreen::Email(purpose, step) = &mut self.page
        {
            // A durability warning still leaves a usable delivery. Keep the
            // warning visible without making another send the default action.
            *step = purpose.step(view);
        }
        self.feedback = Some(Err(AccountFormError::Command { id, receipt }));
    }
}
