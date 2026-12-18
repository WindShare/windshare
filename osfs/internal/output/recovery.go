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

// Recovery inspects and discards retained native receive state under RootPath.
// It binds no handles until List or Discard is called, and releases them on return.
type Recovery struct {
	RootPath    string
	Diagnostics diagnostics.Sink
}

// ListOperations inspects retained native operations under <rootPath>/.windshare-tmp
// without creating or modifying anything when no control directory exists.
func ListOperations(ctx context.Context, rootPath string) (RecoveryInventory, error) {
	return Recovery{RootPath: rootPath}.List(ctx)
}

func (r Recovery) List(ctx context.Context) (RecoveryInventory, error) {
	rootPath := r.RootPath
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
		if !ok && retiredScratch(opDir, opID) {
			_ = opDir.Close()
			continue
		}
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
	lock, lockErr := containerfs.AcquireLockFile(opDir, taskLockFileName)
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
	for path := range state.guards {
		if _, partial := state.partials[path]; !partial {
			if _, publishing := state.publishing[path]; !publishing {
				summary.partialFiles++
			}
		}
	}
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
	for _, guard := range state.guards {
		item := RecoveryItem{canonicalPath: guard.Path, state: RecoveryItemIncomplete}
		if guard.Reason != 0 {
			item.state = RecoveryItemBlocked
			item.blockReason = projectItemBlockReason(guard.Reason)
		}
		items = append(items, item)
	}
	for _, p := range state.partials {
		if _, guarded := state.guards[p.Path]; guarded {
			continue
		}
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
		if _, guarded := state.guards[p.Path]; guarded {
			continue
		}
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

// DiscardOperation retires verified task files for opID. Unknown scratch
// entries and published files stay in place. For an
// unfinished directory task that delivered no files, it also best-effort prunes
// a verified result root holding only empty directories.
func DiscardOperation(
	ctx context.Context,
	rootPath string,
	opID receivecontract.OperationID,
) (RecoverySummary, error) {
	return Recovery{RootPath: rootPath}.Discard(ctx, opID)
}

func (r Recovery) Discard(
	ctx context.Context,
	opID receivecontract.OperationID,
) (summary RecoverySummary, resultErr error) {
	rootPath := r.RootPath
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
	// verification, handle release, and scratch removal so no concurrent get or
	// resume retry can reopen opID or observe a half-removed .windshare-tmp
	// directory. Release dirLock before optional empty result-root traversal.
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
	taskLock, lockErr := containerfs.AcquireLockFile(opDir, taskLockFileName)
	if errors.Is(lockErr, ErrNamespaceLockBusy) {
		closeErr := errors.Join(opDir.Close(), ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureOpen, ErrBusy), closeErr)
	}
	if lockErr != nil && !errors.Is(lockErr, fs.ErrNotExist) {
		closeErr := errors.Join(opDir.Close(), ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureOpen, lockErr), closeErr)
	}

	state, _, readErr := readJournalState(opDir)
	// Confirmation runs unlocked. Reject an operation swap before removing
	// anything. An unreadable header cannot authorize scratch deletion.
	if readErr != nil {
		empty, emptyErr := isEmptyDir(opDir)
		if !errors.Is(readErr, fs.ErrNotExist) || !empty || emptyErr != nil {
			closeErr := errors.Join(taskLock.Close(), opDir.Close(), ctrlDir.Close(), dirLock.Close())
			return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureLookup, errors.Join(ErrOperationChanged, readErr, emptyErr)), closeErr)
		}
	}
	if state.hasMeta && state.meta.Intent.OperationID() != opID {
		closeErr := errors.Join(taskLock.Close(), opDir.Close(), ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureLookup, ErrOperationChanged), closeErr)
	}

	plan := planOfflineDiscard(state, readErr)

	releaseErr := errors.Join(taskLock.Close(), opDir.Close())
	if releaseErr != nil {
		releaseErr = errors.Join(releaseErr, ctrlDir.Close(), dirLock.Close())
		return RecoverySummary{}, DiagnoseFailure(FailureClose, releaseErr)
	}

	var marker verifiedMarkerRoot
	defer marker.close()
	var removeMarker func() error
	if plan.hasResultRoot && state.meta.ResultRoot.Method == rootByMarker {
		res, _ := state.meta.Intent.MaterializationPlan().DestinationReservation()
		removeMarker = func() error {
			verified, mtimeDenied, markerErr := prepareMarkerForRetirement(
				root, nil, res, containerfs.SetDirModifiedTime, plan.shouldPrune(),
			)
			marker = verified
			if mtimeDenied {
				emitTrace(r.Diagnostics, traceEvent{
					component:    "session",
					operation:    "remove_result_marker",
					decision:     "mtime_restore_denied",
					nativeClass:  NativeErrorAccessDenied,
					operationID:  state.meta.Intent.OperationID(),
					intentDigest: state.meta.Intent.Digest(),
				})
			}
			return markerErr
		}
	}

	scratch := planScratchCleanup(opDir, state, r.Diagnostics)
	removeErr, closeErr := removeOperationLocked(root, ctrlDir, dirLock, opDirName, plan.mode, scratch, removeMarker)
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
		summary.state = RecoveryOperationCleanupPending
		summary.attention = AttentionCleanup
		// Keep scratch removal failure separate from FailureClose so clean
		// lease release is not misclassified as an unclosed destination handle.
		return summary, freezeFailure(DiagnoseFailure(FailureDurability, removeErr), closeErr)
	}
	plan.executePostRemoval(ctx, root, state.meta, &marker, r.Diagnostics, [32]byte{})
	if closeErr != nil {
		return summary, DiagnoseFailure(FailureClose, closeErr)
	}
	return summary, nil
}
