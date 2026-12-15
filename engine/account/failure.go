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

// Persisted denials always concern a saved identity. Login handles passwords at its endpoint.
func denialCode(reason string) FailureCode {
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
		return denialCode(remote.Reason)
	}
	return spec.code
}

type ResponseIssue string

const (
	ResponseFormat    ResponseIssue = "invalid_format"
	ResponseSignature ResponseIssue = "signature_rejected"
	ResponseExpired   ResponseIssue = "expired"
	ResponseRollback  ResponseIssue = "generation_rollback"
	ResponseChallenge ResponseIssue = "invalid_challenge"
)

// Failure describes why the account operation could not finish locally.
// A refusal may coincide with a failed write or a concurrent account switch.
type Failure struct {
	Code             FailureCode     `json:"code"`
	Storage          StorageFailure  `json:"storage,omitzero"`
	ConnectionIssue  ConnectionIssue `json:"connection_issue,omitempty"`
	ResponseIssue    ResponseIssue   `json:"response_issue,omitempty"`
	HTTPStatus       int             `json:"http_status,omitempty"`
	SelectionChanged bool            `json:"selection_changed,omitempty"`
}

// The relay admission port carries errors. Keep the classification available
// to consumers while its text remains safe for transport diagnostics.
type admissionFailure struct{ issue Failure }

func (err admissionFailure) Error() string { return string(err.issue.Code) }

func denialFailure(reason string) Failure {
	return Failure{Code: denialCode(reason)}
}

func DescribeFailure(err error) Failure {
	if err == nil {
		return Failure{}
	}
	if admission, ok := errors.AsType[admissionFailure](err); ok {
		return admission.issue
	}
	if errors.Is(err, errInvalidLogin) {
		return Failure{Code: FailureInvalidLogin}
	}
	storage := describeStorageFailure(err)
	if remote, ok := errors.AsType[*fault](err); ok {
		return Failure{Code: remote.code(), Storage: storage, SelectionChanged: errors.Is(err, ErrSuperseded)}
	}
	if errors.Is(err, ErrSuperseded) {
		return Failure{Code: FailureAccountChanged, SelectionChanged: true}
	}
	if storage.Kind != "" {
		return Failure{Code: FailureStorage, Storage: storage}
	}
	if _, ok := errors.AsType[*requestFailure](err); ok {
		return Failure{Code: FailureUnreachable, ConnectionIssue: describeConnectionIssue(err)}
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return Failure{Code: FailureUnreachable, ConnectionIssue: describeConnectionIssue(err)}
	}
	if status, ok := errors.AsType[HTTPStatusError](err); ok {
		return Failure{Code: FailureServiceResponse, HTTPStatus: int(status)}
	}
	if issue := responseIssue(err); issue != "" {
		return Failure{Code: FailureServiceResponse, ResponseIssue: issue}
	}
	return Failure{Code: localFailureCode(err)}
}

func localFailureCode(err error) FailureCode {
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
	default:
		return FailureOperation
	}
}

func responseIssue(err error) ResponseIssue {
	switch {
	case errors.Is(err, errInvalidRegistrationChallenge):
		return ResponseChallenge
	case errors.Is(err, serviceauthority.ErrSignature):
		return ResponseSignature
	case errors.Is(err, serviceauthority.ErrExpired):
		return ResponseExpired
	case errors.Is(err, serviceauthority.ErrRollback):
		return ResponseRollback
	case errors.Is(err, serviceauthority.ErrFormat):
		return ResponseFormat
	default:
		return ""
	}
}

// AddDiagnosticFields keeps event names and failure dimensions consistent
// across the engine and native hosts without logging filesystem paths.
func (failure Failure) AddDiagnosticFields(fields diagnostics.Fields) {
	if failure.Code == "" {
		return
	}
	fields["error_code"] = diagnostics.Text(string(failure.Code))
	if failure.Storage.Kind != "" {
		fields["storage_kind"] = diagnostics.Text(string(failure.Storage.Kind))
	}
	if failure.ConnectionIssue != "" {
		fields["connection_issue"] = diagnostics.Text(string(failure.ConnectionIssue))
	}
	if failure.ResponseIssue != "" {
		fields["response_issue"] = diagnostics.Text(string(failure.ResponseIssue))
	}
	if failure.HTTPStatus != 0 {
		fields["http_status"] = diagnostics.Uint(uint64(failure.HTTPStatus))
	}
	if failure.SelectionChanged {
		fields["selection_changed"] = diagnostics.Bool(true)
	}
}
