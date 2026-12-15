package account

import (
	"errors"
	"net/http"

	"github.com/windshare/windshare/core/diagnostics"
)

// ChangeOutcome belongs to one command. A later snapshot may already describe
// a different account, so it cannot tell us what happened to this request.
type ChangeOutcome string

const (
	ChangeUnconfirmed ChangeOutcome = "unconfirmed"
	PasswordChanged   ChangeOutcome = "password_changed"
	CredentialRevoked ChangeOutcome = "credential_revoked"
	NicknameChanged   ChangeOutcome = "nickname_changed"
	EmailChanged      ChangeOutcome = "email_changed"
	VerificationSent  ChangeOutcome = "verification_sent"
	AccountIssued     ChangeOutcome = "account_issued"
	LoginAuthorized   ChangeOutcome = "login_authorized"
)

type CommandFailure struct {
	Failure
	Change   ChangeOutcome  `json:"change,omitempty"`
	Recovery RecoveryAction `json:"recovery,omitempty"`
}

type changeError struct {
	outcome ChangeOutcome
	cause   error
}

func (e *changeError) Error() string { return string(e.outcome) + ": " + e.cause.Error() }
func (e *changeError) Unwrap() error { return e.cause }

// Once the authority has confirmed a mutation, a failed local commit must
// never instruct the caller to repeat the mutation.
func afterConfirmation(outcome ChangeOutcome, err error) error {
	if err == nil {
		return nil
	}
	return &changeError{outcome: outcome, cause: err}
}

// A lost reply may follow a successful write. Explicit refusals and failures
// before establishing a connection are safe to report on their own.
func mutationFailure(err error) error {
	if _, ok := errors.AsType[*requestFailure](err); ok {
		switch describeConnectionIssue(err) {
		case ConnectionDNS, ConnectionProxy, ConnectionTLS, ConnectionRefused:
			return err
		}
	} else if status, ok := errors.AsType[HTTPStatusError](err); ok {
		if status < http.StatusInternalServerError {
			return err
		}
	} else if responseIssue(err) == "" {
		return err
	}
	return &changeError{outcome: ChangeUnconfirmed, cause: err}
}

func describeCommandFailure(err error) CommandFailure {
	result := CommandFailure{Failure: DescribeFailure(err)}
	if change, ok := errors.AsType[*changeError](err); ok {
		result.Change = change.outcome
	}
	return result
}

func (failure CommandFailure) AddDiagnosticFields(fields diagnostics.Fields) {
	failure.Failure.AddDiagnosticFields(fields)
	if failure.Recovery != "" {
		fields["recovery"] = diagnostics.Text(string(failure.Recovery))
	}
	if failure.Change != "" {
		fields["change"] = diagnostics.Text(string(failure.Change))
	}
}
