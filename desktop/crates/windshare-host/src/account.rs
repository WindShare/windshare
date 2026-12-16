mod delivery;

pub use delivery::{EmailCodeDelivery, PendingEmail};

use crate::{CommandValidationError, ConfigFailure, EnqueueError, Failure};
use serde::{Deserialize, Serialize};
use std::time::{Duration, SystemTime};

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct AccountView {
    pub status: AccountStatus,
    #[serde(default)]
    pub storage_path: String,
    #[serde(default)]
    pub reset_local: String,
    pub retry_local: Option<Box<str>>,
    #[serde(default)]
    pub nickname_change_local: String,
    pub operation: Option<AccountOperation>,
    #[serde(default)]
    pub config_failure: Option<Box<ConfigFailure>>,
}

impl AccountView {
    // Only the engine can retire a pending login. Its deadline distinguishes
    // passive expiry from an earlier dismissal without a second UI timer.
    pub fn expired_login_since<'a>(
        &self,
        previous: &'a Self,
        now: SystemTime,
    ) -> Option<&'a PendingLogin> {
        let pending = previous.status.pending_login.as_ref()?;
        if self.status.pending_login.is_some()
            || self.status.selection != previous.status.selection
            || self.status.unknown()
            || self.busy()
            || self.operation.as_ref().map(|op| &op.id)
                != previous.operation.as_ref().map(|op| &op.id)
            || previous.busy()
        {
            return None;
        }
        let deadline =
            SystemTime::UNIX_EPOCH.checked_add(Duration::from_secs(pending.expires_at))?;
        (now >= deadline).then_some(pending)
    }

    pub fn nickname_deadline(&self) -> Option<SystemTime> {
        let nickname = self.status.profile.nickname.as_ref()?;
        SystemTime::UNIX_EPOCH.checked_add(Duration::from_secs(nickname.next_change_at))
    }

    pub fn nickname_locked_until(&self) -> Option<&str> {
        self.nickname_deadline()
            .filter(|at| *at > SystemTime::now())
            .map(|_| self.nickname_change_local.as_str())
    }

    pub fn allowance_reset_local(&self) -> Option<&str> {
        (self.status.state == AccountState::Ready
            && matches!(
                self.status.allowance,
                Allowance::Available | Allowance::PrioritySpent | Allowance::Spent
            )
            && !self.reset_local.is_empty())
        .then_some(self.reset_local.as_str())
    }

    pub const fn can_edit_profile(&self) -> bool {
        self.status.selected().is_some()
            && !matches!(
                self.status.state,
                AccountState::Denied | AccountState::StorageError
            )
    }

    // The first snapshot after a reconnect may already carry the final
    // disposition. A missing recovery alone says nothing about visibility.
    pub fn command_feedback<'a>(
        &'a self,
        id: &str,
        receipt: &'a AccountFailure,
    ) -> Option<&'a AccountFailure> {
        let current = match &self.operation {
            Some(AccountOperation {
                id: owner,
                outcome: AccountOutcome::Failed { error },
            }) if owner == id => error,
            Some(_) => return None,
            None => receipt,
        };
        (current.feedback == FeedbackDisposition::Current).then_some(current)
    }

    pub const fn busy(&self) -> bool {
        matches!(
            self.operation,
            Some(AccountOperation {
                outcome: AccountOutcome::Running,
                ..
            })
        )
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct AccountOperation {
    pub id: String,
    #[serde(flatten)]
    pub outcome: AccountOutcome,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum AccountOutcome {
    Running,
    Succeeded { completed: AccountAction },
    Failed { error: AccountFailure },
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum LoginContext {
    SelectionUnknown,
    SignedOut,
    SameAccount,
    SelectedOnly,
    ShareReady,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct PendingLogin {
    pub id: String,
    pub username: String,
    pub context: LoginContext,
    pub expires_at: u64,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "selection", rename_all = "snake_case")]
pub enum AccountSelection {
    Unknown,
    SignedOut,
    Selected(SelectedDevice),
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SelectedDevice {
    pub account: String,
    pub credential: String,
}

impl AccountStatus {
    pub const fn selected(&self) -> Option<&SelectedDevice> {
        match &self.selection {
            AccountSelection::Selected(device) => Some(device),
            AccountSelection::SignedOut | AccountSelection::Unknown => None,
        }
    }

    pub const fn signed_out(&self) -> bool {
        matches!(self.selection, AccountSelection::SignedOut)
    }

    pub const fn unknown(&self) -> bool {
        matches!(self.selection, AccountSelection::Unknown)
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct AccountStatus {
    pub pending_login: Option<PendingLogin>,
    pub active: bool,
    #[serde(flatten)]
    pub state: AccountState,
    pub recovery: Option<AccountRecovery>,
    #[serde(flatten)]
    pub selection: AccountSelection,
    #[serde(default)]
    pub username: String,
    #[serde(default)]
    pub profile: AccountProfile,
    #[serde(default)]
    pub profile_review: PendingProfileReview,
    #[serde(default)]
    pub registration_code_revision: u64,
    pub pending_email: Option<PendingEmail>,
    pub allowance: Allowance,
    pub remaining_bytes: u64,
    pub remaining_priority_seconds: u64,
    #[serde(default)]
    pub reset_at: String,
    #[serde(default)]
    pub failure: Option<AccountIssue>,
}

#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(default)]
pub struct PendingProfileReview {
    pub nickname: bool,
    pub email: bool,
}

#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
pub struct AccountProfile {
    pub nickname: Option<Nickname>,
    #[serde(default)]
    pub email: String,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Nickname {
    pub value: String,
    pub next_change_at: u64,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum AccountState {
    PendingSetup,
    RegistrationRequired,
    Registering {
        #[serde(default)]
        registration_permille: u16,
    },
    EmailRequired,
    Ready,
    RefreshRequired,
    Refreshing,
    TemporarilyUnavailable,
    StorageError,
    Denied,
}
#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Allowance {
    Available,
    PrioritySpent,
    Spent,
    Stale,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum AccountAction {
    Register,
    Resume,
    Refresh,
    RefreshProfile,
    Login,
    CompleteLogin,
    CancelLogin,
    Password,
    Nickname,
    RequestProfileEmail,
    ConfirmProfileEmail,
    Email,
    Verify,
    Revoke,
    RevokeCurrent,
}

impl AccountAction {
    pub(crate) const fn as_str(self) -> &'static str {
        match self {
            Self::Register => "register",
            Self::Resume => "resume",
            Self::Refresh => "refresh",
            Self::RefreshProfile => "refresh_profile",
            Self::Login => "login",
            Self::CompleteLogin => "complete_login",
            Self::CancelLogin => "cancel_login",
            Self::Password => "password",
            Self::Nickname => "nickname",
            Self::RequestProfileEmail => "request_profile_email",
            Self::ConfirmProfileEmail => "confirm_profile_email",
            Self::Email => "email",
            Self::Verify => "verify",
            Self::Revoke => "revoke",
            Self::RevokeCurrent => "revoke_current",
        }
    }
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum AccountRecovery {
    FinishLogin,
    SignInAgain,
    UseNewPassword,
    SignInIfConfigured,
    CheckAccount,
    CheckChange,
    CheckDevice,
    RetryRevocation,
    CheckRegistration,
    CheckDelivery,
    UseSessionCode,
    EnterEmailCode,
    RequestEmailCode,
    RestartRegistration,
    ResumeRegistration,
    RetryLater,
    WaitForRetry,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum AccountEffect {
    Applied,
    AwaitingSave,
}

#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
enum FeedbackDisposition {
    #[default]
    Current,
    Retired,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct AccountFailure {
    #[serde(default)]
    feedback: FeedbackDisposition,
    pub effect: Option<AccountEffect>,
    #[serde(flatten)]
    pub issue: AccountIssue,
    pub attempt: Option<AccountAttempt>,
    pub retry_local: Option<Box<str>>,
    pub recovery: Option<AccountRecovery>,
    pub config_failure: Option<Box<ConfigFailure>>,
}

impl AccountFailure {
    pub const fn new(code: AccountFailureCode) -> Self {
        Self {
            feedback: FeedbackDisposition::Current,
            effect: None,
            issue: AccountIssue {
                code,
                storage: None,
                selection_changed: false,
            },
            attempt: None,
            retry_local: None,
            recovery: None,
            config_failure: None,
        }
    }

    // A published registration ends onboarding before the local durability
    // warning is displayed. Only that operation may follow the new selection.
    pub const fn belongs_to_registration(&self, status: &AccountStatus) -> bool {
        if self.issue.selection_changed {
            return false;
        }
        if status.selected().is_some() {
            return matches!(self.effect, Some(AccountEffect::Applied))
                && matches!(
                    self.attempt,
                    Some(AccountAttempt::Confirmed(
                        AccountAction::Register | AccountAction::Verify | AccountAction::Resume
                    ))
                );
        }
        !matches!(self.effect, Some(AccountEffect::Applied))
            && (!self.offers_registration_lookup()
                || matches!(status.state, AccountState::StorageError)
                || matches!(
                    status.recovery,
                    Some(AccountRecovery::CheckRegistration | AccountRecovery::ResumeRegistration)
                ))
    }

    // A code can expire before a delayed read settles the write. The next
    // action follows current recovery advice without changing the original attempt.
    pub const fn email_continuation(&self) -> Option<AccountAction> {
        use AccountAction::{ConfirmProfileEmail, Email, RequestProfileEmail, Verify};
        use AccountAttempt::{Confirmed, NotSubmitted};
        use AccountRecovery::{EnterEmailCode, RequestEmailCode, UseSessionCode};

        if self.issue.selection_changed {
            return None;
        }
        let code_available = match self.recovery {
            Some(EnterEmailCode | UseSessionCode) => true,
            Some(RequestEmailCode) => false,
            _ => return None,
        };
        match self.attempt {
            // A stopped send may target a different address than the live code.
            Some(NotSubmitted(action @ (Email | RequestProfileEmail))) => Some(action),
            Some(Confirmed(Email) | NotSubmitted(Verify)) => {
                Some(if code_available { Verify } else { Email })
            }
            Some(Confirmed(RequestProfileEmail) | NotSubmitted(ConfirmProfileEmail)) => {
                Some(if code_available {
                    ConfirmProfileEmail
                } else {
                    RequestProfileEmail
                })
            }
            _ => None,
        }
    }

    pub const fn offers_login(&self) -> bool {
        !self.issue.selection_changed
            && matches!(
                self.recovery,
                Some(AccountRecovery::SignInAgain | AccountRecovery::UseNewPassword)
            )
    }

    pub const fn offers_registration_lookup(&self) -> bool {
        !self.issue.selection_changed
            && matches!(
                self.recovery,
                Some(AccountRecovery::CheckRegistration | AccountRecovery::ResumeRegistration)
            )
    }

    // A server acknowledgement can still leave a local switch to finish.
    // End editing only when the engine has resolved the change or the target is gone.
    pub const fn ends_edit(&self) -> bool {
        self.issue.selection_changed
            || matches!(
                self.issue.storage,
                Some(AccountStorageFailure::CommitUnknown)
            )
            || self.offers_login()
            || matches!(self.issue.code, AccountFailureCode::AccountChanged)
            || matches!(
                self.effect,
                Some(AccountEffect::Applied | AccountEffect::AwaitingSave)
            )
    }
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "outcome", content = "operation", rename_all = "snake_case")]
pub enum AccountAttempt {
    NotSubmitted(AccountAction),
    Rejected(AccountAction),
    Unconfirmed(AccountAction),
    Confirmed(AccountAction),
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
pub struct AccountIssue {
    #[serde(flatten)]
    pub code: AccountFailureCode,
    pub storage: Option<AccountStorageFailure>,
    #[serde(default)]
    pub selection_changed: bool,
}

impl AccountIssue {
    // Repeated refusals carry different remaining waits. Keep those in
    // snapshot equality, but avoid showing two instructions for one cause.
    pub fn same_cause(self, other: Self) -> bool {
        self.storage == other.storage
            && self.selection_changed == other.selection_changed
            && (self.code == other.code
                || matches!(
                    (self.code, other.code),
                    (
                        AccountFailureCode::RateLimited { .. },
                        AccountFailureCode::RateLimited { .. }
                    )
                ))
    }
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum AccountConnectionIssue {
    Dns,
    Proxy,
    TlsCertificate,
    Timeout,
    Refused,
    #[serde(other)]
    Other,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum AccountResponseIssue {
    InvalidFormat,
    SignatureRejected,
    Expired,
    GenerationRollback,
    InvalidChallenge,
    #[serde(other)]
    Other,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "code", rename_all = "snake_case")]
pub enum AccountFailureCode {
    InvalidLoginCredentials,
    InvalidDeviceCredential,
    AccountBlocked,
    CredentialRevoked,
    UnknownAccount,
    CredentialOwner,
    AccountDenied,
    AccountChanged,
    AccountStorageError,
    AccountServiceUnreachable {
        connection_issue: Option<AccountConnectionIssue>,
    },
    AccountServiceResponse {
        response_issue: Option<AccountResponseIssue>,
        http_status: Option<u16>,
    },
    InvalidAccountInput,
    UsernameTaken,
    EmailTaken,
    EmailRegistrationDisabled,
    EmailCodeIncorrect,
    EmailCodeRejected,
    EmailRequired,
    AlreadyRegistered,
    AccountSetupChanged,
    AccountSetupExpired,
    RateLimited {
        retry_after_seconds: Option<std::num::NonZeroU64>,
    },
    InvalidNickname,
    NicknameCooldown,
    InvalidEmail,
    UnsupportedEmail,
    EmailDeliveryUnavailable,
    AccountTimeout,
    #[serde(other)]
    Other,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum AccountStorageFailure {
    IssuerMismatch,
    SignatureRejected,
    NotRegularFile,
    InvalidContents,
    ReadDenied,
    WriteDenied,
    DiskFull,
    ReadFailed,
    WriteFailed,
    DurabilityUncertain,
    CommitUnknown,
    LockTimeout,
    IoTimeout,
    #[serde(other)]
    Other,
}

// An unaccepted submission has no engine outcome or recovery action.
// Retain only classified causes, never transport or serialization messages.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum AccountSubmissionError {
    QueueFull,
    ChannelClosed,
    Closing,
    InvalidRequest,
    RequestTooLarge,
    OperationBusy,
    OperationIdConflict,
    OperationLimit,
    NotConfigured,
    Configuration(Box<ConfigFailure>),
    Other,
}

impl From<EnqueueError> for AccountSubmissionError {
    fn from(error: EnqueueError) -> Self {
        match error {
            EnqueueError::Closing => Self::Closing,
            EnqueueError::QueueFull => Self::QueueFull,
            EnqueueError::ChannelClosed => Self::ChannelClosed,
            EnqueueError::Invalid(CommandValidationError::RequestTooLarge) => Self::RequestTooLarge,
            EnqueueError::Invalid(_) => Self::InvalidRequest,
        }
    }
}

impl From<Failure> for AccountSubmissionError {
    fn from(error: Failure) -> Self {
        if let Some(config) = error.config_failure {
            return Self::Configuration(config);
        }
        match error.code.as_str() {
            "host_closing" => Self::Closing,
            "account_not_configured" => Self::NotConfigured,
            "invalid_account_request" => Self::InvalidRequest,
            Failure::CODE_REQUEST_TOO_LARGE => Self::RequestTooLarge,
            "account_operation_busy" => Self::OperationBusy,
            "account_operation_id_conflict" => Self::OperationIdConflict,
            "account_operation_limit" => Self::OperationLimit,
            _ => Self::Other,
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum AccountRequest {
    #[default]
    Idle,
    Pending {
        id: String,
        action: AccountAction,
    },
    Succeeded {
        id: String,
        completed: AccountAction,
    },
    Rejected {
        id: String,
        action: AccountAction,
        error: AccountSubmissionError,
    },
    Failed {
        id: String,
        error: AccountFailure,
    },
}

impl AccountRequest {
    pub fn id(&self) -> Option<&str> {
        match self {
            Self::Idle => None,
            Self::Pending { id, .. }
            | Self::Succeeded { id, .. }
            | Self::Rejected { id, .. }
            | Self::Failed { id, .. } => Some(id),
        }
    }

    pub const fn is_pending(&self) -> bool {
        matches!(self, Self::Pending { .. })
    }
}

#[derive(Clone, Serialize)]
#[serde(tag = "action", rename_all = "snake_case")]
pub enum AccountCommand {
    Register,
    Resume,
    Refresh,
    RefreshProfile {
        account_id: String,
        credential: String,
    },
    CompleteLogin {
        switch_id: String,
    },
    CancelLogin {
        switch_id: String,
    },
    Login {
        username: String,
        password: String,
    },
    Password {
        account_id: String,
        username: String,
        password: String,
    },
    Nickname {
        account_id: String,
        nickname: String,
    },
    RequestProfileEmail {
        account_id: String,
        email: String,
    },
    ConfirmProfileEmail {
        account_id: String,
        challenge: String,
        code: String,
    },
    Email {
        email: String,
    },
    Verify {
        delivery_revision: std::num::NonZeroU64,
        code: String,
    },
    Revoke {
        account_id: String,
        credential: String,
    },
}

impl AccountCommand {
    pub const fn kind(&self) -> AccountAction {
        match self {
            Self::Register => AccountAction::Register,
            Self::Resume => AccountAction::Resume,
            Self::Refresh => AccountAction::Refresh,
            Self::RefreshProfile { .. } => AccountAction::RefreshProfile,
            Self::Login { .. } => AccountAction::Login,
            Self::CompleteLogin { .. } => AccountAction::CompleteLogin,
            Self::CancelLogin { .. } => AccountAction::CancelLogin,
            Self::Password { .. } => AccountAction::Password,
            Self::Nickname { .. } => AccountAction::Nickname,
            Self::RequestProfileEmail { .. } => AccountAction::RequestProfileEmail,
            Self::ConfirmProfileEmail { .. } => AccountAction::ConfirmProfileEmail,
            Self::Email { .. } => AccountAction::Email,
            Self::Verify { .. } => AccountAction::Verify,
            Self::Revoke { .. } => AccountAction::Revoke,
        }
    }

    pub(crate) const fn action(&self) -> &'static str {
        self.kind().as_str()
    }
}

#[cfg(test)]
#[path = "account_tests.rs"]
mod tests;
