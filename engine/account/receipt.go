package account

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"

	"github.com/windshare/windshare/core/diagnostics"
)

// Operation identifies the work that produced a receipt. The trace keeps the
// requested action even when an email request leads to registration recovery.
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

func (attempt Attempt) effect(failure Failure) Effect {
	if attempt.Outcome != Confirmed {
		return ""
	}
	switch attempt.Operation {
	case CommandPassword, CommandNickname, CommandConfirmProfileEmail, CommandRevoke, CommandRevokeCurrent:
		return ChangeApplied
	case CommandLogin, CommandCompleteLogin, CommandRegister, CommandVerify, CommandResume:
		switch failure.Storage.Kind {
		case StorageDurabilityUncertain:
			return ChangeApplied
		case StorageCommitUnknown:
			return ""
		}
		if failure.Code == FailureStorage {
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
type selectionKey struct {
	account, credential string
}

func (record Record) selectionKey() selectionKey {
	if credential := record.Credential; credential != nil {
		return selectionKey{
			account:    base64.RawURLEncoding.EncodeToString(credential.Account[:]),
			credential: base64.RawURLEncoding.EncodeToString(credential.ID[:]),
		}
	}
	return selectionKey{}
}

type commandError struct {
	operation Operation
	cause     error
	selectionKey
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
	target := record.selectionKey()
	// A published login changes its own selection. Compare future snapshots
	// against the installed credential, not the one used to start the command.
	if write, ok := errors.AsType[*accountWriteError](err); ok && write.applied() {
		target = write.selected
	}
	return &commandError{operation: operation, cause: err, selectionKey: target}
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

// A command can share its lookup with a later renewal. Carry only the
// correlation fields across that handoff, never a caller's request or context.
type commandTrace struct {
	id       string
	originID string
	action   Operation
}
type commandTraceKey struct{}

// WithOperationID associates an opaque host operation ID with engine diagnostics.
// Callers must not derive the ID from command arguments or credentials.
func WithOperationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, commandTraceKey{}, commandTrace{id: id})
}

func traceOf(ctx context.Context) commandTrace {
	trace, _ := ctx.Value(commandTraceKey{}).(commandTrace)
	return trace
}

func (service *Service) commandContext(ctx context.Context, action Operation) context.Context {
	if service == nil || !service.config.Diagnostics.Enabled() {
		return ctx
	}
	trace := traceOf(ctx)
	if trace.id == "" {
		trace.id = rand.Text()
	}
	trace.action = action
	return context.WithValue(ctx, commandTraceKey{}, trace)
}

// A retry is its own command. Only link it once the caller has matched the
// pending operation, so a stale action cannot claim a newer login.
func (service *Service) withCommandOrigin(ctx context.Context, origin commandTrace) context.Context {
	if origin.id == "" || !service.config.Diagnostics.Enabled() {
		return ctx
	}
	trace := traceOf(ctx)
	if trace.id == origin.id || trace.originID != "" {
		return ctx
	}
	trace.originID = origin.id
	return context.WithValue(ctx, commandTraceKey{}, trace)
}

func (trace commandTrace) addTo(fields diagnostics.Fields) {
	if trace.id != "" {
		fields["operation_id"] = diagnostics.Text(trace.id)
	}
	if trace.originID != "" {
		fields["origin_operation_id"] = diagnostics.Text(trace.originID)
	}
	if trace.action != "" {
		fields["action"] = diagnostics.Text(string(trace.action))
	}
}

func (service *Service) emitCommandEvent(ctx context.Context, event string, fields diagnostics.Fields) {
	traceOf(ctx).addTo(fields)
	service.emitDiagnostic(event, fields)
}

func (service *Service) finishCommand(ctx context.Context, op Operation, record Record, err error) error {
	err = op.bindFailure(record, err)
	if service == nil || !service.config.Diagnostics.Enabled() {
		return err
	}
	event := "account_command_completed"
	if err != nil && (op == CommandRegister || op == CommandResume) {
		event = "account_registration_failed"
	}
	service.emitCommandResult(ctx, event, op, err, diagnostics.Fields{})
	return err
}

func (service *Service) emitCommandResult(ctx context.Context, event string, op Operation, err error, fields diagnostics.Fields) {
	if err != nil {
		fields["state"] = diagnostics.Text("failed")
		service.mu.Lock()
		current := service.selectionSnapshotLocked(service.state, service.config.Now())
		service.mu.Unlock()
		ResolveCommandFailure(err, current).AddDiagnosticFields(fields)
	} else {
		fields["state"] = diagnostics.Text("succeeded")
		op.AddSuccessDiagnosticFields(fields)
	}
	service.emitCommandEvent(ctx, event, fields)
}

// Registration and refresh can succeed on a cached prompt. Cancelling a
// pending switch is entirely local. Neither implies an authority confirmation.
func (op Operation) AddSuccessDiagnosticFields(fields diagnostics.Fields) {
	fields["operation"] = diagnostics.Text(string(op))
	switch op {
	case CommandLogin, CommandCompleteLogin, CommandResume, CommandPassword,
		CommandNickname, CommandRequestProfileEmail, CommandConfirmProfileEmail,
		CommandEmail, CommandVerify, CommandRevoke, CommandRefreshProfile:
		fields["remote_outcome"] = diagnostics.Text(string(Confirmed))
	}
}

func (service *Service) emitOutcomeCheck(ctx context.Context, event string, original error, confirmed bool, err error) {
	if !service.config.Diagnostics.Enabled() {
		return
	}
	trigger := DescribeFailure(original)
	fields := diagnostics.Fields{
		"trigger_code": diagnostics.Text(string(trigger.Code)),
		"confirmed":    diagnostics.Bool(confirmed),
	}
	if trigger.ConnectionIssue != "" {
		fields["trigger_connection_issue"] = diagnostics.Text(string(trigger.ConnectionIssue))
	}
	if trigger.ResponseIssue != "" {
		fields["trigger_response_issue"] = diagnostics.Text(string(trigger.ResponseIssue))
	}
	if trigger.HTTPStatus != 0 {
		fields["trigger_http_status"] = diagnostics.Uint(uint64(trigger.HTTPStatus))
	}
	DescribeFailure(err).AddDiagnosticFields(fields)
	service.emitCommandEvent(ctx, event, fields)
}

func describeCommandFailure(err error) CommandFailure {
	result := CommandFailure{Failure: DescribeFailure(err)}
	if command, ok := errors.AsType[*commandError](err); ok {
		result.Attempt = Attempt{Operation: command.operation, Outcome: remoteOutcome(err)}
		result.Effect = result.Attempt.effect(result.Failure)
	}
	return result
}

func (failure CommandFailure) AddDiagnosticFields(fields diagnostics.Fields) {
	failure.Failure.AddDiagnosticFields(fields)
	if failure.Attempt.Outcome == Confirmed && failure.Storage.Kind != "" {
		fields["local_commit"] = diagnostics.Text(failure.Storage.commitResult())
	}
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
