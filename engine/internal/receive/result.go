package receive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/recovery"
)

var ErrInvalidResult = errors.New("receive result violates its settlement contract")

type LocalFailure uint8

const (
	LocalFailureNone LocalFailure = iota
	LocalSelectionMissing
	LocalRevisionConflict
	LocalCheckpointInvalid
	LocalOwnedObjectUnknown
	LocalDestinationCollision
	LocalSourceOmitted
)

// Failure retains the authoritative reason selected by application precedence.
// Clients translate these domain values to vocabulary without re-deciding it.
// When Fault is a terminal SessionTransport fault caused by failed session
// replacement, ReplacementCause carries that recovery-owned failure so
// transport-neutral transfer faults do not need connectivity vocabulary.
type Failure struct {
	Fault            transferfault.Fault
	Interruption     transfer.TransferInterruption
	Local            LocalFailure
	Code             FailureCode
	Destination      string
	ReplacementCause error
	Cause            error
}

func (failure Failure) isReceiveFailure() {}

func (failure Failure) Error() string {
	switch {
	case failure.Fault.Valid():
		return fmt.Sprintf("receive fault: %v", failure.Fault)
	case failure.Interruption.Valid():
		return fmt.Sprintf("receive interrupted: %v", failure.Interruption)
	case failure.Local != LocalFailureNone:
		return fmt.Sprintf("receive local failure %d", failure.Local)
	case failure.Code != 0:
		return fmt.Sprintf("receive failure code %d", failure.Code)
	case failure.Cause != nil:
		return failure.Cause.Error()
	default:
		return "receive did not complete"
	}
}

func (failure Failure) Unwrap() []error {
	switch {
	case failure.Cause != nil && failure.ReplacementCause != nil:
		return []error{failure.Cause, failure.ReplacementCause}
	case failure.Cause != nil:
		return []error{failure.Cause}
	case failure.ReplacementCause != nil:
		return []error{failure.ReplacementCause}
	default:
		return nil
	}
}

type Result struct {
	OutputAttention recovery.AttentionReason
	Recovery        RecoveryOutcome
	// MissingSelectionPaths is the authoritative consumer-facing list of
	// unmatched --only catalog paths, populated whenever selection absence is
	// proved (construction-time rejection with zero Transfer, or transfer-time
	// complete discovery) and preserved orthogonally if later cleanup fails.
	MissingSelectionPaths []string
	// ItemFailures is the bounded consumer-facing projection of unfinished files
	// and directories computed once at settlement time from transfer evidence
	// and authoritative task verdicts.
	ItemFailures  ItemFailures
	Transfer      transfer.JobResult
	ShareInstance catalog.ShareInstance
	Operation     receivecontract.OperationID
	// BlockingOperation identifies an existing unowned persisted operation at the
	// destination that rejected preparation (already running or needing
	// attention). Unlike Operation, this attempt never claimed or modified it.
	BlockingOperation   receivecontract.OperationID
	Job                 transfer.TransferJobID
	Destination         string
	DestinationAdjusted bool
	NameAdjustments     output.NameAdjustmentSummary
	Elapsed             time.Duration
	Connectivity        downloadmetrics.Snapshot
}
type SettlementInput struct {
	Result                                                                                      transfer.JobResult
	AdmissionError, RuntimeError, ConnectionError, ReplacementError, ContextError, CleanupError error
	Elapsed                                                                                     time.Duration
	Destination                                                                                 string
	DestinationAdjusted                                                                         bool
	NameAdjustments                                                                             output.NameAdjustmentSummary
	Retirement                                                                                  output.OperationRetirement
	ShareInstance                                                                               catalog.ShareInstance
	Operation                                                                                   receivecontract.OperationID
	Job                                                                                         transfer.TransferJobID
	Connectivity                                                                                downloadmetrics.Snapshot
}

type preparationFailureEvidence struct {
	admissionErr   error
	replacementErr error
	peerStop       error
	relayStop      error
	contextErr     error
}

// enrichPreparationFailure merges session-owned replacement, share-stop, and
// p2p-only admission evidence into a preparation failure so standalone and
// attached attempts settle network causes identically without masking local
// output, usage, or caller-cancellation outcomes.
func enrichPreparationFailure(
	step stepOutcome,
	failure Failure,
	evidence preparationFailureEvidence,
) (stepOutcome, Failure) {
	primaryCause := failure.Cause
	failure.Cause = errors.Join(
		failure.Cause,
		evidence.admissionErr,
		evidence.replacementErr,
		evidence.peerStop,
		evidence.relayStop,
	)
	if step == stepInvalidRequest || step == stepSourceDrift || failure.Fault.SourceChanged() ||
		failure.Code != 0 || failure.Local != LocalFailureNone || failure.Destination != "" {
		return step, failure
	}
	if evidence.replacementErr != nil {
		if boundary, ok := errors.AsType[*transferfault.BoundaryError](primaryCause); ok &&
			boundary != nil && IsTerminalSessionTransportFault(boundary.Fault()) {
			failure.Fault = boundary.Fault()
			failure.ReplacementCause = evidence.replacementErr
			return stepNetworkFailure, failure
		}
		// In attached mode, Session teardown cancels attemptCtx when replacement
		// fails. Project ReplacementCause under a terminal SessionTransport fault
		// so engine.DescribeFailure applies classifyReplacementCause's allowlist
		// instead of misreporting caller cancellation.
		if evidence.contextErr == nil && errors.Is(primaryCause, context.Canceled) {
			if sessionTransport, err := transferfault.NewSession(
				transferfault.ScopeSessionTerminal,
				transferfault.SessionTransport,
			); err == nil {
				failure.Fault = sessionTransport
				failure.ReplacementCause = evidence.replacementErr
				return stepNetworkFailure, failure
			}
		}
	}
	if evidence.contextErr == nil &&
		errors.Is(evidence.admissionErr, errReceiverP2PPathUnavailable) &&
		!isLocalOutputCause(primaryCause) {
		step = stepNetworkFailure
		if shareStopSource(failure.Cause, failure.ReplacementCause) == ShareStopUnconfirmed {
			failure.Code = FailurePeerStopped
		}
	}
	return step, failure
}

func isLocalOutputCause(cause error) bool {
	if cause == nil {
		return false
	}
	if _, ok := output.FindDiagnostic(cause); ok {
		return true
	}
	if boundary, ok := errors.AsType[*transferfault.BoundaryError](cause); ok &&
		boundary != nil && isLocalStorageFault(boundary.Fault()) {
		return true
	}
	if _, ok := errors.AsType[*fs.PathError](cause); ok {
		return true
	}
	return false
}

func (failure Failure) hasTypedReason() bool {
	return failure.Fault.Valid() ||
		failure.Interruption.Valid() ||
		failure.Local != LocalFailureNone ||
		failure.Code != 0 ||
		failure.ReplacementCause != nil
}

// isCanceledNonOutputCause reports whether cause represents cancellation
// without an embedded local output or storage failure.
func isCanceledNonOutputCause(cause error) bool {
	return errors.Is(cause, context.Canceled) && !isLocalOutputCause(cause)
}

// isVoluntaryCallerCancellation reports whether an untyped cause reflects
// voluntary caller cancellation rather than an internal cancellation, deadline
// timeout, or local output failure.
func isVoluntaryCallerCancellation(cause, callerContextErr error) bool {
	return errors.Is(callerContextErr, context.Canceled) && isCanceledNonOutputCause(cause)
}

// isYieldableUntypedFailure reports whether an untyped Failure carries no
// primary business failure (empty Failure or voluntary caller cancellation)
// and should yield to an orthogonal CleanupError.
func isYieldableUntypedFailure(failure Failure, callerContextErr error) bool {
	if failure.hasTypedReason() {
		return false
	}
	cause := failure.Cause
	if cause == nil {
		cause = callerContextErr
	}
	return cause == nil || isVoluntaryCallerCancellation(cause, callerContextErr)
}

// shouldYieldPreparationPrimary reports whether a preparation failure carries
// no primary business failure (not usage or source drift, and either an empty
// Failure or voluntary caller cancellation) so teardown CleanupError can carry
// the sole failure orthogonally.
func shouldYieldPreparationPrimary(class task.FailureClass, failure Failure, callerContextErr error) bool {
	if class == task.FailureUsage || class == task.FailureSourceDrift {
		return false
	}
	return isYieldableUntypedFailure(failure, callerContextErr)
}

// resolveCanceledTransferPrimary selects the primary failure when voluntary
// transfer cancellation coexists with an orthogonal CleanupError: surface any
// concrete item failure first, otherwise yield Err to nil.
func resolveCanceledTransferPrimary(r transfer.JobResult) (Failure, bool) {
	if failure, hasItem := firstItemFailure(r); hasItem {
		return failure, true
	}
	return Failure{}, false
}

func localCleanupClass(cleanupErr error) task.FailureClass {
	if cleanupErr != nil {
		return task.FailureLocal
	}
	return task.FailureNone
}

func settlePreparationFailure(step stepOutcome, failure Failure, contextErr, cleanupErr error) task.Completion[Result] {
	class := task.FailureLocal
	switch step {
	case stepInvalidRequest:
		class = task.FailureUsage
	case stepNetworkFailure:
		class = task.FailureNetwork
	case stepSourceDrift:
		class = task.FailureSourceDrift
	}
	if failure.Fault.SourceChanged() && class != task.FailureUsage {
		class = task.FailureSourceDrift
	}
	if failure.Cause == nil && contextErr != nil {
		failure.Cause = contextErr
	}
	cause := failure.Cause
	selectionMissing := failure.Local == LocalSelectionMissing
	stop := shareStopSource(cause, failure.ReplacementCause)
	sourceDrift := SourceDriftNone
	if class == task.FailureSourceDrift {
		// Preparation aborts before any TransferJob creates partial output, so a
		// stale catalog ancestor leaves zero retryable work for this request.
		sourceDrift = SourceDriftExhausted
	}
	if selectionMissing {
		// A proven unmatched selection owns no retained operation; keep teardown
		// share stops from masking the missing-path or inspection outcome.
		stop = ShareStopUnconfirmed
	}
	if stop != ShareStopUnconfirmed && failure.Code == 0 && class != task.FailureUsage && class != task.FailureSourceDrift {
		failure = Failure{Code: FailureShareStopped, Cause: cause}
		class = task.FailureNetwork
	}
	primaryClass, primaryFailure := class, failure
	var primaryErr error
	if cleanupErr != nil && shouldYieldPreparationPrimary(primaryClass, primaryFailure, contextErr) {
		// Pure caller cancellation or an empty preparation failure is not a
		// primary business failure; keep Err nil so teardown CleanupError
		// carries the sole failure orthogonally.
		class = task.FailureLocal
	} else {
		primaryErr = errors.Join(failure, cause)
	}
	rec := RecoveryOutcome{
		Reason:      recoveryReason(primaryClass, primaryFailure, transfer.JobResult{}),
		ShareStop:   stop,
		SourceDrift: sourceDrift,
	}
	if requiresOrthogonalInspection(rec, primaryFailure, cleanupErr) {
		rec = rec.WithInspectionRequired()
	}
	value := Result{Recovery: rec}
	if selectionMissing {
		if unmatched, ok := errors.AsType[*ordinaryoutput.UnmatchedSelectionError](cause); ok && unmatched != nil {
			value.MissingSelectionPaths = unmatched.MissingPaths()
		}
	}
	if attention, ok := errors.AsType[*output.AttentionError](cause); ok && attention != nil {
		value.OutputAttention = attention.Reason
		value.BlockingOperation = attention.Operation
	} else if running, ok := errors.AsType[*output.AlreadyRunningError](cause); ok && running != nil {
		value.BlockingOperation = running.Operation
	}
	return task.Completion[Result]{
		Value:        value,
		Outcome:      task.OutcomeFailed,
		FailureClass: class,
		Err:          primaryErr,
		CleanupError: cleanupErr,
		CleanupClass: localCleanupClass(cleanupErr),
	}
}

func validSettlementInput(input SettlementInput) bool {
	r := input.Result
	if r.TerminationInterruption != 0 && !r.TerminationInterruption.Valid() ||
		r.SettlementInterruption != 0 && !r.SettlementInterruption.Valid() ||
		r.SelectionFailureReason != 0 && !r.SelectionFailureReason.Valid() ||
		!input.NameAdjustments.Valid() ||
		!input.Retirement.Valid() {
		return false
	}
	for _, file := range r.Files {
		if file.Interruption != 0 && !file.Interruption.Valid() {
			return false
		}
	}
	return true
}

func Settle(input SettlementInput) (task.Completion[Result], error) {
	if !validSettlementInput(input) {
		return task.Completion[Result]{}, ErrInvalidResult
	}
	r := input.Result
	completed := completedDirectTreeResult(r)
	retirementSettlementFailed := input.Retirement != output.OperationRetained &&
		postCompletionSettlementError(r)
	// FinalizeTree(Success) retirement or handle-close failures (including a
	// nominal-success result that still reports OperationCleanupPending) belong
	// on CleanupError rather than primary Err, while teardown input.CleanupError
	// after a clean FinalizeTree(Success) stays on the orthogonal completion path.
	if retirementSettlementFailed || (completed && input.Retirement == output.OperationCleanupPending) {
		return settlePostCompletionRetirement(input), nil
	}
	cleanSuccess := completed && input.CleanupError == nil
	// OperationRetired or OperationCleanupPending at Settle time can only come
	// from FinalizeTree(Success), which requires complete durable publication.
	contractViolation := (input.Retirement != output.OperationRetained && !completed) ||
		(r.Outcome == transfer.DirectTreeOutcomeSuccess && !completed)
	outcome := settledOutcome(input, cleanSuccess, contractViolation)
	class := settledFailureClass(input, outcome, contractViolation)
	// Teardown CleanupError always forces OutcomeFailed and stays orthogonal on
	// CleanupError/CleanupClass/NeedsInspection, while primary business failures
	// retain Err and FailureClass (matching share.Run and task.Settlement).
	result := task.Completion[Result]{
		Outcome:      outcome,
		FailureClass: class,
		CleanupError: input.CleanupError,
		CleanupClass: localCleanupClass(input.CleanupError),
		Value:        Result{MissingSelectionPaths: settledMissingSelectionPaths(r), Transfer: r, ShareInstance: input.ShareInstance, Operation: input.Operation, Job: input.Job, Destination: input.Destination, DestinationAdjusted: input.DestinationAdjusted, NameAdjustments: input.NameAdjustments.Clone(), Elapsed: input.Elapsed, Connectivity: input.Connectivity},
	}
	if outcome == task.OutcomeSuccess {
		result.Value.Recovery = RecoveryOutcome{Reason: RecoveryTransferCompleted}
		return result, nil
	}
	// The typed reason keeps application precedence while the error tree retains
	// diagnostic causes that may not have decided the user-visible outcome.
	failure, hasPrimary := resultFailure(input, class, contractViolation)
	stop := settledShareStop(input, failure)
	result.Value.ItemFailures = settledItemFailures(input, stop)
	if stop != ShareStopUnconfirmed {
		if hasPrimary && !contractViolation {
			failure, class = stoppedShareFailure(input, failure, class)
			result.FailureClass = class
		}
		if outcome == task.OutcomePaused {
			result.Outcome = task.OutcomeFailed
		}
	}
	result.Value.Recovery = settledRecoveryOutcome(input, class, failure, stop, contractViolation)
	if hasPrimary {
		result.Err = errors.Join(failure, input.diagnosticCauses())
	} else {
		result.FailureClass = task.FailureLocal
	}
	return result, nil
}

func settledOutcome(input SettlementInput, cleanSuccess, contractViolation bool) task.Outcome {
	if contractViolation || input.CleanupError != nil {
		return task.OutcomeFailed
	}
	r := input.Result
	switch {
	case cleanSuccess:
		if r.Progress.SourceOmittedEntries != 0 {
			// Output publication can finish even when the source selection is incomplete.
			// Preserve its successful settlement so no recovery state is retained.
			return task.OutcomePartial
		}
		return task.OutcomeSuccess
	case r.Outcome == transfer.DirectTreeOutcomePartial:
		return task.OutcomePartial
	case r.Outcome == transfer.DirectTreeOutcomePaused:
		return task.OutcomePaused
	default:
		return task.OutcomeFailed
	}
}

func settledFailureClass(input SettlementInput, outcome task.Outcome, contractViolation bool) task.FailureClass {
	r := input.Result
	switch {
	case contractViolation:
		return task.FailureLocal
	case r.SourceDriftFault.Valid():
		return task.FailureSourceDrift
	case outcome == task.OutcomeSuccess:
		return task.FailureNone
	case r.ProvesMissingSelection():
		return task.FailureUsage
	case resultHasTerminalNetworkFault(r):
		return task.FailureNetwork
	case resultHasLocalStorageFault(r), r.TerminationInterruption.Valid(), r.SettlementInterruption.Valid():
		return task.FailureLocal
	case (r.Outcome == transfer.DirectTreeOutcomePaused || r.Outcome == transfer.DirectTreeOutcomeFailed) &&
		(input.AdmissionError != nil || input.RuntimeError != nil || input.ConnectionError != nil || input.ReplacementError != nil):
		return task.FailureNetwork
	default:
		return task.FailureLocal
	}
}

func settledRecoveryOutcome(
	input SettlementInput,
	class task.FailureClass,
	failure Failure,
	stop ShareStopSource,
	contractViolation bool,
) RecoveryOutcome {
	r := input.Result
	if contractViolation {
		rec := RecoveryOutcome{
			Reason:      RecoveryContractFailure,
			ShareStop:   stop,
			SourceDrift: settledSourceDrift(r),
		}
		if input.Retirement == output.OperationCleanupPending {
			rec.Retention = RetentionCleanupPending
		}
		if input.CleanupError != nil {
			rec = rec.WithInspectionRequired()
		}
		return rec
	}
	rec := RecoveryOutcome{
		Reason:      recoveryReason(class, failure, r),
		ShareStop:   stop,
		SourceDrift: settledSourceDrift(r),
	}
	if requiresOrthogonalInspection(rec, failure, input.CleanupError) {
		rec = rec.WithInspectionRequired()
	}
	return rec
}

func settlePostCompletionRetirement(input SettlementInput) task.Completion[Result] {
	r := input.Result
	cleanupErr := errors.Join(postCompletionRetirementCleanupError(input), input.CleanupError)
	var primaryErr error
	if r.Progress.SourceOmittedEntries != 0 {
		primaryErr = errors.Join(Failure{Local: LocalSourceOmitted}, input.nonRetirementDiagnosticCauses())
	}
	return task.Completion[Result]{
		Outcome:      task.OutcomeFailed,
		FailureClass: task.FailureLocal,
		Err:          primaryErr,
		CleanupError: cleanupErr,
		CleanupClass: task.FailureLocal,
		Value: Result{
			Recovery:            postCompletionRetirementRecovery(r, input.Retirement, input.CleanupError != nil),
			Transfer:            r,
			ShareInstance:       input.ShareInstance,
			Operation:           input.Operation,
			Job:                 input.Job,
			Destination:         input.Destination,
			DestinationAdjusted: input.DestinationAdjusted,
			NameAdjustments:     input.NameAdjustments.Clone(),
			Elapsed:             input.Elapsed,
			Connectivity:        input.Connectivity,
		},
	}
}

func postCompletionRetirementCleanupError(input SettlementInput) error {
	r := input.Result
	if r.SettlementFailure != nil {
		if r.SettlementFault.Valid() {
			if boundary, ok := errors.AsType[*transferfault.BoundaryError](r.SettlementFailure); !ok ||
				boundary == nil || boundary.Fault() != r.SettlementFault {
				return transferfault.Wrap(r.SettlementFault, r.SettlementFailure)
			}
		}
		if r.SettlementInterruption.Valid() &&
			!errors.Is(r.SettlementFailure, context.DeadlineExceeded) &&
			!errors.Is(r.SettlementFailure, context.Canceled) {
			return Failure{Interruption: r.SettlementInterruption, Cause: r.SettlementFailure}
		}
		return r.SettlementFailure
	}
	if r.SettlementFault.Valid() {
		return Failure{Fault: r.SettlementFault}
	}
	if r.SettlementInterruption.Valid() {
		return Failure{Interruption: r.SettlementInterruption}
	}
	if input.CleanupError != nil {
		return nil
	}
	return Failure{Code: FailureOutputNeedsAttention}
}

// postCompletionSettlementError excludes contract faults so output or
// dependency contract breaches still settle as RecoveryContractFailure instead
// of being treated as post-completion retirement cleanup failures.
func postCompletionSettlementError(r transfer.JobResult) bool {
	return r.FailedPostPublicationSettlement() && !isContractFault(r.SettlementFault)
}

func settledShareStop(input SettlementInput, failure Failure) ShareStopSource {
	r := input.Result
	if failure.Local == LocalSourceOmitted || completedDirectTreeResult(r) || r.OnlyMissingSelectionTargets() {
		// Every matched item is already published; keep a teardown share stop
		// from masking the authoritative completion, omission, or
		// missing-selection outcome.
		return ShareStopUnconfirmed
	}
	return shareStopSource(
		input.RuntimeError, input.ConnectionError, input.ReplacementError,
		r.TerminationCause, r.SettlementFailure, r.SelectionResolutionFailure,
	)
}

func settledSourceDrift(r transfer.JobResult) SourceDriftState {
	if !r.SourceDriftFault.Valid() {
		return SourceDriftNone
	}
	// Only a change that leaves no other unfinished work exhausts this link;
	// mixed outcomes stay partial so retry can still finish unchanged files.
	if r.OnlySourceChangedItems() {
		return SourceDriftExhausted
	}
	return SourceDriftPartial
}

func (input SettlementInput) diagnosticCauses() error {
	r := input.Result
	return errors.Join(input.AdmissionError, input.RuntimeError, input.ConnectionError,
		input.ReplacementError, input.ContextError, r.TerminationCause, r.SettlementFailure,
		r.SelectionResolutionFailure, r.SourceDriftFailure)
}

func (input SettlementInput) nonRetirementDiagnosticCauses() error {
	r := input.Result
	return errors.Join(input.AdmissionError, input.RuntimeError, input.ConnectionError,
		input.ReplacementError, input.ContextError, r.TerminationCause,
		r.SelectionResolutionFailure, r.SourceDriftFailure)
}

func settledMissingSelectionPaths(r transfer.JobResult) []string {
	if !r.ProvesMissingSelection() {
		return nil
	}
	return slices.Clone(r.MissingSelectionPaths)
}

func completedDirectTreeResult(r transfer.JobResult) bool {
	return r.Outcome == transfer.DirectTreeOutcomeSuccess && successfulGetResult(r)
}

func successfulGetResult(r transfer.JobResult) bool {
	return r.SelectionFailureReason == 0 &&
		r.SelectionResolutionFailure == nil &&
		r.Settlement.Kind() == transfer.DirectTreeSettlementSuccess &&
		r.PublishedEveryDiscoveredFile()
}
func resultHasTerminalNetworkFault(r transfer.JobResult) bool {
	return isTerminalSessionFault(r.TerminationFault)
}

func resultHasLocalStorageFault(r transfer.JobResult) bool {
	if isLocalStorageFault(r.TerminationFault) {
		return true
	}
	return !r.TerminationFault.Valid() && isLocalStorageFault(r.SettlementFault)
}

func isLocalStorageFault(value transferfault.Fault) bool {
	return value.Domain() == transferfault.DomainOutput || value.Domain() == transferfault.DomainCheckpoint
}

func isTerminalSessionFault(value transferfault.Fault) bool {
	return value.Domain() == transferfault.DomainSession && value.Scope() == transferfault.ScopeSessionTerminal
}

func IsTerminalSessionTransportFault(value transferfault.Fault) bool {
	code, ok := value.SessionCode()
	return ok && value.Scope() == transferfault.ScopeSessionTerminal && code == transferfault.SessionTransport
}

func shareStopSource(causes ...error) ShareStopSource {
	source := ShareStopUnconfirmed
	for _, cause := range causes {
		if session.PeerStopped(cause) {
			return ShareStopSender
		}
		if errors.Is(cause, relayset.ErrReceiverShareStopped) {
			source = ShareStopRelays
		}
	}
	return source
}

// A stop explains a network failure. Independent usage, source and output
// faults still tell the user why this particular attempt could not finish.
func stoppedShareFailure(input SettlementInput, primary Failure, class task.FailureClass) (Failure, task.FailureClass) {
	r := input.Result
	if class == task.FailureUsage || r.SourceDriftFault.Valid() {
		return primary, class
	}
	if isLocalStorageFault(r.TerminationFault) {
		return Failure{Fault: r.TerminationFault}, task.FailureLocal
	}
	if code, ok := r.SettlementFault.OutputCode(); ok && code == transferfault.OutputContract {
		return Failure{Fault: r.SettlementFault}, task.FailureLocal
	}
	if class == task.FailureNetwork || r.TerminationFault.Domain() == transferfault.DomainSession {
		return Failure{Code: FailureShareStopped}, task.FailureNetwork
	}
	return primary, class
}

func contractViolationFailure(r transfer.JobResult) Failure {
	if isContractFault(r.TerminationFault) {
		return Failure{Fault: r.TerminationFault}
	}
	if isContractFault(r.SettlementFault) {
		return Failure{Fault: r.SettlementFault}
	}
	return Failure{Code: FailureOutputContract}
}

func resultPrimaryFault(input SettlementInput, class task.FailureClass) (Failure, bool) {
	r := input.Result
	if class == task.FailureUsage {
		return Failure{Local: LocalSelectionMissing}, true
	}
	if r.SourceDriftFault.Valid() {
		return Failure{Fault: r.SourceDriftFault}, true
	}
	if r.TerminationFault.Valid() {
		failure := Failure{Fault: r.TerminationFault}
		if IsTerminalSessionTransportFault(r.TerminationFault) {
			failure.ReplacementCause = input.ReplacementError
		}
		return failure, true
	}
	if r.SettlementFault.Valid() {
		return Failure{Fault: r.SettlementFault}, true
	}
	return Failure{}, false
}

func interruptionFailure(r transfer.JobResult, interruption transfer.TransferInterruption, hasCleanupErr bool) (Failure, bool) {
	if interruption == transfer.TransferInterruptionCanceled && hasCleanupErr {
		return resolveCanceledTransferPrimary(r)
	}
	return Failure{Interruption: interruption}, true
}

func fallbackCauseFailure(input SettlementInput) (Failure, bool) {
	r := input.Result
	causes := []error{
		input.AdmissionError, input.RuntimeError, input.ConnectionError, input.ReplacementError,
		input.ContextError, r.TerminationCause, r.SettlementFailure, r.SelectionResolutionFailure, r.SourceDriftFailure,
	}
	if input.CleanupError != nil {
		return firstNonCanceledCauseFailure(input.ContextError, causes...)
	}
	if failure, ok := firstCauseFailure(causes...); ok {
		return failure, true
	}
	return Failure{}, true
}

func resultFailure(
	input SettlementInput,
	class task.FailureClass,
	contractViolation bool,
) (Failure, bool) {
	r := input.Result
	if contractViolation {
		return contractViolationFailure(r), true
	}
	if failure, ok := resultPrimaryFault(input, class); ok {
		return failure, true
	}
	if interruption, ok := firstInterruption(r); ok {
		return interruptionFailure(r, interruption, input.CleanupError != nil)
	}
	if failure, ok := firstItemFailure(r); ok {
		return failure, true
	}
	if class == task.FailureNetwork {
		if failure, ok := firstCauseFailure(input.AdmissionError, input.RuntimeError, input.ConnectionError, input.ReplacementError); ok {
			return failure, true
		}
	}
	if completedDirectTreeResult(r) {
		if r.Progress.SourceOmittedEntries != 0 {
			return Failure{Local: LocalSourceOmitted}, true
		}
		if input.CleanupError != nil {
			return Failure{}, false
		}
	}
	return fallbackCauseFailure(input)
}

func firstInterruption(r transfer.JobResult) (transfer.TransferInterruption, bool) {
	for _, v := range []transfer.TransferInterruption{r.TerminationInterruption, r.SettlementInterruption} {
		if v.Valid() {
			return v, true
		}
	}
	return 0, false
}

func firstItemFailure(r transfer.JobResult) (Failure, bool) {
	f := r.Progress.FileOutcomes
	for _, v := range []struct {
		count uint64
		kind  LocalFailure
	}{
		{f.RevisionConflictFiles, LocalRevisionConflict},
		{f.CheckpointInvalidFiles, LocalCheckpointInvalid},
		{f.OwnedObjectUnknownFiles, LocalOwnedObjectUnknown},
		{f.CollisionFiles, LocalDestinationCollision},
	} {
		if v.count > 0 {
			return Failure{Local: v.kind}, true
		}
	}
	for _, d := range r.Directories {
		if d.Fault.Valid() {
			return Failure{Fault: d.Fault}, true
		}
	}
	for _, file := range r.Files {
		for _, fault := range []transferfault.Fault{file.Fault, file.SettlementFault} {
			if fault.Valid() {
				return Failure{Fault: fault}, true
			}
		}
	}
	return Failure{}, false
}

func firstCauseFailure(causes ...error) (Failure, bool) {
	for _, cause := range causes {
		if cause != nil {
			return Failure{Cause: cause}, true
		}
	}
	return Failure{}, false
}

func firstNonCanceledCauseFailure(callerContextErr error, causes ...error) (Failure, bool) {
	for _, cause := range causes {
		if cause == nil || isVoluntaryCallerCancellation(cause, callerContextErr) {
			continue
		}
		return Failure{Cause: cause}, true
	}
	return Failure{}, false
}
