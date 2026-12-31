use super::{AccountPage, EmailPurpose, EmailStep};
use crate::localization::{Language, Text};
use windshare_host::{
    AccountAction as Action, AccountAttempt as Attempt, AccountConnectionIssue as Connection,
    AccountEffect, AccountFailure, AccountFailureCode as Code, AccountIssue,
    AccountRecovery as Recovery, AccountResponseIssue as Response, AccountSelection,
    AccountStorageFailure as Storage, AccountSubmissionError as Submission, AccountView,
};

pub(super) fn submission_message(error: &Submission, locale: Language) -> String {
    let text = match error {
        Submission::OperationBusy => Text::AccountOperationBusy,
        Submission::QueueFull => Text::AccountQueueFull,
        Submission::RequestTooLarge => Text::AccountRequestTooLarge,
        Submission::OperationLimit => Text::AccountOperationLimit,
        Submission::Closing => Text::ClosingHost,
        Submission::Configuration(config) => return locale.config_failure_error(config),
        Submission::InvalidRequest
        | Submission::OperationIdConflict
        | Submission::NotConfigured
        | Submission::ChannelClosed
        | Submission::Other => Text::AccountSubmissionFailed,
    };
    locale.text(text).to_owned()
}

const fn storage_text(storage: Option<Storage>) -> Text {
    match storage {
        Some(Storage::IssuerMismatch) => Text::AccountStorageIssuer,
        Some(Storage::SignatureRejected) => Text::AccountStorageSignature,
        Some(Storage::NotRegularFile) => Text::AccountStoragePath,
        Some(Storage::InvalidContents) => Text::AccountStorageInvalid,
        Some(Storage::ReadDenied | Storage::ReadFailed) => Text::AccountStorageRead,
        Some(Storage::WriteDenied | Storage::WriteFailed) => Text::AccountStorageWrite,
        Some(Storage::DurabilityUncertain) => Text::AccountStorageDurability,
        Some(Storage::CommitUnknown) => Text::AccountStorageUnconfirmed,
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
        Code::RegistrationUnavailable => Text::EmailRegistrationUnavailable,
        Code::EmailDeliveryRefused => Text::EmailDeliveryRefused,
        Code::EmailDeliveryUnavailable => Text::EmailDeliveryUnavailable,
        Code::EmailDeliveryTimeout => Text::EmailDeliveryTimeout,
        Code::AccountDenied => Text::AccountDenied,
        Code::AccountChanged => Text::AccountChanged,
        Code::EmailCodeIncorrect => Text::EmailCodeIncorrect,
        Code::EmailCodeRejected => Text::EmailCodeRejected,
        Code::RateLimited { .. } => Text::AccountRateLimited,
        Code::InvalidAccountInput => Text::InvalidAccountInput,
        Code::AccountServiceUnreachable { connection_issue } => match connection_issue {
            Some(Connection::Dns) => Text::AccountDns,
            Some(Connection::Proxy) => Text::AccountProxy,
            Some(Connection::ProxyAuth) => Text::ProxyAuth,
            Some(Connection::ProxyCertificate) => Text::ProxyCertificate,
            Some(Connection::ProxyConfig) => Text::ProxyConfig,
            Some(Connection::TlsCertificate) => Text::AccountTls,
            Some(Connection::Timeout) => Text::AccountConnectionTimeout,
            Some(Connection::Refused) => Text::AccountConnectionRefused,
            Some(Connection::Other) | None => Text::AccountUnavailable,
        },
        Code::AccountCanceled => Text::AccountCanceled,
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

// Only verification attempts are bound to the code the user saw. A registration
// lookup can reopen the same challenge without sending another email.
const fn code_entry_text(attempt: Option<Attempt>) -> Text {
    match attempt {
        Some(
            Attempt::NotSubmitted(Action::Verify | Action::ConfirmProfileEmail)
            | Attempt::Rejected(Action::Verify | Action::ConfirmProfileEmail),
        ) => Text::AccountDeliveryChanged,
        Some(Attempt::Rejected(Action::Resume)) => Text::AccountDeliveryAvailable,
        _ => Text::AccountMultipleCodes,
    }
}

pub(super) fn status_issue_message(
    issue: AccountIssue,
    view: &AccountView,
    locale: Language,
) -> String {
    // Background setup has no command receipt. Only a signed-out selection needs registration.
    let primary = match issue.code {
        Code::RateLimited { .. } if view.status.signed_out() => Text::AccountRegistrationLimited,
        _ => primary_text(issue, AccountPage::Overview),
    };
    format_issue_message(
        issue,
        AccountPage::Overview,
        primary,
        None,
        view.status.recovery,
        view.retry_local.as_deref(),
        locale,
    )
}

fn command_issue_text(receipt: &AccountFailure, page: AccountPage) -> Text {
    let attempt = receipt.attempt;
    let recovery = receipt.recovery;
    let code_available = matches!(
        recovery,
        Some(Recovery::EnterEmailCode | Recovery::UseSessionCode)
    );
    let editing_address = matches!(page, AccountPage::Email(_, EmailStep::Address));
    match receipt.issue.code {
        Code::RateLimited { .. }
            if matches!(
                attempt,
                Some(Attempt::Rejected(
                    Action::Register | Action::Email | Action::Verify | Action::Resume
                ))
            ) =>
        {
            Text::AccountRegistrationLimited
        }
        Code::AccountBlocked if matches!(attempt, Some(Attempt::Rejected(Action::Login))) => {
            Text::AccountLoginBlocked
        }
        Code::EmailDeliveryTimeout if code_available => Text::EmailResendTimeout,
        Code::RegistrationUnavailable
        | Code::EmailDeliveryUnavailable
        | Code::EmailDeliveryRefused
            if code_available =>
        {
            Text::EmailResendUnavailable
        }
        Code::AccountSetupChanged if editing_address && code_available => {
            Text::AccountDeliveryAvailable
        }
        Code::AccountSetupChanged
            if editing_address && recovery == Some(Recovery::RequestEmailCode) =>
        {
            Text::EmailCodeRejected
        }
        Code::AccountSetupChanged | Code::EmailCodeRejected
            if code_available && matches!(page, AccountPage::Email(_, EmailStep::Code)) =>
        {
            code_entry_text(attempt)
        }
        _ => primary_text(receipt.issue, page),
    }
}

fn format_issue_message(
    issue: AccountIssue,
    page: AccountPage,
    primary: Text,
    detail: Option<&str>,
    recovery: Option<Recovery>,
    retry_local: Option<&str>,
    locale: Language,
) -> String {
    let editing_address = matches!(page, AccountPage::Email(_, EmailStep::Address));
    let mut message = locale.text(primary).to_owned();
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
    if let Some(extra) = detail {
        message.push(' ');
        message.push_str(extra);
    }
    if issue.selection_changed {
        if issue.code != Code::AccountChanged {
            message.push(' ');
            message.push_str(locale.text(Text::AccountChanged));
        }
    } else if let Some(action) = recovery {
        // The address editor already offers the existing code as an alternative.
        // It may belong to a different mailbox than the current draft.
        if matches!(page, AccountPage::Email(..))
            && (action == Recovery::EnterEmailCode
                || issue.code == Code::EmailDeliveryRefused && action == Recovery::RequestEmailCode)
        {
            return message;
        }
        message.push(' ');
        match (action, retry_local) {
            (Recovery::UseSessionCode, _) if editing_address => {
                message.push_str(locale.text(Text::AccountKeepSessionCode));
            }
            (Recovery::RetryLater, Some(at)) => {
                message.push_str(&locale.text(Text::AccountRetryAfter).replace("{time}", at));
            }
            (Recovery::WaitForRetry, Some(at)) => {
                message.push_str(
                    &locale
                        .text(Text::AccountRetryScheduledAt)
                        .replace("{time}", at),
                );
            }
            _ => message.push_str(locale.text(recovery_text(action))),
        }
    }
    message
}

const fn recovery_text(action: Recovery) -> Text {
    match action {
        Recovery::SignInAgain => Text::AccountSignInAgain,
        Recovery::UseNewPassword => Text::AccountUseNewPassword,
        Recovery::SignInIfConfigured => Text::AccountSignInIfConfigured,
        Recovery::CheckAccount => Text::AccountCheckSelection,
        Recovery::CheckChange => Text::AccountCheckChange,
        Recovery::CheckDevice => Text::AccountCheckDevice,
        Recovery::RetryRevocation => Text::AccountRetryRevocation,
        Recovery::CheckRegistration => Text::AccountCheckRegistration,
        Recovery::CheckDelivery => Text::AccountCheckDelivery,
        Recovery::UseSessionCode => Text::AccountSessionCode,
        Recovery::EnterEmailCode => Text::AccountCheckInbox,
        Recovery::RequestEmailCode => Text::AccountRequestAnother,
        Recovery::RestartRegistration => Text::AccountRestartRegistration,
        Recovery::ResumeRegistration => Text::AccountResumeRegistration,
        Recovery::RetryLater => Text::AccountRetryLater,
        Recovery::WaitForRetry => Text::AccountRetryScheduled,
    }
}

fn unsaved_login_status(
    receipt: &AccountFailure,
    view: Option<&AccountView>,
    locale: Language,
) -> Option<String> {
    if receipt.effect != Some(AccountEffect::LoginNotSaved) || receipt.issue.selection_changed {
        return None;
    }
    let Some(view) = view else {
        return Some(locale.text(Text::LoginUnsavedUnknown).to_owned());
    };
    let status = &view.status;
    let message = match &status.selection {
        AccountSelection::SignedOut => locale.text(Text::LoginUnsavedSignedOut).to_owned(),
        AccountSelection::Unknown => locale.text(Text::LoginUnsavedUnknown).to_owned(),
        AccountSelection::Selected(device) => {
            let current = if status.username.is_empty() {
                device.account.as_str()
            } else {
                status.username.as_str()
            };
            let template = if view.has_usable_allowance {
                Text::LoginUnsavedActive
            } else {
                Text::LoginUnsavedSelected
            };
            locale.text(template).replace("{account}", current)
        }
    };
    Some(message)
}

pub(super) fn failure_message(
    receipt: &AccountFailure,
    page: AccountPage,
    view: Option<&AccountView>,
    locale: Language,
) -> String {
    let unsaved_login = unsaved_login_status(receipt, view, locale);
    let problem = receipt.config_failure.as_deref().map_or_else(
        || {
            format_issue_message(
                receipt.issue,
                page,
                command_issue_text(receipt, page),
                unsaved_login.as_deref(),
                receipt.recovery,
                receipt.retry_local.as_deref(),
                locale,
            )
        },
        |config| {
            unsaved_login.as_deref().map_or_else(
                || locale.config_failure_error(config),
                |detail| format!("{} {detail}", locale.config_failure_error(config)),
            )
        },
    );
    match outcome_text(receipt) {
        Some(outcome) => format!("{} {problem}", locale.text(outcome)),
        None => problem,
    }
}

pub(super) const fn outcome_text(receipt: &AccountFailure) -> Option<Text> {
    Some(match receipt.attempt {
        Some(Attempt::Unconfirmed(Action::Refresh | Action::RefreshProfile | Action::Resume)) => {
            return None;
        }
        Some(Attempt::Unconfirmed(Action::Register | Action::Verify)) => Text::RegistrationPending,
        Some(Attempt::Unconfirmed(Action::Email | Action::RequestProfileEmail)) => {
            Text::AccountEmailUnconfirmed
        }
        Some(Attempt::Unconfirmed(_)) => Text::AccountChangeUnconfirmed,
        Some(Attempt::NotSubmitted(Action::Email | Action::RequestProfileEmail)) => {
            Text::AccountEmailNotSent
        }
        Some(Attempt::Confirmed(operation)) => match operation {
            Action::Password => Text::AccountPasswordChanged,
            Action::Revoke | Action::RevokeCurrent => Text::AccountRevocationConfirmed,
            Action::Nickname => Text::AccountNicknameChanged,
            Action::ConfirmProfileEmail => Text::AccountEmailChanged,
            Action::Email | Action::RequestProfileEmail => Text::AccountEmailDispatched,
            Action::Register | Action::Verify | Action::Resume => Text::AccountCredentialIssued,
            Action::Login
                if matches!(receipt.effect, Some(AccountEffect::Applied))
                    && !receipt.issue.selection_changed =>
            {
                Text::AccountLoginApplied
            }
            Action::Login => Text::AccountLoginAuthorized,
            Action::Refresh | Action::RefreshProfile => return None,
        },
        _ => return None,
    })
}
