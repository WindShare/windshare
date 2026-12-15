use super::{AccountDialog, AccountFormError, AccountPage, EmailPurpose, ProfileReview};
use gpui::Context;
use windshare_host::{AccountRecovery, AccountView};

impl AccountDialog {
    // The model keeps the original receipt. Retire instructions in the
    // dialog when the selection or delivery they refer to is no longer live.
    pub(super) fn reconcile_feedback(
        &mut self,
        previous: &AccountView,
        view: &AccountView,
        cx: &mut Context<Self>,
    ) {
        let old = &previous.status;
        let current = &view.status;
        if old.account != current.account || old.credential != current.credential {
            if self.in_flight_id.is_none()
                && let Some(Err(AccountFormError::Command(receipt))) = &mut self.feedback
            {
                receipt.issue.selection_changed = true;
            }
            return;
        }
        let AccountPage::Email(purpose, _) = self.page() else {
            return;
        };
        let changed = match purpose {
            EmailPurpose::Registration => {
                old.registration_code_revision != current.registration_code_revision
            }
            EmailPurpose::Profile(()) => old.pending_email != current.pending_email,
        };
        if !changed {
            return;
        }

        self.code.update(cx, |input, cx| input.set_value("", cx));
        if self.in_flight_id.is_some() {
            return;
        }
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
