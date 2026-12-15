package account

import "errors"

// RecoveryAction is advice for one receipt or one current state. It never
// authorizes a retry, a change of account, or a different share attribution.
type RecoveryAction string

const (
	FinishLogin         RecoveryAction = "finish_login"
	SignInAgain         RecoveryAction = "sign_in_again"
	UseNewPassword      RecoveryAction = "use_new_password"
	SignInIfConfigured  RecoveryAction = "sign_in_if_configured"
	CheckAccount        RecoveryAction = "check_account"
	CheckChange         RecoveryAction = "check_change"
	CheckDevice         RecoveryAction = "check_device"
	RetryRevocation     RecoveryAction = "retry_revocation"
	CheckDelivery       RecoveryAction = "check_delivery"
	EnterEmailCode      RecoveryAction = "enter_email_code"
	UseSessionCode      RecoveryAction = "use_session_code"
	RequestEmailCode    RecoveryAction = "request_email_code"
	CheckRegistration   RecoveryAction = "check_registration"
	RestartRegistration RecoveryAction = "restart_registration"
	ResumeRegistration  RecoveryAction = "resume_registration"
	RetryLater          RecoveryAction = "retry_later"
	WaitForRetry        RecoveryAction = "wait_for_retry"
)

func (s Snapshot) recovery(issuance issuanceState) RecoveryAction {
	var lookup RecoveryAction
	switch issuance {
	case issuanceUnknown:
		lookup = CheckRegistration
	case issuanceAwaitingSave:
		lookup = ResumeRegistration
	}
	// While setup is unresolved, the same stored proof would otherwise
	// offer a second verification. Storage and denial states take priority.
	if lookup != "" && s.Account == "" {
		switch s.State {
		case EmailRequired, RegistrationRequired, Pending:
			return lookup
		case Unavailable:
			if s.Failure.Code != FailureRateLimited || !s.Active || s.RetryAt.IsZero() {
				return lookup
			}
		}
	}
	switch s.State {
	case EmailRequired:
		if s.EmailCodePending {
			return EnterEmailCode
		}
		return RequestEmailCode
	case Unavailable:
		if s.Active && !s.RetryAt.IsZero() {
			return WaitForRetry
		}
	case Denied, StorageError:
	default:
		return ""
	}
	return s.failureRecovery(s.Failure)
}

// ResolveCommandFailure freezes advice at completion. A later snapshot
// has its own recovery and cannot supply a different account's capabilities.
func ResolveCommandFailure(err error, current Snapshot) CommandFailure {
	receipt := describeCommandFailure(err)
	if receipt.Storage.Kind == StorageCommitUnknown {
		receipt.Recovery = CheckAccount
		return receipt
	}
	if target, ok := errors.AsType[*commandError](err); ok && (target.account != "" || receipt.Attempt.Outcome != NotSubmitted) &&
		(target.account != current.Account || target.credential != current.Credential) {
		receipt.SelectionChanged = true
	}
	// A check can establish an access problem without resolving the change.
	// Report the obstacle to checking it while keeping the original attempt.
	if !receipt.SelectionChanged && receipt.Attempt.Outcome == Unconfirmed &&
		(current.State == Denied || current.State == StorageError) {
		switch receipt.Attempt.Operation {
		case CommandNickname, CommandConfirmProfileEmail, CommandRevokeCurrent:
			receipt.Failure = current.Failure
			receipt.Recovery = current.failureRecovery(current.Failure)
			return receipt
		}
	}
	if login, ok := errors.AsType[*loginCommitFailure](err); ok && !receipt.SelectionChanged {
		switch current.PendingLogin.ID {
		case "":
			receipt.Recovery = SignInAgain
		case login.id:
			receipt.Recovery = FinishLogin
		default:
			receipt.Recovery = CheckAccount
		}
	} else if delivery, ok := errors.AsType[*deliveryFailure](err); ok && !receipt.SelectionChanged {
		active := current.registrationCodeID
		if receipt.Attempt.Operation == CommandRequestProfileEmail {
			active = current.PendingEmail.Challenge.ID
		}
		switch {
		case active == "":
			receipt.Recovery = RequestEmailCode
		case active != delivery.id:
			receipt.Recovery = CheckAccount
		case receipt.Storage.Kind == StorageDurabilityUncertain:
			receipt.Recovery = EnterEmailCode
		default:
			receipt.Recovery = UseSessionCode
		}
	} else {
		receipt.Recovery = commandRecovery(receipt, current)
	}
	return receipt
}

func commandRecovery(receipt CommandFailure, current Snapshot) RecoveryAction {
	if receipt.SelectionChanged {
		return CheckAccount
	}
	op := receipt.Attempt.Operation
	switch receipt.Attempt.Outcome {
	case Unconfirmed:
		switch op {
		case CommandPassword:
			return UseNewPassword
		case CommandVerify, CommandResume, CommandRegister:
			return CheckRegistration
		case CommandRevokeCurrent:
			return CheckDevice
		case CommandRevoke:
			return RetryRevocation
		case CommandNickname, CommandConfirmProfileEmail:
			if op == CommandNickname && current.ProfileReview.Nickname ||
				op == CommandConfirmProfileEmail && current.ProfileReview.Email {
				return CheckChange
			}
			// The delivery may have been replaced during the outcome check.
			// Preserve the unknown result without reviving the obsolete form.
			return ""
		case CommandRequestProfileEmail, CommandEmail:
			return CheckDelivery
		case CommandLogin:
			return RetryLater
		}
	case Confirmed:
		if receipt.Effect == AwaitingSave && (op == CommandVerify || op == CommandRegister || op == CommandResume) {
			return ResumeRegistration
		}
		// A password change keeps the current device credential. A failed
		// write alone calls for storage repair, not another login.
		if op == CommandPassword && (receipt.Code == FailureCredentialRevoked || receipt.Code == FailureInvalidDeviceCredential) {
			return UseNewPassword
		}
		return ""
	}
	return current.recoveryForFailure(receipt)
}

// When the outcome alone gives no guidance, the latest delivery or scheduled
// retry can change which recovery action is still available.
func (current Snapshot) recoveryForFailure(receipt CommandFailure) RecoveryAction {
	op := receipt.Attempt.Operation
	if receipt.Code == FailureEmailCodeIncorrect {
		if op == CommandVerify && !current.EmailCodePending || op == CommandConfirmProfileEmail && current.PendingEmail.Challenge.ID == "" {
			return RequestEmailCode
		}
	}
	if receipt.Code == FailureSetupChanged && current.State == EmailRequired {
		// Another process may already have delivered the code we need.
		return current.Recovery
	}
	if op == CommandResume && (receipt.Code == FailureUnreachable || receipt.Code == FailureTimeout) {
		return CheckRegistration
	}
	if op == CommandConfirmProfileEmail && (receipt.Code == FailureSetupChanged || receipt.Code == FailureEmailCodeRejected) {
		// A different delivery won the race. Asking for more mail would
		// invalidate the new code too.
		if current.PendingEmail.Challenge.ID != "" {
			return EnterEmailCode
		}
		if receipt.Code == FailureSetupChanged {
			return CheckAccount
		}
	}
	if op == CommandRefresh && current.Recovery == WaitForRetry && current.Failure.sameCause(receipt.Failure) {
		return WaitForRetry
	}
	return current.failureRecovery(receipt.Failure)
}

// Two refreshes can hit the same limit a second apart. The wait changes
// the displayed time, but it does not create a second recovery action.
func (issue Failure) sameCause(other Failure) bool {
	issue.RetryAfterSeconds, other.RetryAfterSeconds = 0, 0
	return issue == other
}

func (s Snapshot) failureRecovery(issue Failure) RecoveryAction {
	switch issue.Code {
	case FailureInvalidDeviceCredential, FailureCredentialRevoked, FailureUnknownAccount:
		if s.Username != "" || s.unsavedPasswordChange {
			return SignInAgain
		}
		// The password may have been set on another device or in a previous process.
		return SignInIfConfigured
	case FailureAlreadyRegistered, FailureCredentialOwner, FailureAccountChanged:
		return CheckAccount
	case FailureEmailCodeIncorrect:
		return EnterEmailCode
	case FailureEmailRequired, FailureEmailCodeRejected:
		return RequestEmailCode
	case FailureSetupChanged, FailureSetupExpired:
		return RestartRegistration
	case FailureRateLimited, FailureTimeout, FailureOperation:
		return RetryLater
	case FailureServiceResponse:
		if issue.ResponseIssue != ResponseExpired {
			return RetryLater
		}
	}
	return ""
}
