package account

import (
	"context"
	"encoding/base64"
	"errors"

	"github.com/windshare/windshare/core/diagnostics"
)

// Operation is the request the caller meant to make. In particular, a lost
// reply must not erase whether a password or a device was being changed.
type Operation string

const (
	CommandRefresh             Operation = "refresh"
	CommandRefreshProfile      Operation = "refresh_profile"
	CommandRegister            Operation = "register"
	CommandResume              Operation = "resume"
	CommandLogin               Operation = "login"
	CommandCompleteLogin       Operation = "complete_login"
	CommandCancelLogin         Operation = "cancel_login"
	CommandPassword            Operation = "password"
	CommandRevoke              Operation = "revoke"
	CommandRevokeCurrent       Operation = "revoke_current"
	CommandNickname            Operation = "nickname"
	CommandRequestProfileEmail Operation = "request_profile_email"
	CommandConfirmProfileEmail Operation = "confirm_profile_email"
	CommandEmail               Operation = "email"
	CommandVerify              Operation = "verify"
)

type RemoteOutcome string

const (
	NotSubmitted RemoteOutcome = "not_submitted"
	Rejected     RemoteOutcome = "rejected"
	Unconfirmed  RemoteOutcome = "unconfirmed"
	Confirmed    RemoteOutcome = "confirmed"
)

type Attempt struct {
	Operation Operation     `json:"operation"`
	Outcome   RemoteOutcome `json:"outcome"`
}

// Effect describes the user's change independently of the authority reply.
// A local cache failure cannot undo an applied profile edit, but it can
// prevent a new identity from becoming the selection.
type Effect string

const (
	ChangeApplied Effect = "applied"
	AwaitingSave  Effect = "awaiting_save"
)

func (attempt Attempt) effect(code FailureCode) Effect {
	if attempt.Outcome != Confirmed {
		return ""
	}
	switch attempt.Operation {
	case CommandPassword, CommandNickname, CommandConfirmProfileEmail, CommandRevoke, CommandRevokeCurrent:
		return ChangeApplied
	case CommandLogin, CommandCompleteLogin, CommandRegister, CommandVerify, CommandResume:
		if code == FailureStorage {
			return AwaitingSave
		}
	}
	return ""
}

type CommandFailure struct {
	Effect Effect `json:"effect,omitempty"`
	Failure
	Attempt  Attempt        `json:"attempt,omitzero"`
	Recovery RecoveryAction `json:"recovery,omitempty"`
}

// Bind only non-secret identity keys. The operation may outlive the selection,
// and a refreshed snapshot must never supply a different target's capabilities.
type commandError struct {
	operation           Operation
	cause               error
	account, credential string
}

func (e *commandError) Error() string { return e.cause.Error() }
func (e *commandError) Unwrap() error { return e.cause }

func (operation Operation) bindFailure(record Record, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*commandError](err); ok {
		return err
	}
	failure := &commandError{operation: operation, cause: err}
	if credential := record.Credential; credential != nil {
		failure.account = base64.RawURLEncoding.EncodeToString(credential.Account[:])
		failure.credential = base64.RawURLEncoding.EncodeToString(credential.ID[:])
	}
	return failure
}

// Only the request boundary knows whether an error came from the authority.
// The same fault can describe local validation or a cached denial.
type remoteError struct {
	outcome RemoteOutcome
	cause   error
}

func (e *remoteError) Error() string { return e.cause.Error() }
func (e *remoteError) Unwrap() error { return e.cause }

func (outcome RemoteOutcome) failure(err error) error {
	if err == nil {
		return nil
	}
	return &remoteError{outcome: outcome, cause: err}
}

func remoteOutcome(err error) RemoteOutcome {
	if reported, ok := errors.AsType[*remoteError](err); ok {
		return reported.outcome
	}
	return NotSubmitted
}

func canCheckOutcome(ctx context.Context, err error) bool {
	return remoteOutcome(err) == Unconfirmed && ctx.Err() == nil
}

func (service *Service) emitOutcomeCheck(event string, record Record, confirmed bool, err error) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	fields := diagnostics.Fields{"confirmed": diagnostics.Bool(confirmed)}
	credentialFields(fields, record.Credential)
	if record.Proof != nil {
		fields["challenge_id"] = diagnostics.Text(record.Proof.Challenge.ID)
	}
	DescribeFailure(err).AddDiagnosticFields(fields)
	service.emitDiagnostic(event, fields)
}

func describeCommandFailure(err error) CommandFailure {
	result := CommandFailure{Failure: DescribeFailure(err)}
	if command, ok := errors.AsType[*commandError](err); ok {
		result.Attempt = Attempt{Operation: command.operation, Outcome: remoteOutcome(err)}
		result.Effect = result.Attempt.effect(result.Code)
	}
	return result
}

func (failure CommandFailure) AddDiagnosticFields(fields diagnostics.Fields) {
	failure.Failure.AddDiagnosticFields(fields)
	if failure.Effect != "" {
		fields["effect"] = diagnostics.Text(string(failure.Effect))
	}
	if failure.Recovery != "" {
		fields["recovery"] = diagnostics.Text(string(failure.Recovery))
	}
	if failure.Attempt.Operation != "" {
		fields["operation"] = diagnostics.Text(string(failure.Attempt.Operation))
		fields["remote_outcome"] = diagnostics.Text(string(failure.Attempt.Outcome))
	}
}
