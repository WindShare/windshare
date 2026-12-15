use super::{AccountDialog, AccountFormError, AccountPage, EmailPurpose, ProfileReview};
use gpui::Context;
use windshare_host::{AccountRecovery, AccountView};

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

        // The model keeps the original receipt. Its advice is device-specific.
        if previous.status.account != view.status.account
            || previous.status.credential != view.status.credential
        {
            if let Some(Err(AccountFormError::Command(receipt))) = &mut self.feedback {
                receipt.issue.selection_changed = true;
            }
            return;
        }
        let Some(purpose) = changed_delivery else {
            return;
        };
        if purpose.has_code(view) {
            self.review = ProfileReview::Idle;
            self.feedback = None;
        } else if let Some(Err(AccountFormError::Command(receipt))) = &mut self.feedback {
            match receipt.recovery {
                Some(AccountRecovery::UseSessionCode) => {
                    receipt.recovery = Some(AccountRecovery::RequestEmailCode);
                }
                Some(AccountRecovery::EnterEmailCode) => self.feedback = None,
                _ => {}
            }
        }
    }
}
