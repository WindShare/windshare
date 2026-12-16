package transfer

import (
	"cmp"
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/core/transfer/fault"
)

type lifecyclePolicy struct {
	value    fault.Fault
	canceled bool
}

func (r *jobRun) settleFailedFile(
	ctx context.Context,
	plan plannedFile,
	opened OpenedRevision,
	transaction FileTransaction,
	stage FailureStage,
	cause error,
	retire bool,
	progress *fileTransferProgress,
) error {
	policy := lifecyclePolicyFor(cause)
	if !retire || policy.jobTerminal() || policy.outputFailure() {
		return r.pauseFailedFile(ctx, plan, opened, transaction, stage, cause, progress)
	}
	settleContext, cancel := r.job.newSettlementContext(ctx)
	settlement, rawSettlementErr := transaction.Retire(settleContext)
	settlementErr := normalizeOutputBoundary(settleContext, rawSettlementErr)
	cancel()
	failure := FileJobFailure{
		FileID: plan.file, Path: plan.failurePath(), Stage: stage, Cause: cause,
		Settlement: settlement, SettlementFailure: settlementErr,
	}
	valid := settlementErr == nil && settlement.matchesBinding(transaction.Binding()) &&
		(settlement.Kind() == FileFailed || settlement.Kind() == FileItemBlocked)
	if !valid && settlementErr == nil {
		settlementErr = outputContractFault(nil)
		failure.SettlementFailure = settlementErr
	}
	if settlementErr == nil {
		settlementErr = r.acceptTransactionFileSettlement(plan, transaction, progress, settlement)
		failure.SettlementFailure = settlementErr
	}
	r.recordFileFailure(failure)
	r.traceFileSettlement(plan, settlement, settlementErr)
	r.releaseRevision(ctx, plan, opened.Handle)
	if settlementErr != nil {
		r.settlementFailure = fault.Merge(r.settlementFailure, settlementErr)
		return cause
	}
	return nil
}

func (r *jobRun) pauseFailedFile(
	ctx context.Context,
	plan plannedFile,
	opened OpenedRevision,
	transaction FileTransaction,
	stage FailureStage,
	cause error,
	progress *fileTransferProgress,
) error {
	policy := lifecyclePolicyFor(cause)
	isolatedOutputFailure := policy.outputCanContinueAfterFileSettlement(r.output.Capabilities())
	isolatedSourceFailure := policy.sourceFileLocal() && !policy.jobTerminal()
	settlement, settlementErr := r.pauseFileTransaction(ctx, transaction, progress)
	if settlementErr == nil {
		r.job.progress.acceptFileSettlement(settlement, plan.expectedSize)
	}
	r.recordFileFailure(FileJobFailure{
		FileID: plan.file, Path: plan.failurePath(), Stage: stage, Cause: cause,
		Settlement: settlement, SettlementFailure: settlementErr,
	})
	r.traceFileSettlement(plan, settlement, settlementErr)
	r.releaseRevision(ctx, plan, opened.Handle)
	if settlementErr != nil {
		r.settlementFailure = fault.Merge(r.settlementFailure, settlementErr)
		return fault.JoinErrors(cause, settlementErr)
	}
	// A verified file-local pause restores the output session invariant. Keeping
	// the original fault in JobResult is sufficient; returning it here would
	// incorrectly turn an isolated transaction into a worker-wide cancellation.
	if isolatedOutputFailure || isolatedSourceFailure {
		return nil
	}
	return cause
}

func (r *jobRun) pauseFileTransaction(
	ctx context.Context, transaction FileTransaction, progress *fileTransferProgress,
) (FileSettlement, error) {
	settleContext, cancel := r.job.newSettlementContext(ctx)
	settlement, rawSettlementErr := transaction.Pause(settleContext)
	settlementErr := normalizeOutputBoundary(settleContext, rawSettlementErr)
	cancel()
	if settlementErr == nil && (!settlement.matchesBinding(transaction.Binding()) ||
		settlement.Kind() != FilePaused && settlement.Kind() != FileItemBlocked && settlement.Kind() != FileFailed) {
		settlementErr = outputContractFault(nil)
	}
	if settlementErr == nil {
		settlementErr = r.reconcileTransactionCoverage(transaction, progress, settlement)
	}
	return settlement, settlementErr
}

func (r *jobRun) commitTransferredFile(
	ctx context.Context,
	plan plannedFile,
	opened OpenedRevision,
	transaction FileTransaction,
	progress *fileTransferProgress,
) error {
	if cause := context.Cause(ctx); cause != nil {
		return r.pauseFailedFile(
			ctx, plan, opened, transaction, FailureFileOutput, fault.FromCancellation(ctx, cause), progress,
		)
	}
	settleContext, cancel := r.job.newSettlementContext(ctx)
	settlement, rawSettlementErr := transaction.Commit(settleContext)
	settlementErr := normalizeOutputBoundary(settleContext, rawSettlementErr)
	cancel()
	if settlementErr != nil {
		r.settlementFailure = fault.Merge(r.settlementFailure, settlementErr)
		r.recordFileFailure(FileJobFailure{
			FileID: plan.file, Path: plan.failurePath(), Stage: FailureFileOutput,
			Cause: settlementErr, Settlement: settlement, SettlementFailure: settlementErr,
		})
		r.traceFileSettlement(plan, settlement, settlementErr)
		r.releaseRevision(ctx, plan, opened.Handle)
		// Commit is the transaction's terminal publication operation. Once its
		// settlement cannot be proven, no sibling or directory finalization may
		// advance the same job namespace before PauseTree takes ownership.
		return settlementErr
	}
	if !settlement.matchesCommittedOutput(transaction.Binding(), r.output.Capabilities()) || settlement.Kind() != FilePublished &&
		settlement.Kind() != FileCollision && settlement.Kind() != FileItemBlocked {
		return r.rejectCommitSettlement(ctx, plan, opened, settlement)
	}
	if err := r.acceptTransactionFileSettlement(plan, transaction, progress, settlement); err != nil {
		return r.rejectCommitSettlement(ctx, plan, opened, settlement)
	}
	r.traceFileSettlement(plan, settlement, nil)
	r.releaseAcceptedRevision(ctx, plan, opened.Handle)
	switch settlement.Kind() {
	case FilePublished:
	case FileCollision:
		r.recordFileFailure(FileJobFailure{
			FileID: plan.file, Path: plan.failurePath(), Stage: FailureFileOutput,
			Cause: ErrOutputPublishBlocked, Settlement: settlement,
		})
	case FileItemBlocked:
		r.recordFileFailure(FileJobFailure{
			FileID: plan.file, Path: plan.failurePath(), Stage: FailureFileOutput,
			Cause: ErrOutputQuarantined, Settlement: settlement,
		})
	}
	return nil
}

func (r *jobRun) rejectCommitSettlement(
	ctx context.Context,
	plan plannedFile,
	opened OpenedRevision,
	settlement FileSettlement,
) error {
	contractFailure := outputContractFault(nil)
	r.settlementFailure = fault.Merge(r.settlementFailure, contractFailure)
	r.recordFileFailure(FileJobFailure{
		FileID: plan.file, Path: plan.failurePath(), Stage: FailureFileOutput, Cause: contractFailure,
		Settlement: settlement, SettlementFailure: contractFailure,
	})
	r.traceFileSettlement(plan, settlement, contractFailure)
	r.releaseRevision(ctx, plan, opened.Handle)
	return contractFailure
}

func (r *jobRun) releaseRevision(ctx context.Context, plan plannedFile, lease RevisionHandle) {
	r.releaseRevisionInOrder(ctx, plan, lease, r.nextRevisionReleaseOrder)
	r.nextRevisionReleaseOrder++
}

func (r *jobRun) releaseRevisionInOrder(
	ctx context.Context, plan plannedFile, lease RevisionHandle, order uint64,
) {
	parent := r.callerCtx
	if parent == nil {
		parent = ctx
	}
	releaseContext, cancel := r.job.newRevisionReleaseContext(parent)
	rawReleaseErr := r.job.revisions.ReleaseRevision(releaseContext, lease)
	var err error
	if rawReleaseErr != nil {
		err = normalizeSourceBoundary(releaseContext, rawReleaseErr)
	}
	cancel()
	// Remote cleanup cannot retract an accepted output settlement. Its bounded
	// ownership and diagnostic result remain visible without inventing file failure.
	if err != nil {
		r.failureMu.Lock()
		if r.reserveFailurePath(plan.failurePath()) {
			r.revisionCleanupFailures = append(r.revisionCleanupFailures, RevisionCleanupFailure{
				FileID: plan.file, Path: plan.failurePath(), Cause: fault.CauseOf(err),
				Fault: fault.FaultOf(err), Interruption: closedInterruption(err),
			})
			r.revisionCleanupOrders = append(r.revisionCleanupOrders, order)
		} else if r.omittedRevisionCleanupFailures != ^uint64(0) {
			r.omittedRevisionCleanupFailures++
		}
		r.failureMu.Unlock()
	}
	r.traceFileLifecycle(TransferRevisionCleanupSettled, plan, err)
}

// maximumBackgroundRevisionReleases bounds accepted-file lease releases still
// awaiting their RELEASE_LEASE response while the worker opens the next file.
// Each file costs the worker at least two response round trips (open and first
// block) while its release needs one, so normally at most one release is
// pending; 4 leaves headroom for releases that settle slowly. With stalled
// releases one receiver therefore holds at most 5 sender leases: well under the
// per-session limit of 32, though many concurrent receivers of one share could
// still meet the cross-session share or process limits and wait through
// revisionwait like any other capacity denial.
const maximumBackgroundRevisionReleases = 4

// revisionReleaseQueue runs remote cleanup for accepted files behind the next
// file instead of spending one response round trip per file before it starts.
// The zero value is ready to use.
type revisionReleaseQueue struct {
	once  sync.Once
	slots chan struct{}
	group sync.WaitGroup
}

// start blocks while maximumBackgroundRevisionReleases releases are pending.
// That wait does not watch ctx, but each release uses callerCtx and the
// settlement timeout, so cancellation returns pending releases promptly.
func (q *revisionReleaseQueue) start(release func()) {
	q.once.Do(func() { q.slots = make(chan struct{}, maximumBackgroundRevisionReleases) })
	q.slots <- struct{}{}
	q.group.Go(func() {
		defer func() { <-q.slots }()
		release()
	})
}

// wait joins every started release so cleanup failures and lifecycle traces are
// complete before the job snapshots its result.
func (q *revisionReleaseQueue) wait() { q.group.Wait() }

// releaseAcceptedRevision releases the lease of a file whose output settlement
// was already accepted. Remote cleanup cannot retract that settlement, so it
// need not delay the next file; releaseRevision still bounds the RPC and
// records its failure, and the transfer worker joins it before finishing.
// Call it only from the transfer queue worker: that worker owns the join and
// the release ordering, and transferPlannedFile runs only there.
func (r *jobRun) releaseAcceptedRevision(ctx context.Context, plan plannedFile, lease RevisionHandle) {
	order := r.nextRevisionReleaseOrder
	r.nextRevisionReleaseOrder++
	r.revisionReleases.start(func() { r.releaseRevisionInOrder(ctx, plan, lease, order) })
}

// sortRevisionCleanupFailures restores worker (file) order, which background
// releases can otherwise report out of order. Call it only after the releases
// are joined.
func (r *jobRun) sortRevisionCleanupFailures() {
	type ordered struct {
		order   uint64
		failure RevisionCleanupFailure
	}
	r.failureMu.Lock()
	defer r.failureMu.Unlock()
	entries := make([]ordered, len(r.revisionCleanupFailures))
	for index, failure := range r.revisionCleanupFailures {
		entries[index] = ordered{order: r.revisionCleanupOrders[index], failure: failure}
	}
	slices.SortStableFunc(entries, func(a, b ordered) int { return cmp.Compare(a.order, b.order) })
	for index, entry := range entries {
		r.revisionCleanupFailures[index] = entry.failure
	}
}

func (r *jobRun) finish(ctx context.Context) JobResult {
	// The transfer worker already joined its background releases; joining again
	// is a safety net so the snapshot and its order never race a late release.
	r.revisionReleases.wait()
	r.sortRevisionCleanupFailures()
	if r.terminationCause == nil && r.settlementFailure == nil {
		if cause := context.Cause(ctx); cause != nil {
			r.terminationCause = fault.FromCancellation(ctx, cause)
		}
	}
	directories, files, omittedDirectories, omittedFiles, sourceDrift, sourceDriftFailure := r.failureSnapshot()
	if sourceDriftFailure == nil && r.terminationCause != nil && lifecyclePolicyFor(r.terminationCause).sourceDrift() {
		sourceDriftFailure = r.terminationCause
	}
	outcome := DirectTreeOutcomeSuccess
	if len(directories) != 0 || len(files) != 0 || omittedDirectories != 0 || omittedFiles != 0 ||
		r.selectionFailureReason != 0 || r.selectionResolutionFailure != nil ||
		sourceDriftFailure != nil || !r.selectionFullyPublished() {
		outcome = DirectTreeOutcomePartial
	}
	outcome = r.settleJob(ctx, outcome)
	progress := r.job.Progress()
	return JobResult{
		Outcome: outcome, Settlement: r.settlement,
		TransferJobID: r.job.jobID, ReceiveIntentDigest: r.job.intent.Digest(), ReceiveIntent: r.job.intent,
		Progress: progress, Directories: directories, Files: files,
		OmittedDirectoryFailures: omittedDirectories, OmittedFileFailures: omittedFiles,
		RevisionCleanupFailures:        r.revisionCleanupFailures,
		OmittedRevisionCleanupFailures: r.omittedRevisionCleanupFailures,
		SelectionResolutionFailure:     r.selectionResolutionFailure,
		SelectionFailureReason:         r.selectionFailureReason,
		MissingSelections:              r.missingSelections,
		SourceDriftFailure:             sourceDriftFailure.Err(),
		SourceDriftFault:               sourceDriftFailure.Fault(),
		sourceDrift:                    sourceDrift,
		SucceededFiles:                 progress.PublishedFiles,
		TerminationCause:               r.terminationCause.Err(),
		TerminationFault:               r.terminationCause.Fault(),
		TerminationInterruption:        closedLifecycleInterruption(r.terminationCause),
		SettlementFailure:              r.settlementFailure.Err(),
		SettlementFault:                r.settlementFailure.Fault(),
		SettlementInterruption:         closedLifecycleInterruption(r.settlementFailure),
	}
}

// Success is a durable claim, not a presentation-layer count heuristic. The
// reducer requires one published settlement for every discovered file before
// FinalizeTree may retire the active operation.
func (r *jobRun) selectionFullyPublished() bool {
	progress := r.job.Progress()
	return progress.Discovery == DiscoveryComplete && progress.CountersExact &&
		progress.DiscoveredFiles == progress.PublishedFiles &&
		progress.DiscoveredBytes == progress.PublishedBytes &&
		progress.PublishedFiles == progress.FileOutcomes.PublishedFiles()
}

// PublishedEveryDiscoveredFile proves that discovery completed with exact
// accounting, no transfer, settlement, source-drift, or item failure occurred,
// no reusable partial ranges remain, and every discovered file and byte is
// durably published.
func (r JobResult) PublishedEveryDiscoveredFile() bool {
	return r.SettlementFailure == nil && !r.SettlementFault.Valid() && r.SettlementInterruption == 0 &&
		r.publishedEveryDiscoveredFileIgnoringSettlement()
}

// FailedPostPublicationSettlement proves that every discovered file and byte
// was durably published with exact accounting and no transfer, selection, or
// source-drift errors, and that only final tree settlement failed.
func (r JobResult) FailedPostPublicationSettlement() bool {
	if r.Outcome != DirectTreeOutcomePaused ||
		r.Settlement.Kind() != 0 ||
		r.SelectionFailureReason != 0 ||
		r.SelectionResolutionFailure != nil {
		return false
	}
	hasSettlementError := r.SettlementFailure != nil || r.SettlementFault.Valid() || r.SettlementInterruption != 0
	if !hasSettlementError {
		return false
	}
	return r.publishedEveryDiscoveredFileIgnoringSettlement()
}

func (r JobResult) publishedEveryDiscoveredFileIgnoringSettlement() bool {
	p := r.Progress
	f := p.FileOutcomes
	return r.TerminationCause == nil && !r.TerminationFault.Valid() && r.TerminationInterruption == 0 &&
		r.SourceDriftFailure == nil && !r.SourceDriftFault.Valid() &&
		len(r.Directories) == 0 && len(r.Files) == 0 &&
		r.OmittedDirectoryFailures == 0 && r.OmittedFileFailures == 0 &&
		f.PausedFiles == 0 && f.CollisionFiles == 0 && f.FailedFiles == 0 && f.ItemBlockedFiles == 0 &&
		f.RevisionConflictFiles == 0 && f.CheckpointInvalidFiles == 0 && f.OwnedObjectUnknownFiles == 0 &&
		p.Discovery == DiscoveryComplete && p.CountersExact &&
		p.RestartReusableBytes == 0 &&
		p.PublishedFiles == f.PublishedFiles() &&
		p.PublishedFiles == r.SucceededFiles && p.PublishedFiles == p.DiscoveredFiles &&
		p.PublishedBytes == p.DiscoveredBytes &&
		p.PreviouslyPublishedBytes <= p.DiscoveredBytes &&
		p.VerifiedBytes == p.DiscoveredBytes-p.PreviouslyPublishedBytes
}

// ProvesMissingSelection reports whether complete, exact discovery finalized
// the tree as partial with a proven missing explicit selection target. Other
// matched items may still remain unfinished; use OnlyMissingSelectionTargets
// before retiring retained output.
func (r JobResult) ProvesMissingSelection() bool {
	return r.Outcome == DirectTreeOutcomePartial &&
		r.Progress.Discovery == DiscoveryComplete &&
		r.Progress.CountersExact &&
		r.SelectionFailureReason == SelectionFailureTargetMissing
}

// OnlyMissingSelectionTargets proves that the tree finalized as partial solely
// because an explicit selection target was absent: every matched file is
// published and no reusable partial ranges remain, so retrying the same link
// and selection can never complete the missing target.
func (r JobResult) OnlyMissingSelectionTargets() bool {
	return r.ProvesMissingSelection() &&
		r.Settlement.Kind() == DirectTreeSettlementPartial &&
		r.PublishedEveryDiscoveredFile()
}

// OnlySourceChangedItems proves that the tree finalized as partial with exact
// accounting and no selection/settlement errors, and that every unfinished item
// failed solely because its source changed: each unpublished discovered file
// (retained, omitted, or suppressed by a drifted selected anchor), and each
// directory whose discovery found it stale or rejected a drifted selected
// anchor. Such items can never be read or listed from this link again, so no
// retryable work remains; any other failure keeps the result retryable.
func (r JobResult) OnlySourceChangedItems() bool {
	p := r.Progress
	f := p.FileOutcomes
	if r.Outcome != DirectTreeOutcomePartial || !r.SourceDriftFault.Valid() ||
		r.SelectionFailureReason != 0 || r.SelectionResolutionFailure != nil ||
		r.TerminationCause != nil || r.TerminationFault.Valid() || r.TerminationInterruption != 0 ||
		r.SettlementFailure != nil || r.SettlementFault.Valid() || r.SettlementInterruption != 0 ||
		!p.CountersExact || f.CollisionFiles != 0 || f.ItemBlockedFiles != 0 {
		return false
	}
	totalFiles, totalUnfinishedFiles, totalDriftedDirectories, ok := r.sourceDriftTotals()
	if !ok {
		return false
	}
	switch p.Discovery {
	case DiscoveryComplete:
		if totalDriftedDirectories != 0 || r.sourceDrift.rejectedAnchorFiles != 0 || totalFiles == 0 {
			return false
		}
	case DiscoveryFailed:
		if totalDriftedDirectories == 0 && r.sourceDrift.rejectedAnchorFiles == 0 {
			return false
		}
	default:
		return false
	}
	// SourceRevisionChanged does not carry retirement authority, so mid-transfer
	// drift and mismatched revision reopens settle as FilePaused rather than
	// FileFailed. Require exact accounting across both buckets instead of
	// rejecting PausedFiles outright.
	accountedFileFailures, ok := checkedAdd(f.FailedFiles, f.PausedFiles)
	if !ok || accountedFileFailures != totalFiles {
		return false
	}
	if p.PublishedFiles != f.PublishedFiles() || p.PublishedFiles > p.DiscoveredFiles ||
		p.DiscoveredFiles-p.PublishedFiles != totalUnfinishedFiles {
		return false
	}
	for _, directory := range r.Directories {
		if !isStaleDirectoryDiscoveryFailure(directory) {
			return false
		}
	}
	for _, file := range r.Files {
		if !isPureSourceChangedFileFailure(file) {
			return false
		}
	}
	return true
}

func (r JobResult) sourceDriftTotals() (totalFiles, totalUnfinishedFiles, totalDriftedDirectories uint64, ok bool) {
	d := r.sourceDrift
	if !d.recorded {
		if r.OmittedFileFailures != 0 || r.OmittedDirectoryFailures != 0 {
			return 0, 0, 0, false
		}
		return uint64(len(r.Files)), uint64(len(r.Files)), uint64(len(r.Directories)), true
	}
	// Saturated omission or accounting counters cannot prove exact attribution; fail closed.
	if d.saturated || r.OmittedFileFailures == math.MaxUint64 || r.OmittedDirectoryFailures == math.MaxUint64 ||
		d.sourceChangedFiles != d.failedFiles || d.staleDirectories != d.failedDirectories {
		return 0, 0, 0, false
	}
	expectedFiles, ok := checkedAdd(uint64(len(r.Files)), r.OmittedFileFailures)
	if !ok || expectedFiles != d.failedFiles {
		return 0, 0, 0, false
	}
	expectedDirectories, ok := checkedAdd(uint64(len(r.Directories)), r.OmittedDirectoryFailures)
	if !ok || expectedDirectories != d.failedDirectories {
		return 0, 0, 0, false
	}
	totalUnfinishedFiles, ok = checkedAdd(d.failedFiles, d.rejectedAnchorFiles)
	if !ok {
		return 0, 0, 0, false
	}
	totalDriftedDirectories, ok = checkedAdd(d.failedDirectories, d.rejectedAnchorDirectories)
	return d.failedFiles, totalUnfinishedFiles, totalDriftedDirectories, ok
}

func isPureSourceChangedFileFailure(file FileJobFailure) bool {
	code, ok := file.Fault.SourceCode()
	return ok && (code == fault.SourceRevisionChanged || code == fault.SourceRevisionInvalidated) &&
		file.Interruption == 0 && file.SettlementFailure == nil && !file.SettlementFault.Valid()
}

func isStaleDirectoryDiscoveryFailure(directory DirectoryJobFailure) bool {
	if directory.Stage != FailureDirectoryDiscovery {
		return false
	}
	code, ok := directory.Fault.CatalogCode()
	return ok && code == fault.CatalogDirectoryStale
}

func (r *jobRun) settleJob(ctx context.Context, outcome DirectTreeOutcome) DirectTreeOutcome {
	failed := r.terminationCause != nil || r.settlementFailure != nil
	if !r.admitted {
		if failed {
			return DirectTreeOutcomePaused
		}
		return outcome
	}
	if failed {
		r.pauseJob(ctx)
		if r.settlement.Kind() == DirectTreeSettlementFailed {
			return DirectTreeOutcomeFailed
		}
		return DirectTreeOutcomePaused
	}
	r.completeJob(ctx, outcome)
	if r.settlementFailure != nil {
		return DirectTreeOutcomePaused
	}
	if r.settlement.Kind() == DirectTreeSettlementFailed {
		return DirectTreeOutcomeFailed
	}
	return outcome
}

func (r *jobRun) pauseJob(ctx context.Context) {
	settleContext, cancel := r.job.newSettlementContext(ctx)
	settlement, rawSettlementErr := r.output.PauseTree(settleContext)
	err := normalizeOutputBoundary(settleContext, rawSettlementErr)
	cancel()
	if err == nil {
		if settlement.Kind() != DirectTreeSettlementPaused && settlement.Kind() != DirectTreeSettlementFailed ||
			r.needsAttention && settlement.Kind() != DirectTreeSettlementFailed {
			err = outputContractFault(nil)
		}
	}
	if err != nil {
		r.settlementFailure = fault.Merge(r.settlementFailure, err)
	} else {
		r.settlement = settlement
	}
	r.job.trace(TransferLifecycleTrace{
		Stage: TransferJobSettled, OutputSessionID: r.output.SessionID(),
		DirectTreeSettlement: settlement.Kind(),
		Fault: fault.Join(
			r.terminationCause.Fault(), r.settlementFailure.Fault(),
		),
		Failed: err != nil,
	})
}

func (r *jobRun) completeJob(ctx context.Context, outcome DirectTreeOutcome) {
	settleContext, cancel := r.job.newSettlementContext(ctx)
	settlement, rawSettlementErr := r.output.FinalizeTree(settleContext, outcome)
	err := normalizeOutputBoundary(settleContext, rawSettlementErr)
	cancel()
	if err == nil {
		expected := DirectTreeSettlementSuccess
		if outcome == DirectTreeOutcomePartial {
			expected = DirectTreeSettlementPartial
		}
		if outcome != DirectTreeOutcomeSuccess && outcome != DirectTreeOutcomePartial ||
			settlement.Kind() != expected && settlement.Kind() != DirectTreeSettlementFailed ||
			r.needsAttention && settlement.Kind() != DirectTreeSettlementFailed {
			err = outputContractFault(nil)
		}
	}
	if err != nil {
		r.settlementFailure = fault.Merge(r.settlementFailure, err)
		r.job.trace(TransferLifecycleTrace{
			Stage: TransferJobSettled, OutputSessionID: r.output.SessionID(),
			DirectTreeSettlement: settlement.Kind(),
			Fault:                fault.FaultOf(err),
			Interruption:         closedInterruption(err),
			Failed:               true,
		})
		return
	}
	r.settlement = settlement
	r.job.trace(TransferLifecycleTrace{
		Stage: TransferJobSettled, OutputSessionID: r.output.SessionID(),
		DirectTreeSettlement: settlement.Kind(),
	})
}

func (j *TransferJob) newSettlementContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), j.settlementTimeout)
}

// Unlike local output settlement (which strips cancellation to protect durable
// checkpoints), remote lease release follows the outer caller context so a
// canceled run relinquishes local ownership without stalling on remote RPCs,
// while internal discovery failures against a live session still send a bounded
// RELEASE_LEASE without fabricating TransferInterruptionCanceled.
// Stripping parent cancel causes keeps custom caller or sibling causes from
// being misattributed to revision cleanup diagnostics without duplicating
// parent's deadline timer.
func (j *TransferJob) newRevisionReleaseContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(withoutCancelCause(parent), j.settlementTimeout)
}

// standardCauseContext forwards parent's lifetime, deadline, and values while
// shielding context.Cause from parent's custom CancelCauseFunc error via
// context.WithoutCancel's Value filtering.
type standardCauseContext struct {
	parent context.Context
	values context.Context
}

func withoutCancelCause(parent context.Context) context.Context {
	if parent == nil {
		return context.Background()
	}
	return standardCauseContext{
		parent: parent,
		values: context.WithoutCancel(parent),
	}
}

func (c standardCauseContext) Deadline() (time.Time, bool)    { return c.parent.Deadline() }
func (c standardCauseContext) Done() <-chan struct{}          { return c.parent.Done() }
func (c standardCauseContext) Err() error                     { return c.parent.Err() }
func (c standardCauseContext) Value(key any) any              { return c.values.Value(key) }
func (c standardCauseContext) AfterFunc(f func()) func() bool { return context.AfterFunc(c.parent, f) }

func lifecyclePolicyFor(err error) lifecyclePolicy {
	if err == nil {
		return lifecyclePolicy{}
	}
	if failure, ok := fault.Admit(err); ok {
		return lifecyclePolicy{value: failure.Fault(), canceled: failure.Canceled()}
	}
	// A raw value reaching policy is itself a dependency-contract breach. This
	// fail-closed projection never inspects its wrapping graph.
	return lifecyclePolicy{value: fault.DependencyContractFault()}
}

func (policy lifecyclePolicy) jobTerminal() bool {
	return policy.canceled || policy.value.Valid() && policy.value.Scope() >= fault.ScopeOutputPause
}

func (policy lifecyclePolicy) outputFailure() bool {
	if !policy.value.Valid() {
		return false
	}
	return policy.value.Domain() == fault.DomainOutput || policy.value.Domain() == fault.DomainCheckpoint
}

func (policy lifecyclePolicy) outputRequiresJobPause(capabilities DirectTreeCapabilities) bool {
	if policy.jobTerminal() {
		return true
	}
	if !policy.outputFailure() || policy.value.Scope() != fault.ScopeFileLocal {
		return false
	}
	return !outputCanIsolateFileFailure(capabilities)
}

func (policy lifecyclePolicy) outputCanContinueAfterFileSettlement(
	capabilities DirectTreeCapabilities,
) bool {
	return !policy.canceled && policy.outputFailure() &&
		policy.value.Scope() == fault.ScopeFileLocal && outputCanIsolateFileFailure(capabilities)
}

func outputCanIsolateFileFailure(capabilities DirectTreeCapabilities) bool {
	return capabilities.FileFailureIsolation
}

func (policy lifecyclePolicy) sourceFileLocal() bool {
	return policy.value.Valid() && policy.value.Domain() == fault.DomainSource &&
		policy.value.Scope() == fault.ScopeFileLocal
}

func (policy lifecyclePolicy) sourceDrift() bool {
	return policy.value.SourceChanged()
}

func (policy lifecyclePolicy) invalidatedRevision() bool {
	code, ok := policy.value.SourceCode()
	return ok && code == fault.SourceRevisionInvalidated
}

func (policy lifecyclePolicy) directoryDiscovery() bool {
	return policy.value.Valid() && policy.value.Domain() == fault.DomainCatalog &&
		policy.value.Scope() == fault.ScopeDirectoryLocal
}

func (policy lifecyclePolicy) shouldRetire() bool {
	_, ok := fault.RetirementFor(policy.value)
	return ok
}

func (r *jobRun) traceFileSettlement(plan plannedFile, settlement FileSettlement, failure error) {
	_, itemBlockReason, _ := settlement.ItemBlock()
	r.job.trace(TransferLifecycleTrace{
		Stage: TransferFileSettled, OutputSessionID: r.output.SessionID(), FileID: plan.file,
		FileSelection:   plan.selectionDecision,
		FileSettlement:  settlement.Kind(),
		ItemBlockReason: itemBlockReason,
		Fault:           fault.FaultOf(failure),
		Interruption:    closedInterruption(failure),
		Failed:          failure != nil,
	})
}

func (r *jobRun) acceptTransactionFileSettlement(
	plan plannedFile,
	transaction FileTransaction,
	progress *fileTransferProgress,
	settlement FileSettlement,
) error {
	if err := r.reconcileTransactionCoverage(transaction, progress, settlement); err != nil {
		return err
	}
	// Outcome and publication counters move together before lifecycle emission.
	r.job.progress.acceptFileSettlement(settlement, plan.expectedSize)
	return nil
}

func (r *jobRun) reconcileTransactionCoverage(
	transaction FileTransaction, progress *fileTransferProgress, settlement FileSettlement,
) error {
	if _, hasCheckpoint := settlement.VerifiedProgress(); progress == nil && hasCheckpoint {
		return outputContractFault(nil)
	}
	if progress != nil {
		priorPersisted := progress.persistedBytes
		delta, valid := progress.reconcileSettlement(transaction, settlement)
		if !valid {
			return outputContractFault(nil)
		}
		if delta != 0 {
			r.job.progress.addNewlyVerified(delta)
		}
		retained := uint64(0)
		if checkpoint, ok := settlement.VerifiedProgress(); ok && checkpoint.Retention() == RangesAfterRestart && (settlement.Kind() == FilePaused || settlement.Kind() == FileCollision) {
			retained, _ = rangeSetByteCount(checkpoint.Ranges())
		}
		r.job.progress.replaceRestartReusable(priorPersisted, retained)
		progress.persistedBytes = retained
	}
	return nil
}

// A receipt satisfies this task before opening the current source revision.
// Lookup failures use the same file-local isolation as ordinary file admission.
func (r *jobRun) skipDeliveredFile(ctx context.Context, plan plannedFile) (bool, error) {
	history, ok := r.output.(DeliveryHistory)
	if !ok {
		return false, nil
	}
	delivery, found, err := history.LookupDelivery(ctx, plan.file, plan.materializationRelativePath.String())
	err = normalizeOutputBoundary(ctx, err)
	if err == nil && found && (!delivery.Valid() || delivery.OperationID != r.job.intent.OperationID() || delivery.FileID != plan.file || delivery.MaterializationPath != plan.materializationRelativePath.String()) {
		err = outputContractFault(ErrOutputContract)
	}
	if err != nil {
		return true, r.rejectFileAdmission(ctx, plan, RevisionHandle{}, nil, FailureFileOutput, err)
	}
	if !found {
		return false, nil
	}
	r.job.progress.acceptHistoricalDelivery(delivery, plan.expectedSize)
	r.traceFileLifecycle(TransferDeliverySkipped, plan, nil)
	return true, nil
}
