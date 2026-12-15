use super::{AccountPage, EmailPurpose};
use crate::localization::{Language, Text};
use windshare_host::{
    AccountChange, AccountConnectionIssue as Connection, AccountFailure,
    AccountFailureCode as Code, AccountIssue, AccountRecovery as Recovery,
    AccountResponseIssue as Response, AccountStorageFailure as Storage,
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

const fn primary_text(failure: AccountIssue, page: AccountPage) -> Text {
    match failure.code {
        Code::AccountBlocked => Text::AccountBlocked,
        Code::InvalidDeviceCredential => Text::AccountCredentialInvalid,
        Code::CredentialRevoked => Text::AccountCredentialRevoked,
        Code::UnknownAccount => Text::AccountUnknown,
        Code::CredentialOwner => Text::AccountCredentialOwner,
        Code::InvalidLoginCredentials => Text::InvalidCredentials,
        Code::EmailRegistrationDisabled => Text::EmailRegistrationDisabled,
        Code::EmailRequired => Text::AccountEmailNeeded,
        Code::AlreadyRegistered => Text::AccountAlreadyRegistered,
        Code::AccountSetupChanged | Code::AccountSetupExpired => Text::AccountSetupChanged,
        Code::AccountServiceResponse {
            response_issue: Some(Response::Expired),
            ..
        } => Text::AccountClock,
        Code::AccountServiceResponse {
            http_status: Some(_),
            ..
        } => Text::AccountHttp,
        Code::AccountServiceResponse { .. } => Text::AccountResponseInvalid,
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
        Code::AccountServiceUnreachable { connection_issue } => match connection_issue {
            Some(Connection::Dns) => Text::AccountDns,
            Some(Connection::Proxy) => Text::AccountProxy,
            Some(Connection::TlsCertificate) => Text::AccountTls,
            Some(Connection::Timeout) => Text::AccountConnectionTimeout,
            Some(Connection::Refused) => Text::AccountConnectionRefused,
            Some(Connection::Other) | None => Text::AccountUnavailable,
        },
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

pub(super) fn issue_message(
    issue: AccountIssue,
    page: AccountPage,
    recovery: Option<Recovery>,
    locale: Language,
) -> String {
    let mut message = locale.text(primary_text(issue, page)).to_owned();
    if let Code::AccountServiceResponse {
        http_status: Some(status),
        ..
    } = issue.code
    {
        use std::fmt::Write as _;
        let _ = write!(message, " (HTTP {status})");
    }
    if issue.code != Code::AccountStorageError
        && let Some(storage) = issue.storage
    {
        message.push(' ');
        message.push_str(locale.text(storage_text(Some(storage))));
    }
    if issue.selection_changed {
        if issue.code != Code::AccountChanged {
            message.push(' ');
            message.push_str(locale.text(Text::AccountChanged));
        }
    } else if let Some(action) = recovery {
        message.push(' ');
        message.push_str(locale.text(recovery_text(action)));
    }
    message
}

const fn recovery_text(action: Recovery) -> Text {
    match action {
        Recovery::SignInAgain => Text::AccountSignInAgain,
        Recovery::UseNewPassword => Text::AccountUseNewPassword,
        Recovery::SwitchAccountOrRelay => Text::AccountOtherAccess,
        Recovery::CheckAccount => Text::AccountCheckSelection,
        Recovery::CheckChange => Text::AccountCheckChange,
        Recovery::EnterEmailCode => Text::AccountCheckInbox,
        Recovery::RequestEmailCode => Text::AccountRequestAnother,
        Recovery::RestartRegistration => Text::AccountRestartRegistration,
        Recovery::RetryLater => Text::AccountRetryLater,
        Recovery::WaitForRetry => Text::AccountRetryScheduled,
    }
}

pub(super) fn failure_message(
    receipt: &AccountFailure,
    page: AccountPage,
    locale: Language,
) -> String {
    let problem = receipt.config_failure.as_deref().map_or_else(
        || issue_message(receipt.issue, page, receipt.recovery, locale),
        |config| locale.config_failure_error(config),
    );
    let Some(change) = receipt.change else {
        return problem;
    };
    let outcome = match change {
        AccountChange::Unconfirmed => Text::AccountChangeUnconfirmed,
        AccountChange::PasswordChanged => Text::AccountPasswordChanged,
        AccountChange::CredentialRevoked => Text::AccountRevocationConfirmed,
        AccountChange::NicknameChanged => Text::AccountNicknameChanged,
        AccountChange::EmailChanged => Text::AccountEmailChanged,
        AccountChange::VerificationSent => Text::AccountEmailDispatched,
        AccountChange::AccountIssued => Text::AccountCredentialIssued,
        AccountChange::LoginAuthorized => Text::AccountLoginAuthorized,
    };
    format!("{} {problem}", locale.text(outcome))
}
