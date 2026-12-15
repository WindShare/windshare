package account

import (
	"encoding/base64"
	"errors"
)

// RecoveryAction is advice for one receipt or one current state. It never
// authorizes a retry, a change of account, or a different share attribution.
type RecoveryAction string

const (
	SignInAgain          RecoveryAction = "sign_in_again"
	UseNewPassword       RecoveryAction = "use_new_password"
	SwitchAccountOrRelay RecoveryAction = "switch_account_or_relay"
	CheckAccount         RecoveryAction = "check_account"
	CheckChange          RecoveryAction = "check_change"
	EnterEmailCode       RecoveryAction = "enter_email_code"
	RequestEmailCode     RecoveryAction = "request_email_code"
	RestartRegistration  RecoveryAction = "restart_registration"
	RetryLater           RecoveryAction = "retry_later"
	WaitForRetry         RecoveryAction = "wait_for_retry"
)

type commandKind uint8

const (
	commandRefresh commandKind = iota + 1
	commandRegister
	commandPassword
	commandRevoke
	commandNickname
	commandRequestProfileEmail
	commandConfirmProfileEmail
)

// A second process may switch credentials before the UI reads the result.
// Keep only public identity keys, never the secret or the submitted inputs.
type commandError struct {
	operation           commandKind
	cause               error
	account, credential string
}

func (e *commandError) Error() string { return e.cause.Error() }
func (e *commandError) Unwrap() error { return e.cause }

func (operation commandKind) bindFailure(record Record, err error) error {
	if err == nil {
		return nil
	}
	failure := &commandError{operation: operation, cause: err}
	if credential := record.Credential; credential != nil {
		failure.account = base64.RawURLEncoding.EncodeToString(credential.Account[:])
		failure.credential = base64.RawURLEncoding.EncodeToString(credential.ID[:])
	}
	return failure
}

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

// ResolveCommandFailure freezes the advice at completion. A later state update
// has its own recovery, independent of this command's remote outcome.
func ResolveCommandFailure(err error, current Snapshot) CommandFailure {
	result := describeCommandFailure(err)
	var operation commandKind
	if target, ok := errors.AsType[*commandError](err); ok {
		operation = target.operation
		if target.account != current.Account || target.credential != current.Credential {
			result.SelectionChanged = true
		}
	}
	result.Recovery = commandRecovery(operation, result, current)
	return result
}

func commandRecovery(operation commandKind, receipt CommandFailure, current Snapshot) RecoveryAction {
	if receipt.SelectionChanged {
		return CheckAccount
	}
	switch receipt.Change {
	case ChangeUnconfirmed:
		if operation == commandPassword {
			return UseNewPassword
		}
		return CheckChange
	case PasswordChanged:
		switch receipt.Code {
		case FailureCredentialRevoked, FailureInvalidDeviceCredential, FailureStorage:
			return UseNewPassword
		}
		return ""
	case VerificationSent:
		// A failed save leaves no new challenge for the next CLI invocation.
		return RequestEmailCode
	case "":
		// A scheduled ticket refresh cannot replay a manual edit, even if
		// both requests encountered exactly the same service failure.
		if operation == commandRefresh && current.Recovery == WaitForRetry && current.Failure == receipt.Failure {
			return WaitForRetry
		}
		if current.State == Denied && current.Failure.Code == receipt.Code {
			return current.Recovery
		}
		return failureRecovery(receipt.Failure, current.Username != "")
	default:
		// A local failure cannot undo a confirmed mutation.
		return ""
	}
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
