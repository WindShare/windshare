use super::{
    AccountDialog, AccountFormError, AccountScreen, EmailPurpose, EmailStep, ProfileReview,
    RegistrationIntent,
};
use gpui::{App, Context};
use windshare_host::{
    AccountAction, AccountAttempt, AccountFailure, AccountRecovery, AccountStorageFailure,
    AccountView, EmailCodeDelivery, Model,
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
                } else if resolving_write && let Some(page) = self.delivery_page(receipt, view, cx)
                {
                    self.page = page;
                }
            }
        }
    }

    fn delivery_page(
        &self,
        receipt: &AccountFailure,
        view: &AccountView,
        cx: &App,
    ) -> Option<AccountScreen<String>> {
        let purpose = match receipt.code_entry_action()? {
            AccountAction::Email | AccountAction::Verify
                if RegistrationIntent::needs_email(view) =>
            {
                EmailPurpose::Registration
            }
            AccountAction::RequestProfileEmail | AccountAction::ConfirmProfileEmail
                if view.can_edit_profile() =>
            {
                let account = view.status.selected()?;
                let pending = view.status.pending_email.as_ref()?;
                // An interrupted change of address must leave the draft editable.
                // The existing code belongs to the previous mailbox.
                let draft = self.email.read(cx).value().trim();
                if matches!(
                    receipt.attempt,
                    Some(AccountAttempt::NotSubmitted(
                        AccountAction::RequestProfileEmail
                    ))
                ) && !draft.is_empty()
                    && !draft.eq_ignore_ascii_case(&pending.address)
                {
                    return Some(AccountScreen::Email(
                        EmailPurpose::Profile(account.account.clone()),
                        EmailStep::Address,
                    ));
                }
                EmailPurpose::Profile(account.account.clone())
            }
            _ => return None,
        };
        Some(purpose.entry(view))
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
            && let Some(page) = self.delivery_page(&receipt, view, cx)
        {
            self.page = page;
        }
        self.feedback = Some(Err(AccountFormError::Command { id, receipt }));
    }
}
