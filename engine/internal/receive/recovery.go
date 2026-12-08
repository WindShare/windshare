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

// CleanupScope identifies which teardown boundary failed when Completion.CleanupError
// is non-nil so callers distinguish on-disk destination/checkpoint cleanup
// failures from non-output local runtime/connectivity teardown failures.
type CleanupScope uint8

const (
	CleanupScopeNone CleanupScope = iota
	// CleanupScopeOutput indicates local destination or checkpoint teardown
	// failed, leaving on-disk state requiring inspection. When both output and
	// runtime teardown fail, output scope takes precedence.
	CleanupScopeOutput
	// CleanupScopeRuntime indicates only non-output local runtime or connectivity
	// teardown failed (for example plaintext buffer settlement or local socket
	// close). On-disk checkpoints remain intact and retryable.
	CleanupScopeRuntime
)

func (scope CleanupScope) String() string {
	switch scope {
	case CleanupScopeNone:
		return "none"
	case CleanupScopeOutput:
		return "output"
	case CleanupScopeRuntime:
		return "runtime"
	default:
		return ""
	}
}

type cleanupErrors struct {
	output  error
	runtime error
}

func (c cleanupErrors) combined() error {
	switch {
	case c.output == nil:
		return c.runtime
	case c.runtime == nil:
		return c.output
	default:
		// Order output before runtime so DescribeFailure prioritizes actionable
		// destination/checkpoint diagnostics when both boundaries fail together.
		return errors.Join(c.output, c.runtime)
	}
}

func (c cleanupErrors) scope() CleanupScope {
	switch {
	case c.output != nil:
		return CleanupScopeOutput
	case c.runtime != nil:
		return CleanupScopeRuntime
	default:
		return CleanupScopeNone
	}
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
//     records an orthogonal local cleanup, handle-close, or non-idle output
//     failure losslessly so subsequent Retention or Reason transitions never
//     erase it.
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

// WithInspectionRequired returns a copy that records an orthogonal local
// inspection requirement (for example, after a cleanup, handle-close, or
// non-idle output failure). The bit is stored losslessly even on intrinsic
// inspection states so later Retention or Reason changes cannot erase it.
func (outcome RecoveryOutcome) WithInspectionRequired() RecoveryOutcome {
	outcome.inspectionRequired = true
	return outcome
}

// Equal reports whether two RecoveryOutcome values expose the same observable
// recovery state across Retention, Reason, ShareStop, SourceDrift, and
// NeedsInspection.
func (outcome RecoveryOutcome) Equal(other RecoveryOutcome) bool {
	return outcome.Retention == other.Retention &&
		outcome.Reason == other.Reason &&
		outcome.ShareStop == other.ShareStop &&
		outcome.SourceDrift == other.SourceDrift &&
		outcome.NeedsInspection() == other.NeedsInspection()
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
		completed = settlePreparationFailure(stepInvalidRequest, Failure{Code: FailureInvalidInput, Cause: err}, ctx.Err(), cleanupErrors{})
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
			requireOutputInspection(&completed, err, ctx.Err())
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
			"cleanup_scope":       diagnostics.Text(completed.Value.CleanupScope.String()),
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
			result.Recovery.Retention = RetentionCheckpoints
		}
		return nil
	}
	// Derive on-disk retention directly from the operation's retirement state
	// instead of defaulting to checkpoints and patching it back later. Settle()
	// already owns post-completion outcome, failure-class, share-stop, and
	// recovery-reason projection.
	switch control.Retirement() {
	case output.OperationCleanupPending:
		result.Recovery.Retention = RetentionCleanupPending
		return nil
	case output.OperationRetired:
		result.Recovery.Retention = RetentionNone
		return nil
	}
	if completedDirectTreeResult(result.Transfer) {
		// DirectTreeSettlementSuccess proves FinalizeTree(Success) already
		// retired the scratch directory even when a test double leaves Retirement unset.
		result.Recovery.Retention = RetentionNone
		return nil
	}
	result.Recovery.Retention = RetentionCheckpoints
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
		completed.Value.Recovery.Retention = retiredRetention
	case output.OperationCleanupPending:
		completed.Value.Recovery.Retention = RetentionCleanupPending
	default:
		if err == nil {
			completed.Value.Recovery.Retention = retiredRetention
		}
	}
	if err != nil {
		requireOutputInspection(completed, err, nil)
	}
	return err
}

// requireOutputInspection overlays a trailing discard or authority-close
// failure onto an already-settled completion while keeping primary business
// errors orthogonal from CleanupError identically to inline settlement.
func requireOutputInspection(completed *task.Completion[Result], err, callerContextErr error) {
	if completed.Outcome == task.OutcomeSuccess && completed.Value.Recovery.Reason == 0 {
		completed.Value.Recovery.Reason = RecoveryTransferCompleted
	}
	reconcilePrimaryFailureForCleanup(completed, callerContextErr)
	if completed.Value.CleanupScope == CleanupScopeRuntime {
		// Output teardown outranks an earlier runtime teardown error for failure
		// description because disk integrity governs user remediation.
		completed.CleanupError = errors.Join(err, completed.CleanupError)
	} else {
		completed.CleanupError = errors.Join(completed.CleanupError, err)
	}
	completed.CleanupClass = task.FailureLocal
	completed.Outcome = task.OutcomeFailed
	completed.Value.CleanupScope = CleanupScopeOutput
	completed.Value.Recovery = completed.Value.Recovery.WithInspectionRequired()
}

// reconcilePrimaryFailureForCleanup applies the same cancellation-vs-business
// precedence as inline Settle/settlePreparationFailure: voluntary caller
// cancellation or an empty failure promotes any concrete transfer item failure
// (or remaining non-canceled transfer cause for untyped failures) before
// yielding Err to nil so CleanupError carries the sole failure.
func reconcilePrimaryFailureForCleanup(completed *task.Completion[Result], callerContextErr error) {
	if completed.Err == nil {
		completed.FailureClass = task.FailureLocal
		return
	}
	if completed.FailureClass == task.FailureUsage || completed.FailureClass == task.FailureSourceDrift {
		return
	}
	primary, hasTyped := errors.AsType[Failure](completed.Err)
	switch {
	case !hasTyped:
		if !isVoluntaryCallerCancellation(completed.Err, callerContextErr) {
			return
		}
	case primary.Interruption == transfer.TransferInterruptionCanceled:
		if promoted, ok := resolveCanceledTransferPrimary(completed.Value.Transfer); ok {
			replacePrimaryFailure(completed, promoted)
			return
		}
		completed.Err = nil
		completed.FailureClass = task.FailureLocal
		return
	default:
		if !isYieldableUntypedFailure(primary, callerContextErr) {
			return
		}
	}
	if promoted, ok := resolveCanceledTransferPrimary(completed.Value.Transfer); ok {
		replacePrimaryFailure(completed, promoted)
		return
	}
	r := completed.Value.Transfer
	if promoted, ok := firstNonCanceledCauseFailure(
		callerContextErr,
		r.TerminationCause, r.SettlementFailure, r.SelectionResolutionFailure, r.SourceDriftFailure,
	); ok {
		replacePrimaryFailure(completed, promoted)
		return
	}
	completed.Err = nil
	completed.FailureClass = task.FailureLocal
}

func replacePrimaryFailure(completed *task.Completion[Result], replacement Failure) {
	if diag := stripPrimaryFailure(completed.Err); diag != nil {
		completed.Err = errors.Join(replacement, diag)
	} else {
		completed.Err = replacement
	}
	completed.FailureClass = task.FailureLocal
}

// stripPrimaryFailure extracts diagnostic causes attached alongside a settled
// Failure (via errors.Join) without retaining the superseded Failure itself.
func stripPrimaryFailure(err error) error {
	if err == nil {
		return nil
	}
	if _, hasFailure := errors.AsType[Failure](err); !hasFailure {
		return err
	}
	if _, isSelf := err.(interface{ isReceiveFailure() }); isSelf {
		return nil
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}
	var kept []error
	for _, part := range joined.Unwrap() {
		if remaining := stripPrimaryFailure(part); remaining != nil {
			kept = append(kept, remaining)
		}
	}
	return errors.Join(kept...)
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

func requiresOrthogonalInspection(outcome RecoveryOutcome, failure Failure, outputCleanupErr error) bool {
	if outputCleanupErr != nil {
		return true
	}
	// Intrinsic inspection reasons already guarantee NeedsInspection(); only
	// set the orthogonal bit without an output cleanup error if a higher-precedence
	// Reason masked an attention or contract failure.
	return !outcome.intrinsicInspection() && (isOutputAttentionFailure(failure) || isContractFailure(failure))
}

func postCompletionRetirementRecovery(
	result transfer.JobResult,
	retirement output.OperationRetirement,
	hasCleanupErr bool,
) RecoveryOutcome {
	rec := RecoveryOutcome{
		Reason: completedRecoveryReason(result),
	}
	switch retirement {
	case output.OperationCleanupPending:
		rec.Retention = RetentionCleanupPending
	case output.OperationRetired:
		rec = rec.WithInspectionRequired()
	}
	if hasCleanupErr {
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
