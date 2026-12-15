use super::{AccountPage, EmailPurpose};
use crate::localization::{Language, Text};
use windshare_host::{
    AccountFailure, AccountFailureCode as Code, AccountStorageFailure as Storage, AccountView,
};

const fn storage_text(storage: Option<Storage>) -> Text {
    match storage {
        Some(Storage::IssuerMismatch) => Text::AccountStorageIssuer,
        Some(Storage::SignatureRejected) => Text::AccountStorageSignature,
        Some(Storage::NotRegularFile) => Text::AccountStoragePath,
        Some(Storage::InvalidContents) => Text::AccountStorageInvalid,
        Some(Storage::ReadDenied | Storage::ReadFailed) => Text::AccountStorageRead,
        Some(Storage::WriteDenied | Storage::WriteFailed) => Text::AccountStorageWrite,
        Some(Storage::DiskFull) => Text::AccountStorageFull,
        Some(Storage::LockTimeout) => Text::AccountStorageBusy,
        Some(Storage::IoTimeout) => Text::AccountStorageTimeout,
        Some(Storage::Other) | None => Text::AccountStorageError,
    }
}

const fn primary_text(failure: &AccountFailure, page: AccountPage, view: &AccountView) -> Text {
    match failure.code {
        Code::AccountBlocked => Text::AccountBlocked,
        Code::InvalidDeviceCredential if view.status.username.is_empty() => {
            Text::AccountCredentialInvalid
        }
        Code::InvalidDeviceCredential => Text::AccountCredentialInvalidLogin,
        Code::CredentialRevoked if view.status.username.is_empty() => {
            Text::AccountCredentialRevoked
        }
        Code::CredentialRevoked => Text::AccountCredentialRevokedLogin,
        Code::UnknownAccount => Text::AccountUnknown,
        Code::CredentialOwner => Text::AccountCredentialOwner,
        Code::InvalidLoginCredentials => Text::InvalidCredentials,
        Code::EmailRegistrationDisabled => Text::EmailRegistrationDisabled,
        Code::EmailRequired => Text::AccountEmailNeeded,
        Code::AlreadyRegistered => Text::AccountAlreadyRegistered,
        Code::AccountSetupChanged | Code::AccountSetupExpired => Text::AccountSetupChanged,
        Code::AccountServiceResponse => Text::AccountResponseInvalid,
        Code::UsernameTaken => Text::UsernameTaken,
        Code::EmailTaken => Text::EmailTaken,
        Code::InvalidNickname => Text::InvalidNickname,
        Code::NicknameCooldown => Text::NicknameInterval,
        Code::InvalidEmail => Text::InvalidEmail,
        Code::UnsupportedEmail => Text::UnsupportedEmail,
        Code::EmailDeliveryUnavailable => Text::EmailDeliveryUnavailable,
        Code::AccountDenied => Text::AccountDenied,
        Code::AccountChanged => Text::AccountChanged,
        Code::EmailCodeIncorrect => Text::EmailCodeIncorrect,
        Code::EmailCodeRejected => Text::EmailCodeRejected,
        Code::RateLimited => Text::AccountRateLimited,
        Code::InvalidAccountInput => Text::InvalidAccountInput,
        Code::AccountServiceUnreachable => Text::AccountUnavailable,
        Code::AccountTimeout => Text::AccountTimeout,
        Code::AccountStorageError => storage_text(failure.storage),
        Code::Other
            if matches!(
                page,
                AccountPage::Registration | AccountPage::Email(EmailPurpose::Registration, _)
            ) =>
        {
            Text::AccountRegistrationFailed
        }
        Code::Other => Text::AccountOperationFailed,
    }
}

pub(super) fn failure_message(
    failure: &AccountFailure,
    page: AccountPage,
    view: &AccountView,
    locale: Language,
) -> String {
    if let Some(config) = failure.config_failure.as_deref() {
        return locale.config_failure_error(config);
    }
    let primary = locale.text(primary_text(failure, page, view));
    // An authority refusal can outlive the current process only when the
    // local update succeeds. Keep both recovery steps visible on failure.
    if failure.code != Code::AccountStorageError
        && let Some(storage) = failure.storage
    {
        return format!("{primary} {}", locale.text(storage_text(Some(storage))));
    }
    if failure.selection_changed {
        return format!("{primary} {}", locale.text(Text::AccountChanged));
    }
    primary.to_owned()
}
