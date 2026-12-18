package receive

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/windshare/windshare/core/catalog"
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
	// Unverified private data still needs review, but it does not invalidate
	// published output or require a failed transfer exit status.
	RetentionCleanupReview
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
	case RetentionCleanupReview:
		return "cleanup_review"
	case RetentionDiscarded:
		return "discarded"
	default:
		return ""
	}
}

// HasRetainedOutput reports whether this operation still owns an unretired
// scratch directory on disk (either resumable checkpoints or pending cleanup).
func (retention ProgressRetention) HasRetainedOutput() bool {
	return retention == RetentionCheckpoints || retention == RetentionCleanupPending || retention == RetentionCleanupReview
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
	// CleanupScopeRuntime indicates only non-disk-residual teardown failed
	// (for example plaintext buffer settlement, local socket close, or
	// handle close after retirement).
	// On-disk output and checkpoints remain clean and unblocked.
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
//     cleanup/inspection failures so trailing cleanup re-settlement never erases them.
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
	return outcome.Retention == RetentionCleanupPending || outcome.Retention == RetentionCleanupReview
}

func (outcome RecoveryOutcome) intrinsicInspection() bool {
	return outcome.Retention == RetentionCleanupPending ||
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
	RelayRetryAfter time.Duration
	Operation       receivecontract.OperationID
	Recovery        RecoveryOutcome
	Actions         []RecoveryAction
	ItemFailures    ItemFailures
	Transfer        transfer.JobResult
	Cause           error
}

func (pause Pause) Allows(action RecoveryAction) bool {
	return slices.Contains(pause.Actions, action)
}

func Run(ctx context.Context, request Request, deps Dependencies) task.Completion[Result] {
	return runOperation(ctx, request, deps, runAttempt)
}

// operationSettlement tracks operation-scoped teardown and retained-output
// state around the active attemptOutcome so trailing Discard, Authority.Close,
// and cross-retry runtime cleanup errors always flow through the same pure
// settlement functions without post-hoc error-tree rewriting.
type operationSettlement struct {
	attempt                attemptOutcome
	priorRuntimeCleanup    error
	trailingRuntimeCleanup error
	trailingOutputCleanup  error
	removedCheckpoints     uint64
	operation              receivecontract.OperationID
	shareInstance          catalog.ShareInstance
	linkScope              receivecontract.RecoveryScope
	originalScope          receivecontract.RecoveryScope
	hasRetention           bool
	retention              ProgressRetention
	outputNonIdle          bool
	pauseErr               error
}

func (s *operationSettlement) beginAttempt(outcome attemptOutcome, scope receivecontract.RecoveryScope, input *preparedRequest, deps *Dependencies) task.Completion[Result] {
	s.attempt = outcome
	s.trailingRuntimeCleanup = nil
	s.trailingOutputCleanup = nil
	s.removedCheckpoints = 0
	s.operation = receivecontract.OperationID{}
	s.shareInstance = catalog.ShareInstance{}
	s.linkScope = scope
	s.originalScope = receivecontract.RecoveryScope{}
	s.hasRetention = false
	s.retention = RetentionNone
	s.outputNonIdle = false
	s.pauseErr = nil
	completed := s.settle()
	if completed.Value.Recovery.ShareStop == ShareStopRelays && !scope.IsZero() {
		// Later close failures re-run settlement. Use the same proof even if
		// the directory changes while the destination is being released.
		s.linkScope = input.relayStopScope(deps, scope)
		completed.Value.LinkScope = s.linkScope
	}
	return completed
}

func (s *operationSettlement) recordRetry() {
	s.priorRuntimeCleanup = joinOptionalError(s.priorRuntimeCleanup, s.attempt.runtimeCleanupError())
}

func (s *operationSettlement) recordOutputCleanup(err error) {
	s.trailingOutputCleanup = joinOptionalError(s.trailingOutputCleanup, err)
}

func (s *operationSettlement) recordRuntimeCleanup(err error) {
	s.trailingRuntimeCleanup = joinOptionalError(s.trailingRuntimeCleanup, err)
}

func (s *operationSettlement) setRetention(retention ProgressRetention) {
	s.hasRetention = true
	s.retention = retention
}

func (s *operationSettlement) settle() task.Completion[Result] {
	completed := s.attempt.settle(settlementExtraCleanup{
		output:          s.trailingOutputCleanup,
		priorRuntime:    s.priorRuntimeCleanup,
		trailingRuntime: s.trailingRuntimeCleanup,
	})
	if !s.operation.IsZero() {
		completed.Value.Operation = s.operation
		completed.Value.OriginalScope = s.originalScope
	}
	if completed.Value.Recovery.ShareStopped() {
		completed.Value.LinkScope = s.linkScope
		completed.Value.StoppedCheckpointsRemoved = s.removedCheckpoints
		if s.retention == RetentionDiscarded {
			completed.Value.StoppedCheckpointsRemoved++
		}
	}
	if completed.Value.ShareInstance.IsZero() && !s.shareInstance.IsZero() {
		completed.Value.ShareInstance = s.shareInstance
	}
	if s.hasRetention {
		completed.Value.Recovery.Retention = s.retention
	}
	if s.outputNonIdle {
		completed.Value.Recovery = completed.Value.Recovery.WithInspectionRequired()
	}
	if s.pauseErr != nil {
		completed.Err = errors.Join(completed.Err, s.pauseErr)
	}
	return completed
}

type attemptRunner func(context.Context, preparedRequest, Dependencies, *getOutputPreparation) attemptOutcome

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
	var (
		retained getOutputPreparation
		state    operationSettlement
	)
	defer func() {
		if retained.authority == nil {
			return
		}
		if input.session == nil && completed.Value.Recovery.ShareStopped() && !retained.scope.IsZero() &&
			completed.Value.Recovery.Reason != RecoveryContractFailure {
			state.discardStoppedCheckpoints(retained.authority, completed.Value.StopEvidence(), deps.Control)
			completed = state.settle()
		}
		if err := retained.authority.Close(); err != nil {
			if isRetiredWithoutInspection(completed, retained) {
				// The scratch control directory is already retired from disk
				// with no inspection requirement; only closing the root handle
				// failed.
				state.recordRuntimeCleanup(err)
			} else {
				state.recordOutputCleanup(err)
			}
			completed = state.settle()
		}
	}()
	for attemptNumber := uint64(1); ; attemptNumber++ {
		outcome := attempt(ctx, input, deps, &retained)
		completed = state.beginAttempt(outcome, retained.scope, &input, &deps)
		if cleanCompletedAttempt(completed) || retained.operation == nil || !retained.operation.Valid() {
			return
		}
		control := settleRetainedOutput(&completed, &state, &retained, deps.Control)
		recovery := completed.Value.Recovery
		actions := pauseActions(recovery, control != nil)
		deps.Control.Diagnostics.Emit(diagnostics.New("receive.output_recovery_evaluated", diagnostics.Fields{
			"operation":           diagnostics.Identity(completed.Value.Operation.Bytes()),
			"share_instance_id":   diagnostics.Identity(state.shareInstance.Bytes()),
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
			RelayRetryAfter: state.attempt.cooldowns.RetryAfter(),
			Operation:       completed.Value.Operation,
			Recovery:        recovery,
			Actions:         actions,
			ItemFailures:    completed.Value.ItemFailures,
			Transfer:        completed.Value.Transfer,
			Cause:           completed.Err,
		}
		action, err := request.OnPause(ctx, paused)
		if ctx.Err() != nil {
			return
		}
		if err != nil || !paused.Allows(action) {
			state.pauseErr = errors.Join(err, ErrInvalidResult)
			completed = state.settle()
			return
		}
		deps.Control.Diagnostics.Emit(diagnostics.New("receive.output_recovery_decision", diagnostics.Fields{
			"operation": diagnostics.Identity(paused.Operation.Bytes()), "action": diagnostics.Text(action.String()),
			"relay_retry_after_ms": diagnostics.Millis(state.attempt.cooldowns.RetryAfter()),
			"share_instance_id":    diagnostics.Identity(state.shareInstance.Bytes()),
			"reason":               diagnostics.Text(recovery.Reason.String()), "retention": diagnostics.Text(recovery.Retention.String()),
			"verified_bytes": diagnostics.Uint(paused.Transfer.Progress.VerifiedBytes),
		}))
		switch action {
		case RecoveryExit:
			return
		case RecoveryRetry:
			state.recordRetry()
			deps.Recovery.Cooldowns = state.attempt.cooldowns
			continue
		case RecoveryDiscard:
			_ = discardRetainedOperation(&completed, &state, control, ctx)
			return
		}
	}
}

// cleanCompletedAttempt reports an attempt whose transfer finished with no
// retained recovery state or inspection requirement (including completed
// transfers carrying only non-output runtime/post-retirement cleanup errors).
func cleanCompletedAttempt(completed task.Completion[Result]) bool {
	if completed.Value.Recovery.NeedsInspection() || completed.Value.Recovery.Retention != RetentionNone {
		return false
	}
	if completed.Outcome == task.OutcomeSuccess {
		return true
	}
	return completed.Outcome == task.OutcomePartial &&
		completed.Value.Recovery.Reason == RecoverySourceOmitted
}

// isRetiredWithoutInspection reports whether task ownership has ended
// without any remaining inspection requirement,
// so a trailing Authority.Close failure reflects only root-handle release
// rather than retained on-disk output state.
func isRetiredWithoutInspection(completed task.Completion[Result], retained getOutputPreparation) bool {
	recovery := completed.Value.Recovery
	if recovery.NeedsInspection() || recovery.Retention.HasRetainedOutput() {
		return false
	}
	if completed.Value.StoppedCheckpointsRemoved > 0 && completed.Value.Operation.IsZero() {
		// Pre-join cleanup has already released every per-task lease.
		return true
	}
	return retained.operation != nil &&
		retained.operation.Control != nil &&
		retained.operation.Control.Retirement() == output.OperationRetired
}

func settleRetainedOutput(
	completed *task.Completion[Result],
	state *operationSettlement,
	retained *getOutputPreparation,
	taskControl task.Control,
) output.OperationControl {
	state.operation = retained.operation.Intent.OperationID()
	state.shareInstance = retained.operation.Intent.ShareInstance()
	state.originalScope = retained.operation.RecoveryScope
	traceSkipped := func(reason string) {
		if completed.Value.Recovery.ShareStopped() {
			assessment := completed.Value.StopEvidence().Assess(state.shareInstance, state.originalScope)
			assessment.traceDecision(taskControl, state.operation, state.shareInstance, "retain", reason)
		}
	}
	control := retained.operation.Control
	if control == nil {
		if !completedDirectTreeResult(completed.Value.Transfer) && completed.Value.Recovery.Retention == RetentionNone {
			state.setRetention(RetentionCheckpoints)
		}
		*completed = state.settle()
		if completed.Value.Recovery.Retention.HasRetainedOutput() {
			traceSkipped("control_unavailable")
		}
		return nil
	}
	// Derive on-disk retention directly from the operation's retirement state
	// instead of defaulting to checkpoints and patching it back later. Settle()
	// already owns post-completion outcome, failure-class, share-stop, and
	// recovery-reason projection.
	if retirement := control.Retirement(); retirement != output.OperationRetained {
		state.setRetention(cleanupRetention(retirement))
		*completed = state.settle()
		if completed.Value.Recovery.CleanupPending() {
			traceSkipped("cleanup_pending")
		}
		return nil
	}
	if completedDirectTreeResult(completed.Value.Transfer) {
		// DirectTreeSettlementSuccess proves FinalizeTree(Success) already
		// retired the scratch directory even when a test double leaves Retirement unset.
		state.setRetention(RetentionNone)
		*completed = state.settle()
		return nil
	}
	state.setRetention(RetentionCheckpoints)
	if !control.Idle() {
		// A retained operation that did not return to idle after transfer
		// settlement indicates an abnormal output lifecycle that also blocks
		// automatic retirement; require inspection unconditionally without
		// erasing Reason, ShareStop, or SourceDrift.
		state.outputNonIdle = true
		*completed = state.settle()
		traceSkipped("output_busy")
		return nil
	}
	*completed = state.settle()
	result := &completed.Value
	finishedMissingSelection := result.Recovery.Reason == RecoverySelectionMissing &&
		result.Transfer.OnlyMissingSelectionTargets()
	uncontinuable := result.Recovery.NeedsNewLink() || finishedMissingSelection
	if result.Recovery.ShareStopped() {
		assessment := result.StopEvidence().Assess(state.shareInstance, state.originalScope)
		if !assessment.Covered() {
			// A valid resume through fewer routes cannot authorize deletion.
			assessment.traceDecision(taskControl, state.operation, state.shareInstance, "retain", assessment.Reason())
			return nil
		}
		if result.Recovery.NeedsInspection() {
			assessment.traceDecision(taskControl, state.operation, state.shareInstance, "retain", "inspection_required")
			return control
		}
		assessment.traceDecision(taskControl, state.operation, state.shareInstance, "retire", assessment.Reason())
	} else if !uncontinuable || result.Recovery.NeedsInspection() {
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
	var err error
	if result.Recovery.NeedsNewLink() {
		// Link-exhausted outcomes discard unfinished staged output, checkpoints,
		// and an empty result folder when nothing was delivered.
		err = discardRetainedOperation(completed, state, control, ctx)
	} else {
		// A finished selection whose only gap is missing --only targets retires
		// its empty control directory without touching delivered empty folders.
		err = retireRetainedOperation(completed, state, control, ctx)
	}
	result = &completed.Value
	taskControl.Diagnostics.Emit(diagnostics.New("receive.uncontinuable_output_retired", diagnostics.Fields{
		"operation":           diagnostics.Identity(result.Operation.Bytes()),
		"share_instance_id":   diagnostics.Identity(state.shareInstance.Bytes()),
		"reason":              diagnostics.Text(result.Recovery.Reason.String()),
		"retention":           diagnostics.Text(result.Recovery.Retention.String()),
		"cleanup_scope":       diagnostics.Text(result.CleanupScope.String()),
		"share_stop":          diagnostics.Text(result.Recovery.ShareStop.String()),
		"source_drift":        diagnostics.Text(result.Recovery.SourceDrift.String()),
		"inspection_required": diagnostics.Bool(result.Recovery.NeedsInspection()),
		"cleanup_pending":     diagnostics.Bool(result.Recovery.CleanupPending()),
		"cleanup_result":      diagnostics.Text(retirementResult(result.Recovery.Retention)),
		"failed":              diagnostics.Bool(err != nil),
	}))
	return nil
}

// Retention reflects the on-disk outcome even when releasing a handle failed.
func retirementResult(retention ProgressRetention) string {
	switch retention {
	case RetentionNone, RetentionDiscarded:
		return "removed"
	case RetentionCleanupPending, RetentionCleanupReview:
		return "pending"
	default:
		return "failed"
	}
}

func discardRetainedOperation(
	completed *task.Completion[Result],
	state *operationSettlement,
	control output.OperationControl,
	ctx context.Context,
) error {
	return settleOperationRetirement(completed, state, control, control.Discard(ctx), RetentionDiscarded)
}

func retireRetainedOperation(
	completed *task.Completion[Result],
	state *operationSettlement,
	control output.OperationControl,
	ctx context.Context,
) error {
	return settleOperationRetirement(completed, state, control, control.Retire(ctx), RetentionNone)
}

func settleOperationRetirement(
	completed *task.Completion[Result],
	state *operationSettlement,
	control output.OperationControl,
	err error,
	retiredRetention ProgressRetention,
) error {
	retirement := control.Retirement()
	if pending := cleanupRetention(retirement); pending != RetentionNone {
		state.setRetention(pending)
	} else if retirement == output.OperationRetired || err == nil {
		state.setRetention(retiredRetention)
	}
	if err != nil {
		if retirement == output.OperationRetired {
			// No owned scratch resources need another cleanup attempt. Only
			// trailing handle release failed, matching FinalizeTree(Success).
			state.recordRuntimeCleanup(err)
		} else {
			state.recordOutputCleanup(err)
		}
	}
	*completed = state.settle()
	return err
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

func cleanupRetention(retirement output.OperationRetirement) ProgressRetention {
	switch retirement {
	case output.OperationCleanupPending:
		return RetentionCleanupPending
	case output.OperationCleanupReview:
		return RetentionCleanupReview
	default:
		return RetentionNone
	}
}

func postCompletionRetirementRecovery(
	result transfer.JobResult,
	retirement output.OperationRetirement,
	hasOutputCleanupErr bool,
) RecoveryOutcome {
	rec := RecoveryOutcome{
		Reason:    completedRecoveryReason(result),
		Retention: cleanupRetention(retirement),
	}
	if hasOutputCleanupErr {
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
