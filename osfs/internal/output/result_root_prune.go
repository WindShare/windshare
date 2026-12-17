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

// maxPruneVisitedDirs bounds best-effort empty result-root traversal so
// pathological empty directory trees cannot stall callers with long-lived
// contexts (such as desktop discard or redownload) indefinitely.
const maxPruneVisitedDirs = 4096

type emptyWalkStatus uint8

const (
	emptyWalkClean emptyWalkStatus = iota
	emptyWalkNonEmpty
	emptyWalkLimitExceeded
)

func hasResultRootReservation(meta taskMeta) bool {
	res, ok := meta.Intent.MaterializationPlan().DestinationReservation()
	return ok && !res.IsZero() && res.EntryKind() == receivecontract.ContainerEntryResultRoot
}

type discardPrunePlan struct {
	mode          retirementMode
	hasResultRoot bool
	hasDelivered  bool
}

func newDiscardPrunePlan(mode retirementMode, meta taskMeta, hasDelivered bool) discardPrunePlan {
	return discardPrunePlan{
		mode:          mode,
		hasResultRoot: hasResultRootReservation(meta),
		hasDelivered:  hasDelivered,
	}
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
	return newDiscardPrunePlan(mode, state.meta, len(state.delivered) > 0)
}

func (plan discardPrunePlan) shouldPrune() bool {
	return plan.hasResultRoot && plan.mode == retireDiscardOutput && !plan.hasDelivered
}

// needsDurableRetireIntent reports a finished directory operation that
// delivered zero files (empty directories only). Recording retire_pending
// before releasing the journal prevents a subsequent offline discard retry from
// mistaking a deletion failure for a prunable unfinished root.
func (plan discardPrunePlan) needsDurableRetireIntent() bool {
	return plan.hasResultRoot && plan.mode == retireScratchOnly && !plan.hasDelivered
}

func (plan discardPrunePlan) executePostRemoval(
	ctx context.Context,
	root *containerfs.Dir,
	meta taskMeta,
	marker *verifiedMarkerRoot,
	sink diagnostics.Sink,
	bindingID [32]byte,
) {
	if plan.shouldPrune() {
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
	return pruneEmptyResultRootWithLimit(ctx, root, meta, marker, maxPruneVisitedDirs)
}

func pruneEmptyResultRootWithLimit(
	ctx context.Context,
	root *containerfs.Dir,
	meta taskMeta,
	marker *verifiedMarkerRoot,
	maxDirs int,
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
		if errors.Is(err, fs.ErrNotExist) {
			return "already_absent", nil
		}
		if errors.Is(err, ErrUnsafeNamespace) {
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
		if marker == nil {
			return "kept_identity_mismatch", nil
		}
		switch marker.state {
		case markerRootVerified:
			if marker.dir == nil {
				return "kept_identity_mismatch", nil
			}
			dir = marker.dir
			marker.dir = nil
		case markerRootAbsent:
			return "already_absent", nil
		case markerRootUnavailable:
			return "kept_unavailable", marker.err
		default:
			return "kept_identity_mismatch", nil
		}
	default:
		// Align with store.go:canRecheckDestination: never mutate a destination
		// directory on a mere name match without persistent or marker identity.
		return "skipped_unverified_identity", nil
	}

	visited := 0
	status, walkErr := walkEmptyDirectories(ctx, dir, 0, maxDirs, &visited, false)
	if walkErr != nil {
		closeErr := dir.Close()
		if ctx.Err() != nil {
			return "kept_canceled", errors.Join(walkErr, closeErr)
		}
		return "kept_unavailable", errors.Join(walkErr, closeErr)
	}
	if status == emptyWalkLimitExceeded {
		return "kept_limit", dir.Close()
	}
	if status != emptyWalkClean {
		return "kept_entries", dir.Close()
	}
	visited = 0
	status, removeErr := walkEmptyDirectories(ctx, dir, 0, maxDirs, &visited, true)
	closeErr := dir.Close()
	if removeErr != nil || status != emptyWalkClean || closeErr != nil {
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
// which recursively does too, up to catalog.MaxPathDepth and maxDirs visited
// directories. With remove set, it removes every such subdirectory
// deepest-first via RemoveEmptyChildDir, which refuses non-empty entries,
// regular files, and symlinks/reparse points.
func walkEmptyDirectories(
	ctx context.Context,
	dir *containerfs.Dir,
	depth int,
	maxDirs int,
	visited *int,
	remove bool,
) (emptyWalkStatus, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if depth > catalog.MaxPathDepth || *visited >= maxDirs {
		return emptyWalkLimitExceeded, nil
	}
	*visited++
	names, err := containerfs.ReadDirNames(dir)
	if err != nil {
		return 0, err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		// OpenChildDir uses O_DIRECTORY|O_NOFOLLOW on Unix and
		// FILE_DIRECTORY_FILE + reparse verification on Windows, rejecting
		// regular files, symlinks, junctions, and special entries directly
		// without an extra LstatChild syscall per entry.
		child, err := containerfs.OpenChildDir(dir, name)
		if err != nil {
			if errors.Is(err, ErrUnsafeNamespace) || errors.Is(err, ErrNameRejected) {
				return emptyWalkNonEmpty, nil
			}
			return 0, err
		}
		status, walkErr := walkEmptyDirectories(ctx, child, depth+1, maxDirs, visited, remove)
		closeErr := child.Close()
		if walkErr != nil {
			return 0, errors.Join(walkErr, closeErr)
		}
		if closeErr != nil {
			return 0, closeErr
		}
		if status != emptyWalkClean {
			return status, nil
		}
		if remove {
			if err := containerfs.RemoveEmptyChildDir(dir, name); err != nil {
				return 0, err
			}
		}
	}
	return emptyWalkClean, nil
}
