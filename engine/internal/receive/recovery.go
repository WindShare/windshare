package receive

import (
	"context"
	"errors"
	"slices"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
)

type RecoveryAction uint8

const (
	RecoveryExit RecoveryAction = iota + 1
	RecoveryRetry
	RecoveryDiscard
)

func (action RecoveryAction) String() string {
	switch action {
	case RecoveryExit:
		return "exit"
	case RecoveryRetry:
		return "retry"
	case RecoveryDiscard:
		return "discard"
	default:
		return ""
	}
}

type RecoveryReason uint8

const (
	// Zero value is reserved for an unset or unclassified RecoveryOutcome so
	// uninitialized failures fail closed (not completed and not retryable).
	// RecoveryTransferCompleted indicates the transfer itself finished with no
	// domain failure reason (nothing left to retry); NeedsInspection() or
	// CleanupPending() may still be true if post-completion retirement or
	// authority close failed.
	RecoveryTransferCompleted RecoveryReason = iota + 1
	RecoveryTransferFailure
	RecoveryCollision
	RecoveryOwnershipUnknown
	// Local checkpoint metadata disagrees with the opened remote revision.
	RecoveryCheckpointRevisionConflict
	RecoverySelectionMissing
	RecoverySourceOmitted
	RecoveryInvalidRequest
	// Destination preparation was rejected because an existing persisted
	// operation needs attention before retrying the same request.
	RecoveryOutputAttention
	// An internal output, dependency, peer-setup, or settlement contract failed.
	RecoveryContractFailure
)

func (reason RecoveryReason) String() string {
	switch reason {
	case 0:
		return "unclassified"
	case RecoveryTransferCompleted:
		return "transfer_completed"
	case RecoveryTransferFailure:
		return "transfer_failure"
	case RecoveryCollision:
		return "collision"
	case RecoveryOwnershipUnknown:
		return "ownership_unknown"
	case RecoveryCheckpointRevisionConflict:
		return "checkpoint_revision_conflict"
	case RecoverySelectionMissing:
		return "selection_missing"
	case RecoverySourceOmitted:
		return "source_omitted"
	case RecoveryInvalidRequest:
		return "invalid_request"
	case RecoveryOutputAttention:
		return "output_attention"
	case RecoveryContractFailure:
		return "contract_failure"
	default:
		return ""
	}
}

type ShareStopSource uint8

const (
	ShareStopUnconfirmed ShareStopSource = iota
	ShareStopSender
	ShareStopRelays
)

func (source ShareStopSource) String() string {
	switch source {
	case ShareStopUnconfirmed:
		return "unconfirmed"
	case ShareStopSender:
		return "sender"
	case ShareStopRelays:
		return "relay_set"
	default:
		return ""
	}
}

type ProgressRetention uint8

const (
	// RetentionNone indicates no scratch state remains and no unfinished output
	// was discarded (no operation created, completed transfer, or finished
	// selection whose empty control directory retired cleanly).
	RetentionNone ProgressRetention = iota
	RetentionCheckpoints
	RetentionCleanupPending
	// RetentionDiscarded indicates unfinished staged output or checkpoints were
	// discarded while keeping any already-published files.
	RetentionDiscarded
)

func (retention ProgressRetention) String() string {
	switch retention {
	case RetentionNone:
		return "none"
	case RetentionCheckpoints:
		return "checkpoints"
	case RetentionCleanupPending:
		return "cleanup_pending"
	case RetentionDiscarded:
		return "discarded"
	default:
		return ""
	}
}

// HasRetainedOutput reports whether this operation still owns an unretired
// scratch directory on disk (either resumable checkpoints or pending cleanup).
func (retention ProgressRetention) HasRetainedOutput() bool {
	return retention == RetentionCheckpoints || retention == RetentionCleanupPending
}

type SourceDriftState uint8

const (
	SourceDriftNone SourceDriftState = iota
	// Some items changed at the source, while other unfinished items can still
	// finish by retrying this link.
	SourceDriftPartial
	// Every remaining unfinished item changed at the source; retrying this link
	// cannot complete them.
	SourceDriftExhausted
)

func (state SourceDriftState) String() string {
	switch state {
	case SourceDriftNone:
		return "none"
	case SourceDriftPartial:
		return "partial"
	case SourceDriftExhausted:
		return "exhausted"
	default:
		return ""
	}
}

// Retention, ShareStop, SourceDrift, Reason, and orthogonal inspection state
// are independent dimensions:
//   - Retention tracks the on-disk scratch lifecycle owned by this operation.
//   - ShareStop and SourceDrift capture link exhaustion independently of local
//     cleanup/inspection failures so requireOutputInspection never erases them.
//   - Reason classifies the primary transfer or request outcome.
//   - inspectionRequired (unexported; projected through NeedsInspection)
//     captures orthogonal cleanup, handle-close, or non-idle output failures
//     without duplicating intrinsic inspection states (RetentionCleanupPending,
//     RecoveryOutputAttention, RecoveryContractFailure).
type RecoveryOutcome struct {
	Retention          ProgressRetention
	Reason             RecoveryReason
	ShareStop          ShareStopSource
	SourceDrift        SourceDriftState
	inspectionRequired bool
}

func (outcome RecoveryOutcome) ShareStopped() bool { return outcome.ShareStop != ShareStopUnconfirmed }

func (outcome RecoveryOutcome) HasSourceDrift() bool { return outcome.SourceDrift != SourceDriftNone }

func (outcome RecoveryOutcome) SourceExhausted() bool {
	return outcome.SourceDrift == SourceDriftExhausted
}

func (outcome RecoveryOutcome) CleanupPending() bool {
	return outcome.Retention == RetentionCleanupPending
}

func (outcome RecoveryOutcome) intrinsicInspection() bool {
	return outcome.CleanupPending() ||
		outcome.Reason == RecoveryOutputAttention ||
		outcome.Reason == RecoveryContractFailure
}

// Normalized returns outcome with its internal inspection flag canonicalized
// for intrinsic inspection states so semantically equal values compare equal.
func (outcome RecoveryOutcome) Normalized() RecoveryOutcome {
	if outcome.intrinsicInspection() {
		outcome.inspectionRequired = false
	}
	return outcome
}

// WithInspectionRequired returns a copy that requires local inspection before
// acting on this operation (for example, after a cleanup, handle-close, or
// non-idle output failure orthogonal to Reason). Intrinsic inspection states
// already satisfy NeedsInspection and remain normalized.
func (outcome RecoveryOutcome) WithInspectionRequired() RecoveryOutcome {
	if !outcome.intrinsicInspection() {
		outcome.inspectionRequired = true
	}
	return outcome
}

// WithRetention returns a copy with Retention updated while preserving the
// canonical inspection normalization invariant.
func (outcome RecoveryOutcome) WithRetention(retention ProgressRetention) RecoveryOutcome {
	outcome.Retention = retention
	return outcome.Normalized()
}

// WithReason returns a copy with Reason updated while preserving the canonical
// inspection normalization invariant.
func (outcome RecoveryOutcome) WithReason(reason RecoveryReason) RecoveryOutcome {
	outcome.Reason = reason
	return outcome.Normalized()
}

// Equal reports whether two RecoveryOutcome values represent the same recovery
// state even if a caller modified exported fields directly.
func (outcome RecoveryOutcome) Equal(other RecoveryOutcome) bool {
	return outcome.Normalized() == other.Normalized()
}

// NeedsInspection reports whether a local cleanup, close, contract, or
// attention failure requires inspection before acting on this operation.
func (outcome RecoveryOutcome) NeedsInspection() bool {
	return outcome.inspectionRequired || outcome.intrinsicInspection()
}

// NeedsNewLink reports when this link cannot finish any remaining unfinished
// work because either the share ended or only source-changed items remain.
func (outcome RecoveryOutcome) NeedsNewLink() bool {
	return outcome.ShareStopped() || outcome.SourceExhausted()
}

// RetryableAfterInspection reports whether replaying the same request can still
// complete unfinished work once a reported failure is inspected and resolved.
// Completed transfers, discarded output, pending cleanup, exhausted links,
// missing selections, invalid requests, and contract failures return false.
func (outcome RecoveryOutcome) RetryableAfterInspection() bool {
	if outcome.NeedsNewLink() || outcome.CleanupPending() || outcome.Retention == RetentionDiscarded {
		return false
	}
	switch outcome.Reason {
	case RecoveryTransferFailure, RecoveryOutputAttention, RecoveryCollision, RecoveryOwnershipUnknown, RecoveryCheckpointRevisionConflict:
		return true
	default:
		return false
	}
}

// Retryable describes replaying the same request without first inspecting a
// local cleanup, contract, or ownership failure.
func (outcome RecoveryOutcome) Retryable() bool {
	return !outcome.NeedsInspection() && outcome.RetryableAfterInspection()
}

// Pause is a settled attempt while the operation still owns its output. The
// decision port is optional; unattended callers always get an explicit result.
// Cause stays internal to package engine, which projects it into a closed
// engine.Failure before invoking caller callbacks.
type Pause struct {
	Operation    receivecontract.OperationID
	Recovery     RecoveryOutcome
	Actions      []RecoveryAction
	ItemFailures ItemFailures
	Transfer     transfer.JobResult
	Cause        error
}

func (pause Pause) Allows(action RecoveryAction) bool {
	return slices.Contains(pause.Actions, action)
}

func Run(ctx context.Context, request Request, deps Dependencies) task.Completion[Result] {
	return runOperation(ctx, request, deps, runAttempt)
}

type attemptRunner func(context.Context, preparedRequest, Dependencies, *getOutputPreparation) task.Completion[Result]

func runOperation(ctx context.Context, request Request, deps Dependencies, attempt attemptRunner) (completed task.Completion[Result]) {
	deps = deps.normalized()
	deps.Control.Diagnostics = request.Diagnostics
	if deps.Tracker != nil {
		deps.Tracker.BindNotify(deps.Control.StateChanged)
		defer func() {
			deps.Tracker.Finish(completed.Value)
		}()
	}
	startedAt := deps.Clock.Now()
	input, err := prepareRequest(request)
	if err != nil {
		deps.Control.Diagnostics.Emit(diagnostics.New("receive.request_rejected", diagnostics.Fields{
			"selection_path_count": diagnostics.Uint(uint64(len(request.Only))), "cause": diagnostics.Text(err.Error()),
		}).Correlate(diagnostics.Fields{"receive_operation_id": diagnostics.Identity(request.OperationID.Bytes())}))
		completed = settlePreparationFailure(stepInvalidRequest, Failure{Code: FailureInvalidInput, Cause: err}, ctx.Err(), nil)
		completed.Value.Destination = request.Destination
		completed.Value.Connectivity.Final = true
		completed.Value.Elapsed = max(deps.Clock.Now().Sub(startedAt), 0)
		return completed
	}
	var retained getOutputPreparation
	defer func() {
		if retained.authority == nil {
			return
		}
		if err := retained.authority.Close(); err != nil {
			requireOutputInspection(&completed, err)
		}
	}()
	for attemptNumber := uint64(1); ; attemptNumber++ {
		completed = attempt(ctx, input, deps, &retained)
		if cleanCompletedAttempt(completed) ||
			retained.operation == nil || !retained.operation.Valid() {
			return
		}
		control := settleRetainedOutput(&completed, &retained, deps.Control)
		recovery := completed.Value.Recovery
		actions := pauseActions(recovery, control != nil)
		deps.Control.Diagnostics.Emit(diagnostics.New("receive.output_recovery_evaluated", diagnostics.Fields{
			"operation":           diagnostics.Identity(completed.Value.Operation.Bytes()),
			"attempt":             diagnostics.Uint(attemptNumber),
			"outcome":             diagnostics.Text(completed.Outcome.String()),
			"failure_class":       diagnostics.Text(completed.FailureClass.String()),
			"reason":              diagnostics.Text(recovery.Reason.String()),
			"retention":           diagnostics.Text(recovery.Retention.String()),
			"share_stop":          diagnostics.Text(recovery.ShareStop.String()),
			"source_drift":        diagnostics.Text(recovery.SourceDrift.String()),
			"inspection_required": diagnostics.Bool(recovery.NeedsInspection()),
			"cleanup_pending":     diagnostics.Bool(recovery.CleanupPending()),
			"needs_new_link":      diagnostics.Bool(recovery.NeedsNewLink()),
			"output_idle":         diagnostics.Bool(control != nil),
			"retry_allowed":       diagnostics.Bool(slices.Contains(actions, RecoveryRetry)),
		}))
		if ctx.Err() != nil || request.OnPause == nil || len(actions) == 0 {
			return
		}
		paused := Pause{
			Operation:    completed.Value.Operation,
			Recovery:     recovery,
			Actions:      actions,
			ItemFailures: completed.Value.ItemFailures,
			Transfer:     completed.Value.Transfer,
			Cause:        completed.Err,
		}
		action, err := request.OnPause(ctx, paused)
		if ctx.Err() != nil {
			return
		}
		if err != nil || !paused.Allows(action) {
			completed.Err = errors.Join(completed.Err, err, ErrInvalidResult)
			return
		}
		deps.Control.Diagnostics.Emit(diagnostics.New("receive.output_recovery_decision", diagnostics.Fields{
			"operation": diagnostics.Identity(paused.Operation.Bytes()), "action": diagnostics.Text(action.String()),
			"reason": diagnostics.Text(recovery.Reason.String()), "retention": diagnostics.Text(recovery.Retention.String()),
			"verified_bytes": diagnostics.Uint(paused.Transfer.Progress.VerifiedBytes),
		}))
		switch action {
		case RecoveryExit:
			return
		case RecoveryRetry:
			continue
		case RecoveryDiscard:
			_ = discardRetainedOperation(&completed, control, ctx, RetentionDiscarded)
			return
		}
	}
}

// cleanCompletedAttempt reports an attempt whose transfer finished cleanly with
// no local failure or inspection requirement, leaving no retained recovery state
// to evaluate or log.
func cleanCompletedAttempt(completed task.Completion[Result]) bool {
	if completed.Outcome == task.OutcomeSuccess {
		return true
	}
	return completed.Outcome == task.OutcomePartial &&
		completed.Value.Recovery.Reason == RecoverySourceOmitted &&
		!completed.Value.Recovery.NeedsInspection()
}

func settleRetainedOutput(completed *task.Completion[Result], retained *getOutputPreparation, taskControl task.Control) output.OperationControl {
	result := &completed.Value
	result.Operation = retained.operation.Intent.OperationID()
	if result.ShareInstance.IsZero() {
		result.ShareInstance = retained.operation.Intent.ShareInstance()
	}
	control := retained.operation.Control
	if control == nil {
		if !completedDirectTreeResult(result.Transfer) && result.Recovery.Retention == RetentionNone {
			result.Recovery = result.Recovery.WithRetention(RetentionCheckpoints)
		}
		return nil
	}
	// Derive on-disk retention directly from the operation's retirement state
	// instead of defaulting to checkpoints and patching it back later. Settle()
	// already owns post-completion outcome, failure-class, share-stop, and
	// recovery-reason projection.
	switch control.Retirement() {
	case output.OperationCleanupPending:
		result.Recovery = result.Recovery.WithRetention(RetentionCleanupPending)
		return nil
	case output.OperationRetired:
		result.Recovery = result.Recovery.WithRetention(RetentionNone)
		return nil
	}
	if completedDirectTreeResult(result.Transfer) {
		// DirectTreeSettlementSuccess proves FinalizeTree(Success) already
		// retired the scratch directory even when a test double leaves Retirement unset.
		result.Recovery = result.Recovery.WithRetention(RetentionNone)
		return nil
	}
	result.Recovery = result.Recovery.WithRetention(RetentionCheckpoints)
	if !control.Idle() {
		// A retained operation that did not return to idle after transfer
		// settlement indicates an abnormal output lifecycle that also blocks
		// automatic retirement; require inspection unconditionally without
		// erasing Reason, ShareStop, or SourceDrift.
		result.Recovery = result.Recovery.WithInspectionRequired()
		return nil
	}
	finishedMissingSelection := result.Recovery.Reason == RecoverySelectionMissing &&
		result.Transfer.OnlyMissingSelectionTargets()
	uncontinuable := result.Recovery.NeedsNewLink() || finishedMissingSelection
	if !uncontinuable || result.Recovery.NeedsInspection() {
		return control
	}
	// Terminal uncontinuable outcomes (confirmed share stop, pure
	// source-changed exhaustion, or a finished selection whose only gap is
	// a proven missing target) hold zero retryable progress. Retire their
	// private scratch container immediately so top-level destination names
	// and staged scratch state are freed while preserving any
	// already-published files.
	ctx, cancel := taskControl.CleanupContext()
	defer cancel()
	retiredRetention := RetentionNone
	if result.Recovery.NeedsNewLink() {
		// Link-exhausted outcomes discard unfinished staged output or
		// checkpoints, whereas a finished selection with only missing targets
		// retires an empty control directory (matching OutcomeSuccess).
		retiredRetention = RetentionDiscarded
	}
	err := discardRetainedOperation(completed, control, ctx, retiredRetention)
	taskControl.Diagnostics.Emit(diagnostics.New("receive.uncontinuable_output_retired", diagnostics.Fields{
		"operation":           diagnostics.Identity(result.Operation.Bytes()),
		"reason":              diagnostics.Text(result.Recovery.Reason.String()),
		"retention":           diagnostics.Text(result.Recovery.Retention.String()),
		"share_stop":          diagnostics.Text(result.Recovery.ShareStop.String()),
		"source_drift":        diagnostics.Text(result.Recovery.SourceDrift.String()),
		"inspection_required": diagnostics.Bool(result.Recovery.NeedsInspection()),
		"cleanup_pending":     diagnostics.Bool(result.Recovery.CleanupPending()),
		"failed":              diagnostics.Bool(err != nil),
	}))
	return nil
}

func discardRetainedOperation(
	completed *task.Completion[Result],
	control output.OperationControl,
	ctx context.Context,
	retiredRetention ProgressRetention,
) error {
	err := control.Discard(ctx)
	switch control.Retirement() {
	case output.OperationRetired:
		completed.Value.Recovery = completed.Value.Recovery.WithRetention(retiredRetention)
	case output.OperationCleanupPending:
		completed.Value.Recovery = completed.Value.Recovery.WithRetention(RetentionCleanupPending)
	default:
		if err == nil {
			completed.Value.Recovery = completed.Value.Recovery.WithRetention(retiredRetention)
		}
	}
	if err != nil {
		requireOutputInspection(completed, err)
	}
	return err
}

// isPureCancellationOrEmptyFailure reports whether a settled completion carries
// no primary business failure (already empty, zero Failure, or voluntary caller
// cancellation) so a trailing discard or authority-close failure settles
// identically to an inline teardown CleanupError.
func isPureCancellationOrEmptyFailure(completed task.Completion[Result]) bool {
	if completed.Err == nil {
		return true
	}
	if completed.FailureClass == task.FailureUsage || completed.FailureClass == task.FailureSourceDrift {
		return false
	}
	primary, ok := errors.AsType[Failure](completed.Err)
	if !ok {
		return errors.Is(completed.Err, context.Canceled) && !isLocalOutputCause(completed.Err)
	}
	if primary.Interruption == transfer.TransferInterruptionCanceled {
		return true
	}
	if primary.hasTypedReason() {
		return false
	}
	if primary.Cause == nil {
		return true
	}
	return errors.Is(primary.Cause, context.Canceled) && !isLocalOutputCause(primary.Cause)
}

func requireOutputInspection(completed *task.Completion[Result], err error) {
	if completed.Outcome == task.OutcomeSuccess && completed.Value.Recovery.Reason == 0 {
		completed.Value.Recovery = completed.Value.Recovery.WithReason(RecoveryTransferCompleted)
	}
	if isPureCancellationOrEmptyFailure(*completed) {
		completed.Err = nil
		completed.FailureClass = task.FailureLocal
	}
	completed.CleanupError = errors.Join(completed.CleanupError, err)
	completed.CleanupClass = task.FailureLocal
	completed.Outcome = task.OutcomeFailed
	completed.Value.Recovery = completed.Value.Recovery.WithInspectionRequired()
}

func pauseActions(recovery RecoveryOutcome, idle bool) []RecoveryAction {
	switch {
	case !idle || recovery.NeedsInspection():
		return nil
	case recovery.Retryable():
		return []RecoveryAction{RecoveryRetry, RecoveryDiscard, RecoveryExit}
	default:
		return nil
	}
}

func isOutputAttentionFailure(failure Failure) bool {
	return failure.Code == FailureOutputNeedsAttention
}

func isContractFailure(failure Failure) bool {
	switch failure.Code {
	case FailureOutputContract, FailurePeerConfiguration:
		return true
	}
	return isContractFault(failure.Fault)
}

func isContractFault(fault transferfault.Fault) bool {
	if code, ok := fault.OutputCode(); ok && code == transferfault.OutputContract {
		return true
	}
	if code, ok := fault.SessionCode(); ok && code == transferfault.SessionDependencyContract {
		return true
	}
	return false
}

func failureRequiresInspection(failure Failure, cleanupErr error) bool {
	return cleanupErr != nil || isOutputAttentionFailure(failure) || isContractFailure(failure)
}

func postCompletionRetirementRecovery(
	result transfer.JobResult,
	retirement output.OperationRetirement,
) RecoveryOutcome {
	rec := RecoveryOutcome{
		Reason: completedRecoveryReason(result),
	}
	switch retirement {
	case output.OperationCleanupPending:
		rec = rec.WithRetention(RetentionCleanupPending)
	case output.OperationRetired:
		rec = rec.WithInspectionRequired()
	}
	return rec
}

func completedRecoveryReason(result transfer.JobResult) RecoveryReason {
	if result.Progress.SourceOmittedEntries != 0 {
		return RecoverySourceOmitted
	}
	return RecoveryTransferCompleted
}

func recoveryReason(class task.FailureClass, failure Failure, result transfer.JobResult) RecoveryReason {
	if completedDirectTreeResult(result) {
		return completedRecoveryReason(result)
	}
	// Missing selections require a new request even when a simultaneous source
	// fault or cleanup error took precedence in the terminal error.
	if result.ProvesMissingSelection() || failure.Local == LocalSelectionMissing {
		return RecoverySelectionMissing
	}
	if failure.Local == LocalSourceOmitted {
		return RecoverySourceOmitted
	}
	if class == task.FailureUsage || failure.Code == FailureInvalidInput || failure.Code == FailureCapabilityInvalid {
		return RecoveryInvalidRequest
	}
	if isOutputAttentionFailure(failure) {
		return RecoveryOutputAttention
	}
	if isContractFailure(failure) {
		return RecoveryContractFailure
	}
	if result.Outcome == transfer.DirectTreeOutcomeSuccess {
		// DirectTreeOutcomeSuccess reached here only after completedDirectTreeResult
		// rejected its publication or accounting proof, which is an internal
		// settlement contract violation rather than a retryable transfer failure.
		return RecoveryContractFailure
	}
	outcomes := result.Progress.FileOutcomes
	switch {
	case outcomes.RevisionConflictFiles != 0:
		return RecoveryCheckpointRevisionConflict
	case outcomes.OwnedObjectUnknownFiles != 0 || outcomes.ItemBlockedFiles != 0:
		return RecoveryOwnershipUnknown
	case outcomes.CollisionFiles != 0:
		return RecoveryCollision
	default:
		return RecoveryTransferFailure
	}
}
