package output

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

var errResultDirectoryUnverified = errors.New("osfs: cannot verify reserved directory identity")

type nativeObjectID = containerfs.NativeObjectID

func formatNativeObjectID(key string) nativeObjectID {
	return containerfs.FormatNativeObjectID(key)
}

// The reservation already carries a random ID and a digest binding the task,
// name and authority. Only filesystems with volatile numbers need to put that
// evidence inside the result root itself.
type resultRootIdentity struct {
	Method   rootIdentityMethod `json:"method"`
	NativeID nativeObjectID     `json:"native_id,omitempty"`
}

type rootIdentityMethod string

const (
	rootByNativeID    rootIdentityMethod = "native-id"
	rootByMarker      rootIdentityMethod = "reservation-marker"
	rootByReservation rootIdentityMethod = "reservation-only"
)

func resultIdentityFor(dir *containerfs.Dir) (resultRootIdentity, error) {
	id, err := containerfs.DirPersistentIdentity(dir)
	if err != nil {
		return resultRootIdentity{}, err
	}
	switch id.Kind {
	case containerfs.DirIdentityNativeID:
		return resultRootIdentity{Method: rootByNativeID, NativeID: id.NativeID}, nil
	case containerfs.DirIdentityVolatile:
		return resultRootIdentity{Method: rootByMarker}, nil
	default:
		return resultRootIdentity{Method: rootByReservation}, nil
	}
}

func (id resultRootIdentity) verify(dir *containerfs.Dir, res receivecontract.DestinationReservation) error {
	switch id.Method {
	case rootByNativeID:
		current, err := resultIdentityFor(dir)
		if err != nil || current.Method != rootByNativeID {
			return errors.Join(errResultDirectoryUnverified, err)
		}
		if current.NativeID != id.NativeID {
			return ErrUnsafeNamespace
		}
	case rootByMarker:
		f, err := openResultMarker(dir, res)
		if err != nil {
			return err
		}
		return f.Close()
	case rootByReservation:
		// The no-follow directory open is the strongest evidence available.
	default:
		return errResultDirectoryUnverified
	}
	return nil
}

func resultMarkerName(res receivecontract.DestinationReservation) string {
	return ControlDirName + "." + hex.EncodeToString(res.ID().Bytes()) + ".root"
}

func publishResultMarker(opDir, resultDir *containerfs.Dir, res receivecontract.DestinationReservation) error {
	// Stage privately so a short write or a crash cannot leave a partial
	// credential in the user's tree. Publication never replaces another entry.
	name := resultMarkerName(res)
	f, err := containerfs.OpenChildFile(opDir, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, privateFileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(res.Digest().Bytes()); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	stage := containerfs.NewStagedFile(opDir, name, f)
	return stage.Publish(resultDir, name)
}

func openReadOnlyChild(dir *containerfs.Dir, name string) (*os.File, error) {
	return containerfs.OpenChildFile(dir, name, os.O_RDONLY, 0)
}

func openResultMarker(dir *containerfs.Dir, res receivecontract.DestinationReservation) (*os.File, error) {
	f, err := openReadOnlyChild(dir, resultMarkerName(res))
	if err != nil {
		return nil, err
	}
	digest := res.Digest()
	data, err := io.ReadAll(io.LimitReader(f, int64(len(digest)+1)))
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if !bytes.Equal(data, digest[:]) {
		return nil, errors.Join(ErrUnsafeNamespace, f.Close())
	}
	return f, nil
}

// A marker may have been moved or replaced by the user. Only the exact
// reservation can authorize cleanup outside the operation's private directory.
// removed reports that the verified reservation marker existed in dir and was
// unlinked by this call, proving dir belongs to res.
func removeResultMarker(
	dir *containerfs.Dir,
	res receivecontract.DestinationReservation,
	restoreTime func(*containerfs.Dir, time.Time) error,
) (removed bool, mtimeDenied bool, err error) {
	f, err := openResultMarker(dir, res)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	// The root may already have its final source timestamp.
	modTime, err := dir.ModTime()
	if err != nil {
		return false, false, errors.Join(err, f.Close())
	}
	unlinkErr := containerfs.UnlinkVerifiedFile(dir, resultMarkerName(res), f)
	closeErr := f.Close()
	if unlinkErr != nil {
		if errors.Is(unlinkErr, errStageDisplaced) || errors.Is(unlinkErr, fs.ErrNotExist) {
			return false, false, closeErr
		}
		return false, false, errors.Join(unlinkErr, closeErr)
	}

	// FAT can allow unlink but deny explicit timestamps. Once the marker is
	// gone, retrying cleanup cannot recover the previous directory time.
	restoreErr := restoreTime(dir, modTime)
	if errors.Is(restoreErr, fs.ErrPermission) {
		return true, true, closeErr
	}
	return true, false, errors.Join(restoreErr, closeErr)
}

func hasResultRootReservation(meta taskMeta) bool {
	res, ok := meta.Intent.MaterializationPlan().DestinationReservation()
	return ok && !res.IsZero() && res.EntryKind() == receivecontract.ContainerEntryResultRoot
}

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
) {
	if plan.shouldPrune {
		decision, pruneErr := pruneEmptyResultRoot(ctx, root, meta, marker)
		emitResultRootPruneTrace(sink, [32]byte{}, meta.Intent, decision, pruneErr)
		return
	}
	if plan.hasResultRoot && plan.mode == retireDiscardOutput && plan.hasDelivered {
		emitResultRootPruneTrace(sink, [32]byte{}, meta.Intent, "kept_delivered", nil)
	}
}

func (op *Operation) retirementHooksFor(
	ctx context.Context,
	mode retirementMode,
	root *containerfs.Dir,
	meta taskMeta,
	hasDelivered bool,
	marker *verifiedMarkerRoot,
	restoreTime func(*containerfs.Dir, time.Time) error,
) operationRetirementHooks {
	shouldPrune := mode == retireDiscardOutput && !hasDelivered && hasResultRootReservation(meta)
	hooks := operationRetirementHooks{
		mode:               mode,
		markCleanupPending: func() { op.markCleanupPendingBestEffort(mode) },
		release:            op.closeResources,
	}
	if op.ownsRes && meta.ResultRoot.Method == rootByMarker {
		res, _ := op.intent.MaterializationPlan().DestinationReservation()
		hooks.removeMarker = func() error {
			verified, mtimeDenied, err := prepareMarkerForRetirement(
				root, op.resultDir, res, restoreTime, shouldPrune && root != nil && marker != nil,
			)
			if marker != nil {
				*marker = verified
			} else {
				verified.close()
			}
			if mtimeDenied {
				emitTrace(op.authority.diagnostics, traceEvent{
					component:    "session",
					operation:    "remove_result_marker",
					decision:     "mtime_restore_denied",
					nativeClass:  NativeErrorAccessDenied,
					bindingID:    op.authority.bindingID,
					operationID:  op.intent.OperationID(),
					intentDigest: op.intent.Digest(),
				})
			}
			return err
		}
	}
	if mode == retireDiscardOutput && hasResultRootReservation(meta) {
		hooks.afterRemoved = func() {
			if hasDelivered {
				emitResultRootPruneTrace(op.authority.diagnostics, op.authority.bindingID, op.intent, "kept_delivered", nil)
				return
			}
			decision, err := pruneEmptyResultRoot(ctx, root, meta, marker)
			emitResultRootPruneTrace(op.authority.diagnostics, op.authority.bindingID, op.intent, decision, err)
		}
	}
	return hooks
}

// verifiedMarkerRoot carries a result-root handle whose reservation marker was
// verified and removed at root/<physicalName> while holding dirLock, allowing
// rootByMarker destinations (such as FAT/exFAT/ReFS) to prune safely after
// scratch retirement without ever following a renamed-and-replaced directory.
type verifiedMarkerRoot struct {
	dir         *containerfs.Dir
	unavailable bool
	err         error
}

func (m *verifiedMarkerRoot) close() {
	if m != nil && m.dir != nil {
		_ = m.dir.Close()
		m.dir = nil
	}
}

// prepareMarkerForRetirement removes a rootByMarker reservation file while
// holding dirLock. When keepForPrune is true, it verifies the marker directly
// on root/<physicalName> and keeps that directory handle open for post-scratch
// pruning; if the reserved directory was moved away and replaced, fallbackDir
// still cleans the marker from the moved directory without authorizing pruning
// of the replacement entry.
func prepareMarkerForRetirement(
	root *containerfs.Dir,
	fallbackDir *containerfs.Dir,
	res receivecontract.DestinationReservation,
	restoreTime func(*containerfs.Dir, time.Time) error,
	keepForPrune bool,
) (verifiedMarkerRoot, bool, error) {
	if !keepForPrune {
		if fallbackDir != nil {
			_, mtimeDenied, err := removeResultMarker(fallbackDir, res, restoreTime)
			return verifiedMarkerRoot{}, mtimeDenied, err
		}
		dir, err := containerfs.OpenChildDir(root, res.PhysicalName())
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
			return verifiedMarkerRoot{}, false, nil
		}
		if err != nil {
			return verifiedMarkerRoot{}, false, err
		}
		_, mtimeDenied, err := removeResultMarker(dir, res, restoreTime)
		return verifiedMarkerRoot{}, mtimeDenied, errors.Join(err, dir.Close())
	}

	dir, err := containerfs.OpenChildDir(root, res.PhysicalName())
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		var mtimeDenied bool
		var fbErr error
		if fallbackDir != nil {
			_, mtimeDenied, fbErr = removeResultMarker(fallbackDir, res, restoreTime)
		}
		return verifiedMarkerRoot{unavailable: true}, mtimeDenied, fbErr
	}
	if err != nil {
		return verifiedMarkerRoot{unavailable: true, err: err}, false, err
	}
	removed, mtimeDenied, err := removeResultMarker(dir, res, restoreTime)
	if err != nil {
		return verifiedMarkerRoot{}, mtimeDenied, errors.Join(err, dir.Close())
	}
	if removed {
		return verifiedMarkerRoot{dir: dir}, mtimeDenied, nil
	}
	closeErr := dir.Close()
	if fallbackDir != nil {
		_, fbDenied, fbErr := removeResultMarker(fallbackDir, res, restoreTime)
		return verifiedMarkerRoot{}, mtimeDenied || fbDenied, errors.Join(closeErr, fbErr)
	}
	return verifiedMarkerRoot{}, mtimeDenied, closeErr
}

// pruneEmptyResultRoot removes a discarded operation's verified result root
// while dirLock is still held and the whole tree holds only empty directories.
// Only cryptographically/natively verified roots (rootByNativeID and verified
// rootByMarker) are eligible; rootByReservation relies on a mere name match and
// is never pruned. Cleanup is best effort and never deletes files or links.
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
