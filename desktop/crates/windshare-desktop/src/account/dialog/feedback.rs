use super::{
    AccountDialog, AccountFormError, AccountScreen, EmailPurpose, EmailStep, ProfileReview,
    RegistrationIntent,
};
use gpui::Context;
use windshare_host::{AccountRecovery, AccountView, EmailCodeDelivery, Model};

impl AccountScreen<String> {
    pub(super) fn code_delivery(&self, view: &AccountView) -> Option<EmailCodeDelivery> {
        match self {
            Self::Email(EmailPurpose::Registration, EmailStep::Code) => {
                EmailCodeDelivery::registration(&view.status)
            }
            Self::Email(EmailPurpose::Profile(account), EmailStep::Code) => {
                EmailCodeDelivery::profile(&view.status, account)
            }
            _ => None,
        }
    }
}

impl AccountDialog {
    // The code belongs to the delivery displayed when editing began. A newer
    // host snapshot may arrive before its notification reaches this dialog.
    pub(super) fn reconcile_delivery(&mut self, view: &AccountView, cx: &mut Context<Self>) {
        let current = self.page.code_delivery(view);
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
