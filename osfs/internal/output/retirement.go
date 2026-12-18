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
		mode:                 plan.mode,
		persistBeforeRelease: plan.needsDurableRetireIntent(),
		markCleanupPending:   func() { op.markCleanupPendingBestEffort(plan.mode) },
		removeMarker:         removeMarker,
		release:              op.closeScratchResources,
		releaseResult:        op.closeResultResource,
	}
}

func (op *Operation) markCleanupPendingBestEffort(mode retirementMode) {
	if op == nil || op.closed || op.journal == nil {
		return
	}
	if op.journal.meta().cleanupPending() {
		return
	}
	if err := op.journal.recordLifecycle(mode.pendingLifecycle(), AttentionCleanup); err != nil && op.authority != nil {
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
	// mode distinguishes finished-operation scratch retirement from unfinished
	// discard so failed retirement records the right pending lifecycle.
	mode retirementMode
	// persistBeforeRelease records retire_pending on the still-open journal
	// before releasing scratch handles for finished 0-file directory tasks so a
	// deletion failure (such as a locked state.log) never leaves an active
	// journal that offline discard would mistake for a prunable empty root.
	persistBeforeRelease bool
	// markCleanupPending records the pending lifecycle on the open task journal
	// when retirement aborts before ctrlDir is usable (or when persistBeforeRelease
	// requires durable intent upfront), keeping normal file transfers at zero
	// extra journal writes or fsyncs.
	markCleanupPending func()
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
		h.markCleanupPending()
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
		hooks.markCleanupPending()
	}
	if releaseErr := hooks.releaseScratch(); releaseErr != nil {
		markOperationCleanupPending(ctrlDir, opDirName, hooks.mode)
		return false, errors.Join(releaseErr, hooks.releaseResultHandle(), ctrlDir.Close(), dirLock.Close())
	}
	removeErr, closeErr := removeOperationLocked(root, ctrlDir, dirLock, opDirName, hooks.mode, hooks.scratch, hooks.removeMarker)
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
	mode retirementMode,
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
			persistErr := persistCleanupPending(ctrlDir, opDirName, mode, reason)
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

func markOperationCleanupPending(ctrlDir *containerfs.Dir, opDirName string, mode retirementMode) {
	_ = persistCleanupPending(ctrlDir, opDirName, mode, AttentionCleanup)
}

func persistCleanupPending(ctrlDir *containerfs.Dir, opDirName string, mode retirementMode, reason AttentionReason) (result error) {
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
		if err := journal.recordLifecycle(mode.pendingLifecycle(), reason); err != nil {
			return err
		}
	}
	if mode == retireScratchOnly && reason == AttentionUnclaimed && !meta.CleanupOnly {
		return journal.releaseSelectionForReview()
	}
	return nil
}
