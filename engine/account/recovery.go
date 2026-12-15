package account

import "errors"

// RecoveryAction is advice for one receipt or one current state. It never
// authorizes a retry, a change of account, or a different share attribution.
type RecoveryAction string

const (
	SignInAgain          RecoveryAction = "sign_in_again"
	UseNewPassword       RecoveryAction = "use_new_password"
	SwitchAccountOrRelay RecoveryAction = "switch_account_or_relay"
	CheckAccount         RecoveryAction = "check_account"
	CheckChange          RecoveryAction = "check_change"
	CheckDevice          RecoveryAction = "check_device"
	CheckRevocation      RecoveryAction = "check_revocation"
	CheckDelivery        RecoveryAction = "check_delivery"
	EnterEmailCode       RecoveryAction = "enter_email_code"
	UseSessionCode       RecoveryAction = "use_session_code"
	RequestEmailCode     RecoveryAction = "request_email_code"
	RestartRegistration  RecoveryAction = "restart_registration"
	RetryLater           RecoveryAction = "retry_later"
	WaitForRetry         RecoveryAction = "wait_for_retry"
)

func (s Snapshot) recovery(hasLogin bool) RecoveryAction {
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
	return failureRecovery(s.Failure, hasLogin)
}

// ResolveCommandFailure freezes advice at completion. A later snapshot
// has its own recovery and cannot supply a different account's capabilities.
func ResolveCommandFailure(err error, current Snapshot) CommandFailure {
	receipt := describeCommandFailure(err)
	if target, ok := errors.AsType[*commandError](err); ok && (target.account != "" || receipt.Attempt.Outcome != NotSubmitted) &&
		(target.account != current.Account || target.credential != current.Credential) {
		receipt.SelectionChanged = true
	}
	if delivery, ok := errors.AsType[*deliveryFailure](err); ok && !receipt.SelectionChanged {
		active := current.registrationCodeID
		if receipt.Attempt.Operation == CommandRequestProfileEmail {
			active = current.PendingEmail.Challenge.ID
		}
		switch {
		case active == "":
			receipt.Recovery = RequestEmailCode
		case active != delivery.id:
			receipt.Recovery = CheckAccount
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
		case CommandRegister, CommandVerify:
			return RestartRegistration
		case CommandRevokeCurrent:
			return CheckDevice
		case CommandRevoke:
			return CheckRevocation
		case CommandNickname, CommandConfirmProfileEmail:
			return CheckChange
		case CommandRequestProfileEmail, CommandEmail:
			return CheckDelivery
		case CommandLogin:
			return RetryLater
		}
	case Confirmed:
		if op == CommandPassword {
			switch receipt.Code {
			case FailureCredentialRevoked, FailureInvalidDeviceCredential, FailureStorage:
				return UseNewPassword
			}
		}
		return ""
	}
	if op == CommandRefresh && current.Recovery == WaitForRetry && current.Failure == receipt.Failure {
		return WaitForRetry
	}
	if current.State == Denied && current.Failure.Code == receipt.Code {
		return current.Recovery
	}
	return failureRecovery(receipt.Failure, current.Username != "")
}

func failureRecovery(issue Failure, hasLogin bool) RecoveryAction {
	switch issue.Code {
	case FailureInvalidDeviceCredential, FailureCredentialRevoked, FailureUnknownAccount:
		if hasLogin {
			return SignInAgain
		}
		return SwitchAccountOrRelay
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
