use super::{AccountPage, EmailPurpose};
use crate::localization::{Language, Text};
use windshare_host::{AccountCommand, AccountFailure, AccountRecovery, AccountView};

#[derive(Clone, Copy)]
pub(super) enum ProfileField {
    Nickname,
    Email,
}

#[derive(Default)]
pub(super) enum ProfileReview {
    #[default]
    Idle,
    Required {
        field: ProfileField,
        credential: String,
    },
    Checked(ProfileField),
}

impl ProfileReview {
    // A failed read leaves the edit unresolved. Keep the read as the
    // primary action even if the new error only says to retry later.
    pub(super) fn observe_failure(
        &mut self,
        receipt: &AccountFailure,
        page: AccountPage,
        view: &AccountView,
    ) {
        if receipt.ends_edit() {
            *self = Self::Idle;
        } else if receipt.recovery == Some(AccountRecovery::CheckChange) {
            let field = match page {
                AccountPage::Nickname(()) => ProfileField::Nickname,
                AccountPage::Email(EmailPurpose::Profile(()), _) => ProfileField::Email,
                _ => return,
            };
            *self = Self::Required {
                field,
                credential: view.status.credential.clone(),
            };
        }
    }

    pub(super) const fn required(&self) -> bool {
        matches!(self, Self::Required { .. })
    }

    pub(super) fn stale(&self, view: &AccountView) -> bool {
        matches!(self, Self::Required { credential, .. } if credential != &view.status.credential)
    }

    pub(super) fn command(&self, account: &str) -> Option<AccountCommand> {
        let Self::Required { credential, .. } = self else {
            return None;
        };
        Some(AccountCommand::RefreshProfile {
            account_id: account.to_owned(),
            credential: credential.clone(),
        })
    }

    pub(super) fn checked(&mut self) -> bool {
        let Self::Required { field, .. } = self else {
            return false;
        };
        *self = Self::Checked(*field);
        true
    }

    // A successful refresh only proves what is currently on the account.
    // The draft may have changed while the previous request was in flight.
    pub(super) fn current_value(&self, view: &AccountView, locale: Language) -> Option<String> {
        let Self::Checked(field) = self else {
            return None;
        };
        let (label, value) = match field {
            ProfileField::Nickname => (
                Text::CurrentNickname,
                view.status
                    .profile
                    .nickname
                    .as_ref()
                    .map_or("", |nickname| nickname.value.as_str()),
            ),
            ProfileField::Email => (Text::CurrentEmail, view.status.profile.email.as_str()),
        };
        let shown = if value.is_empty() {
            locale.text(Text::ProfileUnset)
        } else {
            value
        };
        Some(format!("{} · {shown}", locale.text(label)))
    }
}
