use super::{
    AccountDialog, AccountFormError, AccountPage, AccountScreen, EmailPurpose, ProfileReview,
    RegistrationIntent,
};
use gpui::Context;
use windshare_host::{AccountRecovery, AccountView, Model};

impl AccountPage {
    fn changed_delivery(self, previous: &AccountView, view: &AccountView) -> Option<EmailPurpose> {
        let Self::Email(purpose, _) = self else {
            return None;
        };
        let old = &previous.status;
        let current = &view.status;
        let changed = match purpose {
            EmailPurpose::Registration => {
                old.registration_code_revision != current.registration_code_revision
            }
            EmailPurpose::Profile(()) => old.pending_email != current.pending_email,
        };
        changed.then_some(purpose)
    }
}

impl AccountDialog {
    pub(super) fn reconcile_feedback(
        &mut self,
        previous: &AccountView,
        model: &Model,
        view: &AccountView,
        cx: &mut Context<Self>,
    ) {
        // One snapshot can replace both the device and the delivery. The draft
        // follows the delivery even while the original command is in flight.
        let changed_delivery = self.page().changed_delivery(previous, view);
        if changed_delivery.is_some() {
            self.code.update(cx, |input, cx| input.set_value("", cx));
        }
        if self.in_flight_id.is_some() {
            return;
        }

        if changed_delivery.is_some_and(|purpose| purpose.has_code(view)) {
            self.review = ProfileReview::Idle;
        }
        if previous.operation != view.operation
            && let Some(Err(AccountFormError::Command { id, .. })) = &self.feedback
        {
            self.feedback = AccountFormError::for_request(model, id).map(Err);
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
        let Some(AccountFormError::Command { id, mut receipt }) =
            AccountFormError::for_request(model, id)
        else {
            return;
        };
        receipt.issue.selection_changed |=
            switched || matches!(self.feedback, Some(Err(AccountFormError::AccountChanged)));
        if receipt.ends_edit() {
            self.leave_editor(cx);
        }
        if !receipt.issue.selection_changed
            && receipt.recovery == Some(AccountRecovery::FinishLogin)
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
            self.code.update(cx, |input, cx| input.set_value("", cx));
        }
        self.feedback = Some(Err(AccountFormError::Command { id, receipt }));
    }
}
