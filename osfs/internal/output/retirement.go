package output

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

type retirementMode uint8

const (
	// retireScratchOnly retires a completed or finished operation's private
	// scratch directory while preserving every destination entry, including
	// delivered empty directories.
	retireScratchOnly retirementMode = iota
	// retireDiscardOutput drops an unfinished operation's scratch directory
	// and prunes its verified result root when no files were delivered and
	// the tree holds only empty directories.
	retireDiscardOutput
)

// Retiring private scratch can also mean a selection was abandoned with
// missing targets. Only successful tree finalization proves delivery.
type retirementIntent struct {
	mode  retirementMode
	final transfer.TreeFinalization
}

func (mode retirementMode) pendingLifecycle() string {
	if mode == retireDiscardOutput {
		return journalLifecycleDiscardPending
	}
	return journalLifecycleRetirePending
}

func (mode retirementMode) traceOperation() string {
	if mode == retireDiscardOutput {
		return "discard_operation"
	}
	return "retire_operation"
}

func (h taskHeader) checkpoint() transfer.Checkpoint {
	return transfer.Checkpoint{
		Operation: h.Intent.OperationID(),
		Instance:  h.Intent.ShareInstance(),
		Scope:     h.RecoveryScope,
	}
}

// DiscardMatching never materializes a missing destination or consumes an
// admission reservation. A caller's live operation has its own settlement.
func (a *Authority) DiscardMatching(ctx context.Context, match transfer.RecoveryMatch, report func(transfer.CheckpointDiscard)) error {
	if a == nil || ctx == nil || match == nil || report == nil {
		return transfer.ErrInvalidOutputBinding
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.stage == stageConstructed {
		return transfer.ErrInvalidOutputBinding
	}
	if a.root == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	candidates, err := a.matchingCheckpointsLocked(ctx, match)
	if err != nil {
		return DiagnoseFailure(FailureLookup, err)
	}
	for _, checkpoint := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		report(a.discardCheckpointLocked(ctx, checkpoint, match))
	}
	return nil
}

func (a *Authority) matchingCheckpointsLocked(ctx context.Context, match transfer.RecoveryMatch) (candidates []transfer.Checkpoint, err error) {
	lock, err := containerfs.AcquireDirLock(a.root)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	dir, err := containerfs.OpenChildDir(a.root, ControlDirName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	err = a.scanOperationHeadersLocked(ctx, dir, "discard_matching", FailureLookup, func(header taskHeader) {
		checkpoint := header.checkpoint()
		if a.operation != nil && a.operation.intent.OperationID() == checkpoint.Operation {
			return
		}
		if match(checkpoint) {
			candidates = append(candidates, checkpoint)
		}
	})
	return candidates, err
}

func (a *Authority) discardCheckpointLocked(ctx context.Context, checkpoint transfer.Checkpoint, match transfer.RecoveryMatch) (result transfer.CheckpointDiscard) {
	result.Checkpoint = checkpoint
	// Each lease borrows the bound root under a.mu. Reuse normal journal,
	// reservation and retirement checks without changing the caller's stage,
	// or resolving the user's path again after a directory replacement.
	lease := &Authority{
		root: a.root, bindingID: a.bindingID, diagnostics: a.diagnostics,
		now: a.now, openJournal: a.openJournal, stage: stageReady,
	}
	claimed, early, err := lease.claimByIDUnderDirLock(ctx, checkpoint.Operation)
	switch {
	case err != nil:
		result.Disposition, result.Err = transfer.CheckpointFailed, DiagnoseFailure(FailureLookup, err)
		return result
	case early.kind == LookupAlreadyRunning:
		result.Disposition = transfer.CheckpointBusy
		return result
	case early.kind != 0:
		result.Disposition = transfer.CheckpointUnverified
		return result
	}

	// Verify the locked identity before replay can repair or compact a journal.
	matches := func(header taskHeader) bool {
		return header.Intent.OperationID() == checkpoint.Operation && header.Intent.ShareInstance() == checkpoint.Instance && match(header.checkpoint())
	}
	header, err := readVerifiedJournalHeader(claimed.opDir, claimed.opID)
	if err != nil || !matches(header) || ctx.Err() != nil {
		result.Disposition = transfer.CheckpointUnverified
		result.Err = DiagnoseFailure(FailureLookup, errors.Join(err, ctx.Err(), claimed.taskLock.Close(), claimed.opDir.Close()))
		return result
	}
	lookup, err := lease.reopenClaimedLocked(ctx, claimed, matches, true)
	if err != nil {
		result.Disposition, result.Err = transfer.CheckpointFailed, err
		return result
	}
	op := lookup.Operation()
	if op == nil {
		result.Disposition = transfer.CheckpointUnverified
		return result
	}
	result.Scope = op.RecoveryScope()
	result.Err = op.Discard(ctx)
	switch op.Retirement() {
	case OperationRetired:
		result.Disposition = transfer.CheckpointRemoved
	case OperationCleanupPending, OperationCleanupReview:
		result.Disposition = transfer.CheckpointCleanupPending
	default:
		// Cancellation before retirement leaves the lease intact.
		result.Disposition = transfer.CheckpointFailed
		result.Err = errors.Join(result.Err, DiagnoseFailure(FailureClose, op.closeResources()))
	}
	return result
}

// Discard retires the operation and drops its unfinished output, including a
// verified result root that delivered no files and holds only empty directories.
func (op *Operation) Discard(ctx context.Context) error {
	return op.retire(ctx, retireDiscardOutput)
}

// Retire removes only a finished operation's private scratch directory; every
// destination entry, including published empty directories, stays.
func (op *Operation) Retire(ctx context.Context) error {
	return op.retire(ctx, retireScratchOnly)
}

func (op *Operation) retire(ctx context.Context, mode retirementMode) error {
	if op == nil || op.authority == nil || ctx == nil {
		return transfer.ErrInvalidOutputBinding
	}
	a := op.authority
	a.mu.Lock()
	if a.closed || a.operation != op || op.closed || op.completed || op.opened || a.root == nil {
		a.mu.Unlock()
		return transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		return err
	}
	// Detach the operation and stop this authority from starting new work while
	// leaving a.root owned by Authority.Close, matching Session.FinalizeTree.
	a.operation = nil
	a.admission = nil
	root := a.root
	a.stage = stageStopped
	opDirName := op.opDirName
	var (
		meta         taskMeta
		hasDelivered bool
	)
	if op.journal != nil {
		meta, hasDelivered = op.journal.retirementSnapshot()
	}
	a.mu.Unlock()

	plan := newDiscardPrunePlan(mode, meta, hasDelivered)
	var marker verifiedMarkerRoot
	defer marker.close()
	// Acquire the directory lock before closing op so task.lock is never
	// released ahead of directory removal; release dirLock before any
	// best-effort empty result-root traversal so per-task walks never block
	// unrelated tasks sharing the destination container.
	hooks := op.buildRetirementHooks(plan, op.markerRemover(root, meta, plan.shouldPrune(), &marker, containerfs.SetDirModifiedTime))
	retired, retireErr := retireControlDir(root, opDirName, hooks)
	op.recordRetirement(retired, retireErr)
	if retired {
		plan.executePostRemoval(ctx, root, meta, &marker, a.diagnostics, a.bindingID)
	}
	if retireErr != nil {
		nativeClass, _ := ClassifyNativeError(retireErr)
		emitTrace(a.diagnostics, traceEvent{
			component:    "session",
			operation:    mode.traceOperation(),
			decision:     retirementFailureDecision(retired),
			failed:       true,
			failureStage: FailureClose,
			nativeClass:  nativeClass,
			bindingID:    a.bindingID,
			operationID:  op.intent.OperationID(),
			intentDigest: op.intent.Digest(),
		})
		return wrapRetirementFailure(retireErr)
	}
	return nil
}

func (op *Operation) recordRetirement(retired bool, err error) OperationRetirement {
	state := OperationCleanupPending
	switch {
	case retired:
		state = OperationRetired
	case cleanupAttention(err) == AttentionUnclaimed:
		state = OperationCleanupReview
	}
	op.authority.mu.Lock()
	op.retirement = state
	op.authority.mu.Unlock()
	return state
}

func retirementFailureDecision(retired bool) string {
	if retired {
		return "close_failed"
	}
	return "cleanup_pending"
}

func (op *Operation) retirementHooks() operationRetirementHooks {
	return op.retirementHooksWith(containerfs.SetDirModifiedTime)
}

func (op *Operation) retirementHooksWith(restoreTime func(*containerfs.Dir, time.Time) error) operationRetirementHooks {
	var (
		meta         taskMeta
		hasDelivered bool
	)
	if op.journal != nil {
		meta, hasDelivered = op.journal.retirementSnapshot()
	}
	plan := newDiscardPrunePlan(retireScratchOnly, meta, hasDelivered)
	return op.buildRetirementHooks(plan, op.markerRemover(nil, meta, false, nil, restoreTime))
}

func (op *Operation) buildRetirementHooks(plan discardPrunePlan, removeMarker func() error) operationRetirementHooks {
	var scratch scratchCleanup
	if op.journal != nil {
		op.journal.mu.Lock()
		scratch = planScratchCleanup(op.opDir, op.journal.state, op.authority.diagnostics)
		op.journal.mu.Unlock()
	}
	return operationRetirementHooks{
		scratch:              scratch,
		intent:               retirementIntent{mode: plan.mode},
		persistBeforeRelease: plan.needsDurableRetireIntent(),
		markCleanupPending:   op.markCleanupPendingBestEffort,
		removeMarker:         removeMarker,
		release:              op.closeScratchResources,
		releaseResult:        op.closeResultResource,
	}
}

func (op *Operation) markCleanupPendingBestEffort(intent retirementIntent) {
	if op == nil || op.closed || op.journal == nil {
		return
	}
	if op.journal.meta().cleanupPending() {
		return
	}
	if err := op.journal.recordCleanup(intent, AttentionCleanup); err != nil && op.authority != nil {
		nativeClass, _ := ClassifyNativeError(err)
		emitTrace(op.authority.diagnostics, traceEvent{
			component:    "session",
			operation:    "mark_cleanup_pending",
			decision:     "failed",
			failed:       true,
			failureStage: FailureDurability,
			nativeClass:  nativeClass,
			bindingID:    op.authority.bindingID,
			operationID:  op.intent.OperationID(),
			intentDigest: op.intent.Digest(),
		})
	}
}

// operationRetirementHooks coordinates releasing an active operation's open
// handles during retireControlDir while ensuring failed retirement attempts
// durably mark cleanup_pending before task.lock is released.
type operationRetirementHooks struct {
	scratch scratchCleanup
	intent  retirementIntent
	// persistBeforeRelease records retire_pending on the still-open journal
	// before releasing scratch handles for finished 0-file directory tasks so a
	// deletion failure (such as a locked state.log) never leaves an active
	// journal that offline discard would mistake for a prunable empty root.
	persistBeforeRelease bool
	// markCleanupPending records the pending lifecycle on the open task journal
	// when retirement aborts before ctrlDir is usable (or when persistBeforeRelease
	// requires durable intent upfront), keeping normal file transfers at zero
	// extra journal writes or fsyncs.
	markCleanupPending func(retirementIntent)
	// removeMarker runs after staging files are gone and right before state.log
	// is unlinked while the result directory handle (if any) is still open.
	removeMarker func() error
	// release closes the operation's scratch handles (journal, task.lock, opDir).
	release func() error
	// releaseResult closes the operation's reserved result directory handle
	// after removeMarker and scratch removal finish.
	releaseResult func() error
}

func (h operationRetirementHooks) cleanupMarker() error {
	if h.removeMarker == nil {
		return nil
	}
	return h.removeMarker()
}

func (h operationRetirementHooks) releaseScratch() error {
	if h.release == nil {
		return nil
	}
	return h.release()
}

func (h operationRetirementHooks) releaseResultHandle() error {
	if h.releaseResult == nil {
		return nil
	}
	return h.releaseResult()
}

func (h operationRetirementHooks) releaseAll() error {
	return errors.Join(h.releaseScratch(), h.releaseResultHandle())
}

func (h operationRetirementHooks) abortBeforeRemove() error {
	if h.markCleanupPending != nil {
		h.markCleanupPending(h.intent)
	}
	return h.releaseAll()
}

// retireControlDir deletes one completed or discarded operation directory and
// removes .windshare-tmp altogether when no other operations remain. It reports
// retired == true once task controls are gone (foreign entries may remain), even if
// closing the control directory or directory lock handles subsequently fails.
//
// When hooks.release is non-nil, it runs after acquiring the directory lock and
// before removing opDirName so an active owner can release task.lock and open
// scratch handles (required on Windows before directory deletion) without
// exposing a gap where another instance can reopen opDirName. Acquiring the
// blocking directory lock while holding task.lock is deadlock-free because
// every task.lock acquisition in this package is non-blocking.
//
// If retirement aborts before ctrlDir is usable (for example because Windows
// temporarily locks .windshare-tmp), hooks.markCleanupPending writes the
// pending lifecycle through the still-open journal handle before releasing
// task.lock so recovery never misclassifies the stopped operation as resumable.
func retireControlDir(root *containerfs.Dir, opDirName string, hooks operationRetirementHooks) (bool, error) {
	return retireControlDirWith(root, opDirName, hooks, containerfs.AcquireDirLock, containerfs.OpenChildDir)
}

func retireControlDirWith(
	root *containerfs.Dir,
	opDirName string,
	hooks operationRetirementHooks,
	lockDir func(*containerfs.Dir) (*containerfs.DirLock, error),
	openCtrl func(*containerfs.Dir, string) (*containerfs.Dir, error),
) (bool, error) {
	dirLock, lockErr := lockDir(root)
	if lockErr != nil {
		return false, errors.Join(lockErr, hooks.abortBeforeRemove())
	}
	ctrlDir, err := openCtrl(root, ControlDirName)
	if errors.Is(err, fs.ErrNotExist) {
		markerErr := hooks.cleanupMarker()
		releaseErr := hooks.releaseAll()
		return true, errors.Join(markerErr, releaseErr, dirLock.Close())
	}
	if err != nil {
		return false, errors.Join(err, hooks.abortBeforeRemove(), dirLock.Close())
	}
	if hooks.persistBeforeRelease && hooks.markCleanupPending != nil {
		hooks.markCleanupPending(hooks.intent)
	}
	if releaseErr := hooks.releaseScratch(); releaseErr != nil {
		_ = persistCleanupPending(ctrlDir, opDirName, hooks.intent, AttentionCleanup)
		return false, errors.Join(releaseErr, hooks.releaseResultHandle(), ctrlDir.Close(), dirLock.Close())
	}
	removeErr, closeErr := removeOperationLocked(root, ctrlDir, dirLock, opDirName, hooks.intent, hooks.scratch, hooks.removeMarker)
	resultCloseErr := hooks.releaseResultHandle()
	if removeErr != nil {
		return false, errors.Join(removeErr, resultCloseErr, closeErr)
	}
	return true, errors.Join(resultCloseErr, closeErr)
}

// removeOperationLocked retires task-owned entries under the directory lock,
// removes .windshare-tmp while still holding dirLock when no other operations
// remain, and always closes ctrlDir before releasing dirLock.
func removeOperationLocked(
	root, ctrlDir *containerfs.Dir,
	dirLock *containerfs.DirLock,
	opDirName string,
	intent retirementIntent,
	scratch scratchCleanup,
	beforeJournal func() error,
) (removeErr, closeErr error) {
	removeErr = scratch.retire(ctrlDir, opDirName, beforeJournal)
	if removeErr != nil {
		// Record cleanup-pending only on the failure path so normal completion
		// and discard pay zero extra journal writes or fsyncs, while subsequent
		// list/reopen calls see that retirement already started.
		if !errors.Is(removeErr, ErrOperationChanged) {
			reason := cleanupAttention(removeErr)
			persistErr := persistCleanupPending(ctrlDir, opDirName, intent, reason)
			removeErr = errors.Join(removeErr, persistErr)
		}
		return removeErr, errors.Join(ctrlDir.Close(), dirLock.Close())
	}
	names, listErr := containerfs.ReadDirNames(ctrlDir)
	empty := listErr == nil
	for _, name := range names {
		if name != authorityIDFile {
			empty = false
			break
		}
	}
	if empty {
		// Close ctrlDir before unlinking .windshare-tmp (required on Windows)
		// while keeping dirLock held across removal so concurrent receivers
		// never observe a half-removed control directory.
		if !scratch.meta.Intent.IsZero() {
			res, _ := scratch.meta.Intent.MaterializationPlan().DestinationReservation()
			_, _ = removeMatchingFile(ctrlDir, authorityIDFile, res.AuthorityRef().Bytes())
		} else {
			removeOrphanAuthorityRef(ctrlDir)
		}
		ctrlCloseErr := ctrlDir.Close()
		_ = containerfs.RemoveEmptyChildDir(root, ControlDirName)
		return nil, errors.Join(ctrlCloseErr, dirLock.Close())
	}
	return nil, errors.Join(ctrlDir.Close(), dirLock.Close())
}

func persistCleanupPending(ctrlDir *containerfs.Dir, opDirName string, intent retirementIntent, reason AttentionReason) (result error) {
	opID, ok := isValidOpDirName(opDirName)
	if !ok {
		return ErrOperationChanged
	}
	opDir, err := containerfs.OpenChildDir(ctrlDir, opDirName)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, opDir.Close()) }()
	journal, err := openTaskJournal(opDir, opID, nil)
	if err != nil {
		// An empty directory after a failed rmdir is already retryable without a log.
		if errors.Is(err, fs.ErrNotExist) && reason != AttentionUnclaimed {
			return nil
		}
		return err
	}
	defer func() { result = errors.Join(result, journal.close()) }()
	meta := journal.meta()
	if !meta.cleanupPending() || meta.Attention != reason {
		if err := journal.recordCleanup(intent, reason); err != nil {
			return err
		}
	}
	if intent.mode == retireScratchOnly && reason == AttentionUnclaimed && !meta.CleanupOnly {
		return journal.releaseSelectionForReview()
	}
	return nil
}
