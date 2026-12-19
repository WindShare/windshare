use super::{AccountPage, EmailPurpose, EmailStep};
use crate::localization::{Language, Text};
use windshare_host::{AccountCommand, AccountView};

#[derive(Clone, Copy)]
pub(super) enum ProfileField {
    Nickname,
    Email,
}

impl ProfileField {
    pub(super) const fn pending(page: AccountPage, view: &AccountView) -> Option<Self> {
        let pending = &view.status.profile_review;
        match page {
            AccountPage::Nickname(()) if pending.nickname => Some(Self::Nickname),
            // Deliberately opening the address form to request a different
            // delivery must stay possible while the original code is live.
            AccountPage::Email(EmailPurpose::Profile(()), step)
                if pending.email
                    && matches!(
                        (step, &view.status.pending_email),
                        (EmailStep::Code, Some(_)) | (EmailStep::Address, None)
                    ) =>
            {
                Some(Self::Email)
            }
            _ => None,
        }
    }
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
    // A receipt is transient. A pending read belongs to the selected device
    // even when the editor was dismissed before its request finished.
    pub(super) fn for_page(page: AccountPage, view: &AccountView) -> Self {
        let (Some(field), Some(device)) =
            (ProfileField::pending(page, view), view.status.selected())
        else {
            return Self::Idle;
        };
        Self::Required {
            field,
            credential: device.credential.clone(),
        }
    }

    pub(super) fn reconcile(&mut self, page: AccountPage, view: &AccountView) {
        if self.required() != ProfileField::pending(page, view).is_some() {
            *self = Self::for_page(page, view);
        }
    }

    pub(super) const fn required(&self) -> bool {
        matches!(self, Self::Required { .. })
    }

    pub(super) fn stale(&self, view: &AccountView) -> bool {
        matches!(self, Self::Required { credential, .. } if view.status.selected().is_some_and(|device| credential != &device.credential))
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
