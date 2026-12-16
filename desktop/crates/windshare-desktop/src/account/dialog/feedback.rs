use super::{
    AccountDialog, AccountFormError, AccountScreen, EmailPurpose, EmailStep, ProfileReview,
    RegistrationIntent,
};
use gpui::Context;
use windshare_host::{
    AccountAction, AccountFailure, AccountRecovery, AccountStorageFailure, AccountView,
    EmailCodeDelivery, Model,
};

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
            && let Some(Err(AccountFormError::Command { id, receipt })) = &self.feedback
        {
            let resolving_write =
                receipt.issue.storage == Some(AccountStorageFailure::CommitUnknown);
            self.feedback = AccountFormError::for_request(model, id).map(Err);
            if let Some(Err(AccountFormError::Command { receipt, .. })) = &self.feedback {
                if receipt.recovery == Some(AccountRecovery::FinishLogin)
                    && view.status.pending_login.is_some()
                {
                    self.page = AccountScreen::PendingLogin;
                    self.clear_secrets(cx);
                } else if resolving_write && let Some(page) = Self::delivery_page(receipt, view) {
                    self.page = page;
                }
            }
        }
    }

    fn delivery_page(
        receipt: &AccountFailure,
        view: &AccountView,
    ) -> Option<AccountScreen<String>> {
        let action = receipt.email_continuation()?;
        let purpose = match action {
            AccountAction::Email | AccountAction::Verify
                if RegistrationIntent::needs_email(view) =>
            {
                EmailPurpose::Registration
            }
            AccountAction::RequestProfileEmail | AccountAction::ConfirmProfileEmail
                if view.can_edit_profile() =>
            {
                EmailPurpose::Profile(view.status.selected()?.account.clone())
            }
            _ => return None,
        };
        if matches!(
            action,
            AccountAction::Email | AccountAction::RequestProfileEmail
        ) {
            Some(AccountScreen::Email(purpose, EmailStep::Address))
        } else {
            Some(purpose.entry(view))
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
        } else if matches!(self.page, AccountScreen::Email(..))
            && let Some(page) = Self::delivery_page(&receipt, view)
        {
            self.page = page;
        }
        self.feedback = Some(Err(AccountFormError::Command { id, receipt }));
    }
}
