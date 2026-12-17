package output

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

type RecoveryListStatus uint8

const (
	RecoveryListReady RecoveryListStatus = iota + 1
	RecoveryListNeedsAttention
)

const initialStateGeneration uint64 = 1

type RecoveryOperationState uint8

const (
	RecoveryOperationIncomplete RecoveryOperationState = iota + 1
	RecoveryOperationResumable
	RecoveryOperationCleanupPending
	RecoveryOperationNeedsAttention
	RecoveryOperationDiscarded
)

type RecoveryItemState uint8

const (
	RecoveryItemIncomplete RecoveryItemState = iota + 1
	RecoveryItemResumable
	RecoveryItemPublished
	RecoveryItemFailed
	RecoveryItemBlocked
)

type RecoveryItemBlockReason uint8

const (
	RecoveryItemBlockNone RecoveryItemBlockReason = iota
	RecoveryItemBlockPublicationUnknown
	RecoveryItemBlockCheckpointInvalid
	RecoveryItemBlockOwnedObjectUnknown
	RecoveryItemBlockRevisionConflict
)

type RecoveryItem struct {
	canonicalPath string
	reference     string
	state         RecoveryItemState
	blockReason   RecoveryItemBlockReason
}

func (i RecoveryItem) CanonicalPath() string                { return i.canonicalPath }
func (i RecoveryItem) Reference() string                    { return i.reference }
func (i RecoveryItem) State() RecoveryItemState             { return i.state }
func (i RecoveryItem) BlockReason() RecoveryItemBlockReason { return i.blockReason }

type RecoveryEntryKind uint8

const (
	RecoveryEntryKindUnknown RecoveryEntryKind = iota
	RecoveryEntryKindSingleFile
	RecoveryEntryKindResultRoot
)

type RecoverySummary struct {
	valid             bool
	operationID       receivecontract.OperationID
	intentDigest      transfer.ReceiveIntentDigest
	shareInstance     catalog.ShareInstance
	destinationName   string
	physicalName      string
	entryKind         RecoveryEntryKind
	selection         *transfer.SelectionRules
	publishedFiles    uint64
	publishedBytes    uint64
	partialFiles      uint64
	stagedBytes       uint64
	partialTotalBytes uint64
	stateGeneration   uint64
	state             RecoveryOperationState
	attention         AttentionReason
	busy              bool
	items             []RecoveryItem
}

func (s RecoverySummary) Valid() bool                                       { return s.valid }
func (s RecoverySummary) OperationID() receivecontract.OperationID          { return s.operationID }
func (s RecoverySummary) ReceiveIntentDigest() transfer.ReceiveIntentDigest { return s.intentDigest }
func (s RecoverySummary) ShareInstance() catalog.ShareInstance              { return s.shareInstance }
func (s RecoverySummary) DestinationName() string                           { return s.destinationName }
func (s RecoverySummary) PhysicalName() string                              { return s.physicalName }
func (s RecoverySummary) EntryKind() RecoveryEntryKind                      { return s.entryKind }
func (s RecoverySummary) SelectionRules() (transfer.SelectionRules, bool) {
	if s.selection == nil {
		return transfer.SelectionRules{}, false
	}
	return *s.selection, true
}
func (s RecoverySummary) PublishedFiles() uint64                { return s.publishedFiles }
func (s RecoverySummary) PublishedBytes() uint64                { return s.publishedBytes }
func (s RecoverySummary) PartialFiles() uint64                  { return s.partialFiles }
func (s RecoverySummary) StagedBytes() uint64                   { return s.stagedBytes }
func (s RecoverySummary) PartialTotalBytes() uint64             { return s.partialTotalBytes }
func (s RecoverySummary) StateGeneration() uint64               { return s.stateGeneration }
func (s RecoverySummary) State() RecoveryOperationState         { return s.state }
func (s RecoverySummary) NeedsAttentionReason() AttentionReason { return s.attention }
func (s RecoverySummary) Busy() bool                            { return s.busy }
func (s RecoverySummary) Items() []RecoveryItem                 { return slices.Clone(s.items) }

type RecoveryInventory struct {
	status         RecoveryListStatus
	summaries      []RecoverySummary
	unknownEntries bool
}

func (inv RecoveryInventory) Status() RecoveryListStatus   { return inv.status }
func (inv RecoveryInventory) Summaries() []RecoverySummary { return slices.Clone(inv.summaries) }
func (inv RecoveryInventory) UnknownEntries() bool         { return inv.unknownEntries }

// ListOperations inspects retained native operations under <rootPath>/.windshare-tmp
// without creating or modifying anything when no control directory exists.
func ListOperations(ctx context.Context, rootPath string) (RecoveryInventory, error) {
	if ctx == nil {
		return RecoveryInventory{}, ErrInvalidContract
	}
	if err := ctx.Err(); err != nil {
		return RecoveryInventory{}, err
	}
	if rootPath == "" || !filepath.IsAbs(rootPath) {
		return RecoveryInventory{}, transfer.ErrInvalidOutputBinding
	}
	root, err := containerfs.OpenExistingContainer(filepath.Clean(rootPath))
	if err != nil {
		return RecoveryInventory{}, diagnoseDestinationBindingFailure(bindingStepOpenContainer, err)
	}
	defer root.Close()

	dirLock, err := containerfs.AcquireDirLock(root)
	if err != nil {
		return RecoveryInventory{}, DiagnoseFailure(FailureInventory, err)
	}
	defer dirLock.Close()

	ctrlDir, err := containerfs.OpenChildDir(root, ControlDirName)
	if errors.Is(err, fs.ErrNotExist) {
		return RecoveryInventory{status: RecoveryListReady}, nil
	}
	if err != nil {
		if errors.Is(err, ErrUnsafeNamespace) {
			return RecoveryInventory{}, DiagnoseFailure(FailureDestinationBinding, err)
		}
		return RecoveryInventory{}, DiagnoseFailure(FailureInventory, err)
	}
	defer ctrlDir.Close()

	names, err := containerfs.ReadDirNames(ctrlDir)
	if err != nil {
		return RecoveryInventory{}, DiagnoseFailure(FailureInventory, err)
	}
	sort.Strings(names)

	var summaries []RecoverySummary
	unknownEntries := false
	for _, name := range names {
		if name == authorityIDFile {
			continue
		}
		opID, ok := isValidOpDirName(name)
		if !ok {
			unknownEntries = true
			continue
		}
		opDir, err := containerfs.OpenChildDir(ctrlDir, name)
		if err != nil {
			unknownEntries = true
			continue
		}
		summary, ok := inspectOperationDir(root, opID, opDir)
		_ = opDir.Close()
		if !ok {
			unknownEntries = true
			continue
		}
		summaries = append(summaries, summary)
	}

	status := RecoveryListReady
	if unknownEntries {
		status = RecoveryListNeedsAttention
	} else {
		for _, s := range summaries {
			if s.state == RecoveryOperationNeedsAttention {
				status = RecoveryListNeedsAttention
				break
			}
		}
	}
	return RecoveryInventory{
		status:         status,
		summaries:      summaries,
		unknownEntries: unknownEntries,
	}, nil
}

func inspectOperationDir(root *containerfs.Dir, opID receivecontract.OperationID, opDir *containerfs.Dir) (RecoverySummary, bool) {
	lock, _, lockErr := containerfs.AcquireLockFile(opDir, taskLockFileName, true)
	if lockErr != nil && !errors.Is(lockErr, fs.ErrNotExist) {
		// Without proving task.lock is idle (or absent under dirLock), another
		// writer may still be mutating or compacting state.log, or the lease
		// itself is unsafe/unreadable. Inspect only the immutable header and
		// omit checkpoint details so recovery never misreports an unverified lease.
		header, err := readVerifiedJournalHeader(opDir, opID)
		if err != nil {
			return RecoverySummary{}, false
		}
		if errors.Is(lockErr, ErrNamespaceLockBusy) {
			summary := RecoverySummary{
				valid:           true,
				operationID:     opID,
				intentDigest:    header.Intent.Digest(),
				stateGeneration: initialStateGeneration,
				state:           RecoveryOperationIncomplete,
				attention:       AttentionNone,
				busy:            true,
			}
			populateSummaryIntent(&summary, header.Intent)
			return summary, true
		}
		summary := RecoverySummary{
			valid:           true,
			operationID:     opID,
			intentDigest:    header.Intent.Digest(),
			stateGeneration: initialStateGeneration,
			state:           RecoveryOperationNeedsAttention,
			attention:       AttentionLease,
		}
		populateSummaryIntent(&summary, header.Intent)
		return summary, true
	}
	if lock != nil {
		_ = lock.Close()
	}

	state, _, err := readJournalState(opDir)
	if errors.Is(err, fs.ErrNotExist) {
		// Directory retirement is inherently two-step (unlink state.log, then
		// rmdir <opID>). Under dirLock, an empty valid-opID directory with no
		// journal represents a scratch directory whose final rmdir failed (e.g.,
		// due to a transient Windows directory handle) or was interrupted, and
		// stays retryable instead of poisoning sibling discards via unknownEntries.
		if empty, emptyErr := isEmptyDir(opDir); emptyErr == nil && empty {
			return RecoverySummary{
				valid:           true,
				operationID:     opID,
				stateGeneration: initialStateGeneration,
				state:           RecoveryOperationCleanupPending,
				attention:       AttentionCleanup,
			}, true
		}
	}
	if err != nil || !state.hasMeta {
		return RecoverySummary{}, false
	}
	meta := state.meta
	if meta.Intent.OperationID() != opID {
		return RecoverySummary{}, false
	}

	if meta.cleanupPending() {
		// Once retirement has started, partial files may already have been
		// removed; omit stale per-item projections and surface cleanup-pending.
		attention := meta.Attention
		if attention != AttentionNone && attention != AttentionCleanup {
			attention = AttentionCleanup
		}
		summary := RecoverySummary{
			valid:           true,
			operationID:     opID,
			intentDigest:    meta.Intent.Digest(),
			stateGeneration: meta.StateGen,
			state:           RecoveryOperationCleanupPending,
			attention:       attention,
		}
		populateSummaryIntent(&summary, meta.Intent)
		return summary, true
	}

	items, hasResumable := projectJournalRecoveryItems(state)

	opState := RecoveryOperationIncomplete
	attention := AttentionNone
	// Inventory is read-only. Recheck only previously blocked destinations so
	// the desktop can offer Resume again. The opener verifies under task.lock.
	if meta.canRecheckDestination() {
		if dir, _, err := openReservedResult(root, meta); err == nil {
			_ = dir.Close()
			meta.Lifecycle = journalLifecycleActive
		}
	}
	if meta.Lifecycle == journalLifecycleAttn {
		opState = RecoveryOperationNeedsAttention
		attention = meta.Attention
		if !attention.Valid() {
			attention = AttentionOperation
		}
	} else if hasResumable {
		opState = RecoveryOperationResumable
	}

	summary := RecoverySummary{
		valid:           true,
		operationID:     opID,
		intentDigest:    meta.Intent.Digest(),
		stateGeneration: meta.StateGen,
		state:           opState,
		attention:       attention,
		items:           items,
	}
	populateSummaryIntent(&summary, meta.Intent)
	populateSummaryProgress(&summary, state)
	return summary, true
}

func populateSummaryIntent(summary *RecoverySummary, intent transfer.ReceiveIntent) {
	if intent.IsZero() {
		return
	}
	summary.shareInstance = intent.ShareInstance()
	rules := intent.SelectionRules()
	if rules.HasSelection() {
		summary.selection = &rules
	}
	if res, ok := intent.MaterializationPlan().DestinationReservation(); ok && !res.IsZero() {
		summary.destinationName = res.LogicalReservedName()
		summary.physicalName = res.PhysicalName()
		switch res.EntryKind() {
		case receivecontract.ContainerEntrySingleFile:
			summary.entryKind = RecoveryEntryKindSingleFile
		case receivecontract.ContainerEntryResultRoot:
			summary.entryKind = RecoveryEntryKindResultRoot
		}
	}
}

func populateSummaryProgress(summary *RecoverySummary, state journalState) {
	summary.publishedFiles = uint64(len(state.delivered))
	for _, entry := range state.delivered {
		summary.publishedBytes = saturatingAddUint64(summary.publishedBytes, entry.ExactSize)
	}
	summary.partialFiles = uint64(len(state.partials) + len(state.publishing))
	for _, entry := range state.partials {
		summary.partialTotalBytes = saturatingAddUint64(summary.partialTotalBytes, entry.ExactSize)
		for _, r := range entry.Ranges {
			if r.End > r.Offset {
				summary.stagedBytes = saturatingAddUint64(summary.stagedBytes, r.Length())
			}
		}
	}
	for _, entry := range state.publishing {
		summary.partialTotalBytes = saturatingAddUint64(summary.partialTotalBytes, entry.ExactSize)
		summary.stagedBytes = saturatingAddUint64(summary.stagedBytes, entry.ExactSize)
	}
}

func saturatingAddUint64(left, right uint64) uint64 {
	if right > ^uint64(0)-left {
		return ^uint64(0)
	}
	return left + right
}

func projectJournalRecoveryItems(state journalState) ([]RecoveryItem, bool) {
	items := make([]RecoveryItem, 0, len(state.partials)+len(state.publishing)+len(state.delivered))
	hasResumable := len(state.delivered) > 0
	for _, p := range state.partials {
		if p.BlockedReason != 0 {
			items = append(items, RecoveryItem{
				canonicalPath: p.Path,
				state:         RecoveryItemBlocked,
				blockReason:   projectItemBlockReason(p.BlockedReason),
			})
			continue
		}
		if len(p.Ranges) > 0 {
			hasResumable = true
			items = append(items, RecoveryItem{
				canonicalPath: p.Path,
				state:         RecoveryItemResumable,
			})
		} else {
			items = append(items, RecoveryItem{
				canonicalPath: p.Path,
				state:         RecoveryItemIncomplete,
			})
		}
	}
	for _, p := range state.publishing {
		if p.BlockedReason != 0 {
			items = append(items, RecoveryItem{
				canonicalPath: p.Path,
				state:         RecoveryItemBlocked,
				blockReason:   projectItemBlockReason(p.BlockedReason),
			})
			continue
		}
		hasResumable = true
		items = append(items, RecoveryItem{
			canonicalPath: p.Path,
			state:         RecoveryItemResumable,
		})
	}
	for _, d := range state.delivered {
		items = append(items, RecoveryItem{
			canonicalPath: d.Path,
			state:         RecoveryItemPublished,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].canonicalPath < items[j].canonicalPath
	})
	return items, hasResumable
}

func projectItemBlockReason(reason transfer.ItemBlockReason) RecoveryItemBlockReason {
	switch reason {
	case transfer.ItemBlockRevisionConflict:
		return RecoveryItemBlockRevisionConflict
	case transfer.ItemBlockPublicationAmbiguous:
		return RecoveryItemBlockPublicationUnknown
	case transfer.ItemBlockOwnedObjectUnknown, transfer.ItemBlockOwnershipUnknown:
		return RecoveryItemBlockOwnedObjectUnknown
	default:
		return RecoveryItemBlockCheckpointInvalid
	}
}

// DiscardOperation deletes WindShare's private scratch directory for opID while
// preserving every published and foreign file in the user's destination. For an
// unfinished directory task that delivered no files, it also best-effort prunes
// a verified result root holding only empty directories.
func DiscardOperation(
	ctx context.Context,
	rootPath string,
	opID receivecontract.OperationID,
) (RecoverySummary, error) {
	return DiscardOperationWithDiagnostics(ctx, rootPath, opID, diagnostics.Sink{})
}

func DiscardOperationWithDiagnostics(
	ctx context.Context,
	rootPath string,
	opID receivecontract.OperationID,
	sink diagnostics.Sink,
) (summary RecoverySummary, resultErr error) {
	if ctx == nil || opID.IsZero() {
		return RecoverySummary{}, ErrInvalidContract
	}
	if err := ctx.Err(); err != nil {
		return RecoverySummary{}, err
	}
	if rootPath == "" || !filepath.IsAbs(rootPath) {
		return RecoverySummary{}, transfer.ErrInvalidOutputBinding
	}
	root, err := containerfs.OpenExistingContainer(filepath.Clean(rootPath))
	if err != nil {
		return RecoverySummary{}, diagnoseDestinationBindingFailure(bindingStepOpenContainer, err)
	}
	// Preserve root close errors under FailureClose without clearing a valid
	// summary so callers can distinguish completed cleanup from release failure.
	defer func() {
		resultErr = freezeFailure(resultErr, root.Close())
	}()

	// Hold the directory lock across control-dir lookup, task-lock
	// verification, handle release, directory removal, and optional empty
	// result-root pruning so no concurrent get or resume retry can reopen opID,
	// observe a half-removed .windshare-tmp directory, or collide with an
	// unpruned empty root.
	dirLock, lockErr := containerfs.AcquireDirLock(root)
	if lockErr != nil {
		return RecoverySummary{}, DiagnoseFailure(FailureOpen, lockErr)
	}
	ctrlDir, err := containerfs.OpenChildDir(root, ControlDirName)
	if err != nil {
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureLookup, err), dirLock.Close())
	}

	opDirName := hex.EncodeToString(opID.Bytes())
	opDir, err := containerfs.OpenChildDir(ctrlDir, opDirName)
	if err != nil {
		closeErr := errors.Join(ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureLookup, err), closeErr)
	}

	// Probe an existing task lock without creating one under dirLock: every active
	// receiver acquires task.lock while holding dirLock, so a missing lock file
	// proves no active owner and avoids mutating a replaced directory on refusal.
	taskLock, _, lockErr := containerfs.AcquireLockFile(opDir, taskLockFileName, true)
	if errors.Is(lockErr, ErrNamespaceLockBusy) {
		closeErr := errors.Join(opDir.Close(), ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureOpen, ErrBusy), closeErr)
	}
	if lockErr != nil && !errors.Is(lockErr, fs.ErrNotExist) {
		closeErr := errors.Join(opDir.Close(), ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureOpen, lockErr), closeErr)
	}

	state, _, readErr := readJournalState(opDir)
	// Confirm the locked directory still belongs to opID before deleting it;
	// confirmation prompts run unlocked, while corrupt headers without a verified
	// identity remain discardable inside WindShare's private scratch area.
	if state.hasMeta && state.meta.Intent.OperationID() != opID {
		closeErr := errors.Join(taskLock.Close(), opDir.Close(), ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureLookup, ErrOperationChanged), closeErr)
	}

	plan := planOfflineDiscard(state, readErr)

	var marker verifiedMarkerRoot
	defer marker.close()
	if plan.hasResultRoot && state.meta.ResultRoot.Method == rootByMarker {
		res, _ := state.meta.Intent.MaterializationPlan().DestinationReservation()
		var markerErr error
		marker, _, markerErr = prepareMarkerForRetirement(root, nil, res, containerfs.SetDirModifiedTime, plan.shouldPrune)
		if markerErr != nil {
			marker.close()
			closeErr := errors.Join(taskLock.Close(), opDir.Close(), ctrlDir.Close(), dirLock.Close())
			return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureDurability, markerErr), closeErr)
		}
	}
	releaseErr := errors.Join(taskLock.Close(), opDir.Close())
	if releaseErr != nil {
		marker.close()
		releaseErr = errors.Join(releaseErr, ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, DiagnoseFailure(FailureClose, releaseErr)
	}

	removeErr, ctrlCloseErr := removeOperationLocked(root, ctrlDir, opDirName, plan.mode)
	summary = RecoverySummary{
		valid:           true,
		operationID:     opID,
		stateGeneration: max(state.meta.StateGen, initialStateGeneration),
		state:           RecoveryOperationDiscarded,
		attention:       AttentionNone,
	}
	if readErr == nil && state.hasMeta {
		summary.intentDigest = state.meta.Intent.Digest()
	}
	if removeErr != nil {
		marker.close()
		closeErr := errors.Join(ctrlCloseErr, dirLock.Close())
		summary.state = RecoveryOperationCleanupPending
		summary.attention = AttentionCleanup
		// Keep scratch removal failure separate from FailureClose so clean
		// lease release is not misclassified as an unclosed destination handle.
		return summary, freezeFailure(DiagnoseFailure(FailureDurability, removeErr), closeErr)
	}
	plan.executePostRemoval(ctx, root, state.meta, &marker, sink)
	closeErr := errors.Join(ctrlCloseErr, dirLock.Close())
	if closeErr != nil {
		return summary, DiagnoseFailure(FailureClose, closeErr)
	}
	return summary, nil
}

// operationRetirementHooks coordinates releasing an active operation's open
// handles during retireControlDir while ensuring failed retirement attempts
// durably mark cleanup_pending before task.lock is released.
type operationRetirementHooks struct {
	// mode distinguishes finished-operation scratch retirement from unfinished
	// discard so failed retirement records the right pending lifecycle.
	mode retirementMode
	// markCleanupPending records cleanup_pending on the open task journal only
	// when retirement aborts before ctrlDir is usable, so normal completion and
	// discard pay zero extra journal writes or fsyncs.
	markCleanupPending func()
	// Keep ownership evidence intact when we cannot acquire the container lock.
	removeMarker func() error
	// release closes the operation's open handles (including journal and
	// task.lock).
	release func() error
	// afterRemoved runs while dirLock is still held once opDir is absent on
	// disk, serializing optional empty result-root pruning against concurrent
	// destination admissions.
	afterRemoved func()
}

func (h operationRetirementHooks) releaseForRemoval() error {
	var err error
	if h.removeMarker != nil {
		err = h.removeMarker()
	}
	return errors.Join(err, h.releaseHandles())
}

func (h operationRetirementHooks) releaseHandles() error {
	if h.release == nil {
		return nil
	}
	return h.release()
}

func (h operationRetirementHooks) abortBeforeRemove() error {
	if h.markCleanupPending != nil {
		h.markCleanupPending()
	}
	return h.releaseHandles()
}

// retireControlDir deletes one completed or discarded operation directory and
// removes .windshare-tmp altogether when no other operations remain. It reports
// retired == true once the scratch control directory is absent on disk, even if
// closing the control directory or directory lock handles subsequently fails.
//
// When hooks.release is non-nil, it runs after acquiring the directory lock and
// before removing opDirName so an active owner can release task.lock and open
// handles (required on Windows before directory deletion) without exposing a
// gap where another instance can reopen opDirName. Acquiring the blocking
// directory lock while holding task.lock is deadlock-free because every
// task.lock acquisition in this package is non-blocking.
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
		releaseErr := hooks.releaseForRemoval()
		if releaseErr == nil && hooks.afterRemoved != nil {
			hooks.afterRemoved()
		}
		return true, errors.Join(releaseErr, dirLock.Close())
	}
	if err != nil {
		return false, errors.Join(err, hooks.abortBeforeRemove(), dirLock.Close())
	}
	if releaseErr := hooks.releaseForRemoval(); releaseErr != nil {
		markOperationCleanupPending(ctrlDir, opDirName, hooks.mode)
		return false, errors.Join(releaseErr, ctrlDir.Close(), dirLock.Close())
	}
	removeErr, ctrlCloseErr := removeOperationLocked(root, ctrlDir, opDirName, hooks.mode)
	if removeErr != nil {
		return false, errors.Join(removeErr, ctrlCloseErr, dirLock.Close())
	}
	if hooks.afterRemoved != nil {
		hooks.afterRemoved()
	}
	return true, errors.Join(ctrlCloseErr, dirLock.Close())
}

// removeOperationLocked deletes opDirName while holding ctrlDir and dirLock,
// removes .windshare-tmp when no other operations remain, and always closes
// ctrlDir before returning while leaving dirLock owned by the caller so any
// post-removal result-root pruning stays serialized under dirLock.
func removeOperationLocked(
	root, ctrlDir *containerfs.Dir,
	opDirName string,
	mode retirementMode,
) (removeErr, ctrlCloseErr error) {
	removeErr = removeOperationDirectory(ctrlDir, opDirName)
	if removeErr != nil {
		// Record cleanup-pending only on the failure path so normal completion
		// and discard pay zero extra journal writes or fsyncs, while subsequent
		// list/reopen calls see that retirement already started.
		markOperationCleanupPending(ctrlDir, opDirName, mode)
		return removeErr, ctrlDir.Close()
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
		_ = containerfs.RemoveChild(ctrlDir, authorityIDFile, false)
		ctrlCloseErr = ctrlDir.Close()
		_ = containerfs.RemoveChild(root, ControlDirName, true)
		return nil, ctrlCloseErr
	}
	return nil, ctrlDir.Close()
}

func markOperationCleanupPending(ctrlDir *containerfs.Dir, opDirName string, mode retirementMode) {
	opID, ok := isValidOpDirName(opDirName)
	if !ok {
		return
	}
	opDir, err := containerfs.OpenChildDir(ctrlDir, opDirName)
	if err != nil {
		return
	}
	defer opDir.Close()
	journal, err := openTaskJournal(opDir, opID, nil)
	if err != nil {
		return
	}
	if !journal.meta().cleanupPending() {
		_ = journal.recordLifecycle(mode.pendingLifecycle(), AttentionCleanup)
	}
	_ = journal.close()
}
