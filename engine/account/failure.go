package account

import (
	"context"
	"errors"
	"net/url"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
)

var (
	errInvalidLogin      = errors.New("invalid login credentials")
	errAlreadyRegistered = errors.New("account is already registered")
	errEmailRequired     = errors.New("request a verification email first")
	errInvalidCode       = errors.New("invalid verification code")
	errSetupChanged      = errors.New("account setup changed")
	errSetupExpired      = errors.New("account setup expired")
)

const denialCredentials = "credentials"

// FailureCode identifies the recovery action independently of the authority wire format.
type FailureCode string

const (
	FailureInvalidLogin              FailureCode = "invalid_login_credentials"
	FailureInvalidDeviceCredential   FailureCode = "invalid_device_credential"
	FailureAccountBlocked            FailureCode = "account_blocked"
	FailureCredentialRevoked         FailureCode = "credential_revoked"
	FailureUnknownAccount            FailureCode = "unknown_account"
	FailureCredentialOwner           FailureCode = "credential_owner"
	FailureDenied                    FailureCode = "account_denied"
	FailureAccountChanged            FailureCode = "account_changed"
	FailureStorage                   FailureCode = "account_storage_error"
	FailureUnreachable               FailureCode = "account_service_unreachable"
	FailureServiceResponse           FailureCode = "account_service_response"
	FailureInvalidInput              FailureCode = "invalid_account_input"
	FailureUsernameTaken             FailureCode = "username_taken"
	FailureEmailTaken                FailureCode = "email_taken"
	FailureEmailRegistrationDisabled FailureCode = "email_registration_disabled"
	FailureEmailCodeIncorrect        FailureCode = "email_code_incorrect"
	FailureEmailCodeRejected         FailureCode = "email_code_rejected"
	FailureEmailRequired             FailureCode = "email_required"
	FailureAlreadyRegistered         FailureCode = "already_registered"
	FailureSetupChanged              FailureCode = "account_setup_changed"
	FailureSetupExpired              FailureCode = "account_setup_expired"
	FailureRateLimited               FailureCode = "rate_limited"
	FailureInvalidNickname           FailureCode = "invalid_nickname"
	FailureNicknameCooldown          FailureCode = "nickname_cooldown"
	FailureInvalidEmail              FailureCode = "invalid_email"
	FailureUnsupportedEmail          FailureCode = "unsupported_email"
	FailureEmailDeliveryUnavailable  FailureCode = "email_delivery_unavailable"
	FailureTimeout                   FailureCode = "account_timeout"
	FailureOperation                 FailureCode = "account_operation_failed"
)

// DenialCode also interprets persisted denials, which always concern a saved identity.
func DenialCode(reason string) FailureCode {
	switch reason {
	case denialCredentials:
		return FailureInvalidDeviceCredential
	case denialCredentialRevoked:
		return FailureCredentialRevoked
	case denialAccountBlocked:
		return FailureAccountBlocked
	case "unknown_account":
		return FailureUnknownAccount
	case "credential_owner":
		return FailureCredentialOwner
	case "username_taken":
		return FailureUsernameTaken
	case "email_taken":
		return FailureEmailTaken
	case "email_registration_disabled":
		return FailureEmailRegistrationDisabled
	default:
		return FailureDenied
	}
}

func (remote *fault) code() FailureCode {
	spec, ok := authorityFaults[remote.Kind]
	if !ok {
		return FailureServiceResponse
	}
	if spec.code == FailureDenied {
		return DenialCode(remote.Reason)
	}
	return spec.code
}

// CommandErrorCode keeps the authority decision primary even if persisting it
// also failed. DescribeStorageFailure exposes that independent recovery step.
func CommandErrorCode(err error) FailureCode {
	if errors.Is(err, errInvalidLogin) {
		return FailureInvalidLogin
	}
	if remote, ok := errors.AsType[*fault](err); ok {
		return remote.code()
	}
	if errors.Is(err, ErrSuperseded) {
		return FailureAccountChanged
	}
	if _, ok := DescribeStorageFailure(err); ok {
		return FailureStorage
	}
	if _, ok := errors.AsType[*requestFailure](err); ok {
		return FailureUnreachable
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return FailureUnreachable
	}
	if _, ok := errors.AsType[HTTPStatusError](err); ok {
		return FailureServiceResponse
	}
	switch {
	case errors.Is(err, errEmailCodeIncorrect), errors.Is(err, errInvalidCode):
		return FailureEmailCodeIncorrect
	case errors.Is(err, errEmailCodeRejected):
		return FailureEmailCodeRejected
	case errors.Is(err, errEmailRequired):
		return FailureEmailRequired
	case errors.Is(err, errAlreadyRegistered):
		return FailureAlreadyRegistered
	case errors.Is(err, errSetupChanged):
		return FailureSetupChanged
	case errors.Is(err, errSetupExpired):
		return FailureSetupExpired
	case errors.Is(err, context.DeadlineExceeded):
		return FailureTimeout
	case errors.Is(err, serviceauthority.ErrFormat), errors.Is(err, serviceauthority.ErrSignature),
		errors.Is(err, serviceauthority.ErrExpired), errors.Is(err, serviceauthority.ErrRollback),
		errors.Is(err, errInvalidRegistrationChallenge):
		return FailureServiceResponse
	default:
		return FailureOperation
	}
}

func commandFailureFields(fields diagnostics.Fields, err error) {
	code := CommandErrorCode(err)
	fields["error_code"] = diagnostics.Text(string(code))
	if storage, ok := DescribeStorageFailure(err); ok {
		fields["storage_kind"] = diagnostics.Text(string(storage.Kind))
	}
	if code == FailureUnreachable {
		if issue := DescribeConnectionIssue(err); issue != "" {
			fields["connection_issue"] = diagnostics.Text(string(issue))
		}
	}
	if status, ok := errors.AsType[HTTPStatusError](err); ok {
		fields["http_status"] = diagnostics.Uint(uint64(status))
	}
}
