package output

import (
	"context"
	"errors"
	"io/fs"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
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

func hasResultRootReservation(meta taskMeta) bool {
	res, ok := meta.Intent.MaterializationPlan().DestinationReservation()
	return ok && !res.IsZero() && res.EntryKind() == receivecontract.ContainerEntryResultRoot
}

type discardPrunePlan struct {
	mode          retirementMode
	hasResultRoot bool
	hasDelivered  bool
	shouldPrune   bool
}

// planOfflineDiscard derives retirement mode and result-root pruning eligibility
// from a persisted journal state. Completed or finished operations marked
// retire_pending keep their delivered empty directories, and operations that
// delivered any file short-circuit without scanning the destination.
func planOfflineDiscard(state journalState, readErr error) discardPrunePlan {
	if readErr != nil || !state.hasMeta {
		return discardPrunePlan{mode: retireDiscardOutput}
	}
	mode := retireDiscardOutput
	if state.meta.preservesResultRoot() {
		mode = retireScratchOnly
	}
	hasResultRoot := hasResultRootReservation(state.meta)
	hasDelivered := len(state.delivered) > 0
	return discardPrunePlan{
		mode:          mode,
		hasResultRoot: hasResultRoot,
		hasDelivered:  hasDelivered,
		shouldPrune:   hasResultRoot && mode == retireDiscardOutput && !hasDelivered,
	}
}

func (plan discardPrunePlan) executePostRemoval(
	ctx context.Context,
	root *containerfs.Dir,
	meta taskMeta,
	marker *verifiedMarkerRoot,
	sink diagnostics.Sink,
	bindingID [32]byte,
) {
	if plan.shouldPrune {
		decision, pruneErr := pruneEmptyResultRoot(ctx, root, meta, marker)
		emitResultRootPruneTrace(sink, bindingID, meta.Intent, decision, pruneErr)
		return
	}
	if plan.hasResultRoot && plan.mode == retireDiscardOutput && plan.hasDelivered {
		emitResultRootPruneTrace(sink, bindingID, meta.Intent, "kept_delivered", nil)
	}
}

// pruneEmptyResultRoot removes a discarded operation's verified result root
// after scratch retirement and dirLock release when the whole tree holds only
// empty directories. Only natively or marker-verified roots (rootByNativeID
// and verified rootByMarker) are eligible; rootByReservation relies on a mere
// name match and is never pruned. Cleanup is best effort and never deletes
// files or links.
func pruneEmptyResultRoot(
	ctx context.Context,
	root *containerfs.Dir,
	meta taskMeta,
	marker *verifiedMarkerRoot,
) (string, error) {
	defer marker.close()
	res, ok := meta.Intent.MaterializationPlan().DestinationReservation()
	if root == nil || !ok || res.IsZero() || res.EntryKind() != receivecontract.ContainerEntryResultRoot {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "kept_canceled", err
	}
	var dir *containerfs.Dir
	switch meta.ResultRoot.Method {
	case rootByNativeID:
		opened, err := containerfs.OpenChildDir(root, res.PhysicalName())
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
			return "kept_unavailable", nil
		}
		if err != nil {
			return "kept_unavailable", err
		}
		if meta.ResultRoot.verify(opened, res) != nil {
			_ = opened.Close()
			return "kept_identity_mismatch", nil
		}
		dir = opened
	case rootByMarker:
		if marker == nil || marker.dir == nil {
			if marker != nil && marker.unavailable {
				return "kept_unavailable", marker.err
			}
			return "kept_identity_mismatch", nil
		}
		dir = marker.dir
		marker.dir = nil
	default:
		// Align with store.go:canRecheckDestination: never mutate a destination
		// directory on a mere name match without persistent or marker identity.
		return "skipped_unverified_identity", nil
	}

	empty, walkErr := walkEmptyDirectories(ctx, dir, 0, false)
	if walkErr != nil {
		closeErr := dir.Close()
		if ctx.Err() != nil {
			return "kept_canceled", errors.Join(walkErr, closeErr)
		}
		return "kept_unavailable", errors.Join(walkErr, closeErr)
	}
	if !empty {
		return "kept_entries", dir.Close()
	}
	removedSubdirs, removeErr := walkEmptyDirectories(ctx, dir, 0, true)
	closeErr := dir.Close()
	if removeErr != nil || !removedSubdirs || closeErr != nil {
		return "kept_partial", errors.Join(removeErr, closeErr)
	}
	if err := containerfs.RemoveEmptyChildDir(root, res.PhysicalName()); err != nil {
		return "kept_partial", err
	}
	return "removed", nil
}

func emitResultRootPruneTrace(
	sink diagnostics.Sink,
	bindingID [32]byte,
	intent transfer.ReceiveIntent,
	decision string,
	err error,
) {
	if decision == "" {
		return
	}
	ev := traceEvent{
		component: "session", operation: "prune_result_root", decision: decision,
		bindingID: bindingID, operationID: intent.OperationID(), intentDigest: intent.Digest(),
	}
	if err != nil {
		ev.failed, ev.failureStage = true, FailureClose
		ev.nativeClass, _ = ClassifyNativeError(err)
	}
	emitTrace(sink, ev)
}

// walkEmptyDirectories reports whether dir contains only directories, each of
// which recursively does too, up to catalog.MaxPathDepth. With remove set, it
// removes every such subdirectory deepest-first via RemoveEmptyChildDir, which
// refuses non-empty entries, regular files, and symlinks/reparse points.
func walkEmptyDirectories(ctx context.Context, dir *containerfs.Dir, depth int, remove bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if depth > catalog.MaxPathDepth {
		return false, nil
	}
	names, err := containerfs.ReadDirNames(dir)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		kind, _, err := containerfs.LstatChild(dir, name)
		if err != nil {
			return false, err
		}
		if kind != containerfs.EntryDirectory {
			return false, nil
		}
		child, err := containerfs.OpenChildDir(dir, name)
		if err != nil {
			if errors.Is(err, ErrUnsafeNamespace) {
				return false, nil
			}
			return false, err
		}
		empty, walkErr := walkEmptyDirectories(ctx, child, depth+1, remove)
		closeErr := child.Close()
		if walkErr != nil {
			return false, errors.Join(walkErr, closeErr)
		}
		if closeErr != nil {
			return false, closeErr
		}
		if !empty {
			return false, nil
		}
		if remove {
			if err := containerfs.RemoveEmptyChildDir(dir, name); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}
