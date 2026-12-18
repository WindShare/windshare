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
	RecoveryOperationAlreadyAbsent
	RecoveryOperationProgressAtRisk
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
	RecoveryItemBlockDestinationCollision
)

// State describes checkpoint or delivery evidence. A destination collision
// can require review even for a resumable file or before its first write.
type RecoveryItem struct {
	canonicalPath string
	reference     string
	state         RecoveryItemState
	review        *fileReview
}

func (i RecoveryItem) CanonicalPath() string                      { return i.canonicalPath }
func (i RecoveryItem) ReviewTarget() receivecontract.ReviewTarget { return i.inspection().target }
func (i RecoveryItem) ConcurrentDestination() receivecontract.ReviewTarget {
	return i.inspection().concurrentDestination
}
func (i RecoveryItem) RestartID() string                    { return i.inspection().restartID }
func (i RecoveryItem) Reference() string                    { return i.reference }
func (i RecoveryItem) State() RecoveryItemState             { return i.state }
func (i RecoveryItem) BlockReason() RecoveryItemBlockReason { return i.inspection().reason }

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
	recoveryScope     receivecontract.RecoveryScope
	destinationName   string
	physicalName      string
	entryKind         RecoveryEntryKind
	selection         *transfer.SelectionRules
	delivery          *DeliverySummary
	publishedFiles    uint64
	publishedBytes    uint64
	partialFiles      uint64
	stagedBytes       uint64
	unverifiedBytes   uint64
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
func (s RecoverySummary) RecoveryScope() receivecontract.RecoveryScope      { return s.recoveryScope }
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

// FinalizedDelivery distinguishes an empty delivered tree from a discarded
// download. Published counts alone cannot make that distinction.
func (s RecoverySummary) FinalizedDelivery() (DeliverySummary, bool) {
	if s.delivery == nil {
		return DeliverySummary{}, false
	}
	return *s.delivery, true
}

func (s RecoverySummary) PublishedFiles() uint64                { return s.publishedFiles }
func (s RecoverySummary) PublishedBytes() uint64                { return s.publishedBytes }
func (s RecoverySummary) PartialFiles() uint64                  { return s.partialFiles }
func (s RecoverySummary) StagedBytes() uint64                   { return s.stagedBytes }
func (s RecoverySummary) UnverifiedBytes() uint64               { return s.unverifiedBytes }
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
// Each call reacquires the destination and releases its handles before returning.
type Recovery struct {
	RootPath    string
	Diagnostics diagnostics.Sink
}

// ListOperations inspects retained native operations under <rootPath>/.windshare-tmp
// without creating or modifying anything when no control directory exists.
func ListOperations(ctx context.Context, rootPath string) (RecoveryInventory, error) {
	return Recovery{RootPath: rootPath}.List(ctx)
}

// Discovery and lookup must read under the same directory lock as admission
// and retirement. A missing control directory is an empty registry for both.
func readRegistry[T any](ctx context.Context, rootPath string, empty T, read func(root, ctrlDir *containerfs.Dir) (T, error)) (T, error) {
	var zero T
	if ctx == nil {
		return zero, ErrInvalidContract
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if rootPath == "" || !filepath.IsAbs(rootPath) {
		return zero, transfer.ErrInvalidOutputBinding
	}
	root, err := containerfs.OpenExistingContainer(filepath.Clean(rootPath))
	if err != nil {
		return zero, diagnoseDestinationBindingFailure(bindingStepOpenContainer, err)
	}
	defer root.Close()

	dirLock, err := containerfs.AcquireDirLock(root)
	if err != nil {
		return zero, DiagnoseFailure(FailureInventory, err)
	}
	defer dirLock.Close()

	ctrlDir, err := containerfs.OpenChildDir(root, ControlDirName)
	if errors.Is(err, fs.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		if errors.Is(err, ErrUnsafeNamespace) {
			return zero, DiagnoseFailure(FailureDestinationBinding, err)
		}
		return zero, DiagnoseFailure(FailureInventory, err)
	}
	defer ctrlDir.Close()

	return read(root, ctrlDir)
}

// Lookup opens only the requested journal, even if an unrelated entry in the
// registry cannot be read.
func (r Recovery) Lookup(ctx context.Context, id receivecontract.OperationID) (RecoverySummary, error) {
	if id.IsZero() {
		return RecoverySummary{}, ErrInvalidContract
	}
	absent := absentOperation(id)
	return readRegistry(ctx, r.RootPath, absent, func(root, ctrlDir *containerfs.Dir) (RecoverySummary, error) {
		opDir, err := containerfs.OpenChildDir(ctrlDir, hex.EncodeToString(id.Bytes()))
		if errors.Is(err, fs.ErrNotExist) {
			return absent, nil
		}
		if err != nil {
			return RecoverySummary{}, DiagnoseFailure(FailureLookup, err)
		}
		defer opDir.Close()
		summary, err := r.inspectOperationDir(root, id, opDir)
		return summary, DiagnoseFailure(FailureInventory, err)
	})
}

func (r Recovery) List(ctx context.Context) (RecoveryInventory, error) {
	return readRegistry(ctx, r.RootPath, RecoveryInventory{status: RecoveryListReady}, r.listRegistry)
}

func (r Recovery) listRegistry(root, ctrlDir *containerfs.Dir) (RecoveryInventory, error) {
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
		summary, err := r.inspectOperationDir(root, opID, opDir)
		_ = opDir.Close()
		if summary.state == RecoveryOperationAlreadyAbsent {
			continue
		}
		if err != nil {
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

// A writer may still be mutating state.log. Only the immutable header
// identifies a busy task, and no checkpoint counters are safe to advertise.
func inspectUnavailableLease(dir *containerfs.Dir, id receivecontract.OperationID, lockErr error) (RecoverySummary, error) {
	busy := errors.Is(lockErr, ErrNamespaceLockBusy)
	header, err := readVerifiedJournalHeader(dir, id)
	if errors.Is(err, fs.ErrNotExist) {
		if retiredScratch(dir, id) {
			return absentOperation(id), nil
		}
		pending := cleanupWithoutJournal(id, AttentionUnclaimed)
		pending.busy = busy
		return pending, nil
	}
	if err != nil {
		return RecoverySummary{}, err
	}
	summary := RecoverySummary{
		valid: true, operationID: id, intentDigest: header.Intent.Digest(),
		stateGeneration: initialStateGeneration, state: RecoveryOperationIncomplete, busy: busy,
	}
	if !busy {
		summary.state = RecoveryOperationNeedsAttention
		summary.attention = AttentionLease
	}
	populateSummaryIntent(&summary, header)
	return summary, nil
}

func (r Recovery) inspectOperationDir(root *containerfs.Dir, opID receivecontract.OperationID, opDir *containerfs.Dir) (RecoverySummary, error) {
	lock, lockErr := containerfs.AcquireLockFile(opDir, taskLockFileName)
	if lockErr != nil && !errors.Is(lockErr, fs.ErrNotExist) {
		return inspectUnavailableLease(opDir, opID, lockErr)
	}
	if lock != nil {
		_ = lock.Close()
	}

	state, _, err := readJournalState(opDir)
	if errors.Is(err, fs.ErrNotExist) {
		return inspectMissingJournal(opDir, opID)
	}
	if err != nil {
		return RecoverySummary{}, err
	}
	meta := state.meta
	if !state.hasMeta || meta.Intent.OperationID() != opID {
		return RecoverySummary{}, ErrOperationChanged
	}

	if meta.cleanupPending() {
		// Once retirement has started, partial files may already have been
		// removed; omit stale per-item projections and surface cleanup-pending.
		summary := RecoverySummary{
			valid:           true,
			operationID:     opID,
			intentDigest:    meta.Intent.Digest(),
			stateGeneration: meta.StateGen,
			state:           RecoveryOperationCleanupPending,
			attention:       meta.cleanupAttention(),
		}
		populateSummaryIntent(&summary, meta.taskHeader)
		if meta.CleanupOnly {
			// Desktop deduplication must not attach a new request to a released selection.
			summary.selection = nil
			if delivery := meta.Delivery; delivery != nil {
				summary.delivery = delivery
				summary.publishedFiles = delivery.Files
				summary.publishedBytes = delivery.Bytes
			}
		}
		return summary, nil
	}

	summary := RecoverySummary{
		valid:           true,
		operationID:     opID,
		intentDigest:    meta.Intent.Digest(),
		stateGeneration: meta.StateGen,
		state:           RecoveryOperationIncomplete,
	}
	populateSummaryIntent(&summary, meta.taskHeader)
	hasResumable := summary.projectJournal(state, reviewLocations{root: root, opDir: opDir, diagnostics: r.Diagnostics})

	// Inventory is read-only. Recheck only previously blocked destinations so
	// the desktop can offer Resume again. The opener verifies under task.lock.
	if meta.canRecheckDestination() {
		if dir, _, err := openReservedResult(root, meta); err == nil {
			_ = dir.Close()
			meta.Lifecycle = journalLifecycleActive
		}
	}
	if meta.Lifecycle == journalLifecycleAttn {
		summary.state = RecoveryOperationNeedsAttention
		summary.attention = meta.Attention
		if !summary.attention.Valid() {
			summary.attention = AttentionOperation
		}
	} else if hasResumable {
		summary.state = RecoveryOperationResumable
	}
	return summary, nil
}

func populateSummaryIntent(summary *RecoverySummary, header taskHeader) {
	intent := header.Intent
	summary.recoveryScope = header.RecoveryScope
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

func saturatingAddUint64(left, right uint64) uint64 {
	if right > ^uint64(0)-left {
		return ^uint64(0)
	}
	return left + right
}

type checkpointEvidence uint8

const (
	checkpointCurrent checkpointEvidence = iota
	checkpointGuarded
	checkpointSuperseded
)

// A guard can protect useful data even when it cannot be credited on resume.
// Superseded names and private scratch claims alone carry no progress.
func (s journalState) checkpointEvidence(path string, id catalog.FileID, name string) checkpointEvidence {
	guard, ok := s.guards[path]
	if !ok {
		return checkpointCurrent
	}
	if guard.protects(id, name) {
		return checkpointGuarded
	}
	return checkpointSuperseded
}

func (s journalState) hasProgressAtRisk() bool {
	// Retirement has already committed to cleanup. Its journal can still
	// contain old ranges while unlinking the last files is retried.
	if s.meta.cleanupPending() || s.meta.CleanupOnly {
		return false
	}
	if len(s.delivered) != 0 {
		return true
	}
	for path, p := range s.partials {
		if len(p.Ranges) > 0 && s.checkpointEvidence(path, p.FileID, p.PartName) != checkpointSuperseded {
			return true
		}
	}
	for path, p := range s.publishing {
		if p.ExactSize > 0 && s.checkpointEvidence(path, p.FileID, p.PartName) != checkpointSuperseded {
			return true
		}
	}
	return false
}

var _ transfer.ResumeHistory = (*Session)(nil)

// Only the already replayed journal is needed. Directory discovery and
// verification of the private files remain on the normal transfer path.
func (s *Session) SavedProgress() transfer.SavedProgress {
	return s.readProgress((*journalState).savedProgress)
}

func (s *Session) SavedFileProgress(relative transfer.MaterializationRootRelativePath) transfer.SavedProgress {
	path := relative.String()
	return s.readProgress(func(state *journalState) transfer.SavedProgress {
		if receipt, ok := state.delivered[path]; ok {
			return transfer.SavedProgress{PublishedFiles: 1, PublishedBytes: receipt.ExactSize}
		}
		return transfer.SavedProgress{StagedBytes: state.stageProgress(path).savedBytes()}
	})
}

func (s *Session) readProgress(project func(*journalState) transfer.SavedProgress) transfer.SavedProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return transfer.SavedProgress{}
	}
	j := s.op.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	return project(&j.state)
}

func (state *journalState) savedProgress() transfer.SavedProgress {
	total := transfer.SavedProgress{PublishedFiles: uint64(len(state.delivered))}
	for _, receipt := range state.delivered {
		total.PublishedBytes = saturatingAddUint64(total.PublishedBytes, receipt.ExactSize)
	}
	for path := range state.partials {
		total.StagedBytes = saturatingAddUint64(total.StagedBytes, state.stageProgress(path).savedBytes())
	}
	for path := range state.publishing {
		total.StagedBytes = saturatingAddUint64(total.StagedBytes, state.stageProgress(path).savedBytes())
	}
	return total
}

// Inventory and live resume must agree on which checkpoints can be
// advertised, including guarded originals that are still at risk on discard.
type stageProgress struct {
	evidence checkpointEvidence
	blocked  transfer.ItemBlockReason
	bytes    uint64
}

func (s *journalState) stageProgress(path string) stageProgress {
	if p, ok := s.partials[path]; ok {
		return stageProgress{s.checkpointEvidence(path, p.FileID, p.PartName), p.BlockedReason, rangeTotalBytes(p.Ranges)}
	}
	if p, ok := s.publishing[path]; ok {
		return stageProgress{s.checkpointEvidence(path, p.FileID, p.PartName), p.BlockedReason, p.ExactSize}
	}
	return stageProgress{}
}

func (p stageProgress) savedBytes() uint64 {
	if p.evidence != checkpointCurrent || p.blocked != 0 {
		return 0
	}
	return p.bytes
}

// Count a checkpoint once. It remains at risk on discard, but retry cannot
// promise reuse until both the local file and the source revision match.
func (s *RecoverySummary) projectJournal(state journalState, locations reviewLocations) bool {
	s.items = make([]RecoveryItem, 0, len(state.partials)+len(state.publishing)+len(state.delivered))
	hasResumable := len(state.delivered) > 0
	add := func(path string, reason transfer.ItemBlockReason, saved uint64, resumable bool) {
		item := RecoveryItem{canonicalPath: path, state: RecoveryItemIncomplete}
		if reason != 0 {
			item.state = RecoveryItemBlocked
			s.unverifiedBytes = saturatingAddUint64(s.unverifiedBytes, saved)
		} else if resumable {
			s.stagedBytes = saturatingAddUint64(s.stagedBytes, saved)
			item.state = RecoveryItemResumable
			hasResumable = true
		}
		item.review = locations.inspect(&state, path, reason)
		s.partialFiles++
		s.items = append(s.items, item)
	}
	for _, guard := range state.guards {
		add(guard.Path, guard.Reason, 0, false)
	}
	addStage := func(path string, size uint64, publishing bool) {
		s.partialTotalBytes = saturatingAddUint64(s.partialTotalBytes, size)
		p := state.stageProgress(path)
		switch p.evidence {
		case checkpointGuarded:
			s.unverifiedBytes = saturatingAddUint64(s.unverifiedBytes, p.bytes)
		case checkpointCurrent:
			// Publication can still be pending for a zero-byte file.
			add(path, p.blocked, p.bytes, publishing || p.savedBytes() > 0)
		}
	}
	for path, p := range state.partials {
		addStage(path, p.ExactSize, false)
	}
	for path, p := range state.publishing {
		addStage(path, p.ExactSize, true)
	}
	// A collision before the first write has no private data to count.
	for key := range state.collisions {
		_, guarded := state.guards[key]
		_, partial := state.partials[key]
		_, publishing := state.publishing[key]
		if !guarded && !partial && !publishing {
			item := RecoveryItem{canonicalPath: key, state: RecoveryItemIncomplete}
			item.review = locations.inspect(&state, key, 0)
			s.items = append(s.items, item)
		}
	}
	s.publishedFiles = uint64(len(state.delivered))
	for _, d := range state.delivered {
		s.publishedBytes = saturatingAddUint64(s.publishedBytes, d.ExactSize)
		s.items = append(s.items, RecoveryItem{canonicalPath: d.Path, state: RecoveryItemPublished})
	}
	sort.Slice(s.items, func(i, j int) bool {
		return s.items[i].canonicalPath < s.items[j].canonicalPath
	})
	return hasResumable
}

func absentOperation(id receivecontract.OperationID) RecoverySummary {
	return RecoverySummary{valid: true, operationID: id, state: RecoveryOperationAlreadyAbsent}
}

// Absence is conclusive only at the control or operation directory boundary.
// A missing descendant (especially state.log) can leave the entire payload behind.
func discardDirectoryLookup(id receivecontract.OperationID, lookupErr, closeErr error) (RecoverySummary, error) {
	if errors.Is(lookupErr, fs.ErrNotExist) {
		return absentOperation(id), DiagnoseFailure(FailureClose, closeErr)
	}
	return RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureLookup, lookupErr), closeErr)
}

func cleanupWithoutJournal(id receivecontract.OperationID, reason AttentionReason) RecoverySummary {
	return RecoverySummary{
		valid: true, operationID: id, stateGeneration: initialStateGeneration,
		state: RecoveryOperationCleanupPending, attention: reason,
	}
}

// List and Discard must agree about a directory without a journal. A receipt
// proves earlier retirement. Otherwise only an empty directory or the exact
// idle lock token can be removed without reconstructing file ownership.
func inspectMissingJournal(dir *containerfs.Dir, id receivecontract.OperationID) (RecoverySummary, error) {
	names, err := containerfs.ReadDirNames(dir)
	if err != nil {
		return RecoverySummary{}, err
	}
	if slices.Contains(names, journalFileName) {
		return RecoverySummary{}, ErrOperationChanged
	}
	if hasRetirementReceipt(dir, id, names) {
		return absentOperation(id), nil
	}
	if len(names) == 0 {
		return cleanupWithoutJournal(id, AttentionCleanup), nil
	}
	if len(names) == 1 && names[0] == taskLockFileName && tokenMatchesAt(dir, taskLockFileName, id.Bytes()) {
		return cleanupWithoutJournal(id, AttentionCleanup), nil
	}
	return cleanupWithoutJournal(id, AttentionUnclaimed), nil
}

// The caller holds dirLock across inspection and removal. A valid summary
// settles the request immediately, before any mutation of the task directory.
func (r Recovery) inspectDiscard(dir *containerfs.Dir, id receivecontract.OperationID, policy receivecontract.DiscardPolicy) (journalState, RecoverySummary, error) {
	lock, err := containerfs.AcquireLockFile(dir, taskLockFileName)
	if errors.Is(err, ErrNamespaceLockBusy) {
		return journalState{}, RecoverySummary{}, DiagnoseFailure(FailureOpen, ErrBusy)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return journalState{}, RecoverySummary{}, DiagnoseFailure(FailureOpen, err)
	}
	state, _, readErr := readJournalState(dir)
	// The Windows byte-range lock must be released before reading its token
	// through another handle. New receivers still need dirLock to enter.
	if closeErr := lock.Close(); closeErr != nil {
		return journalState{}, RecoverySummary{}, freezeFailure(DiagnoseFailure(FailureLookup, readErr), closeErr)
	}
	if errors.Is(readErr, fs.ErrNotExist) {
		summary, inspectErr := inspectMissingJournal(dir, id)
		if inspectErr != nil {
			return journalState{}, RecoverySummary{}, DiagnoseFailure(FailureLookup, errors.Join(ErrOperationChanged, inspectErr))
		}
		if summary.attention == AttentionCleanup {
			return journalState{}, RecoverySummary{}, nil
		}
		if summary.state == RecoveryOperationAlreadyAbsent {
			return journalState{}, summary, nil
		}
		emitTrace(r.Diagnostics, traceEvent{component: "session", operation: "discard",
			decision: "missing_journal_unclaimed", operationID: id, failed: true, failureStage: FailureLookup})
		return journalState{}, summary, DiagnoseFailure(FailureLookup, errUnclaimedStage)
	}
	if readErr != nil || !state.hasMeta || state.meta.Intent.OperationID() != id {
		return journalState{}, RecoverySummary{}, DiagnoseFailure(FailureLookup, errors.Join(ErrOperationChanged, readErr))
	}
	// Another receiver may have paused under the same ID since the last list.
	// The journal was read under the task lock and dirLock still excludes new
	// writers until removal. A refusal must precede every retirement mutation.
	if policy == receivecontract.DiscardIfNoProgress && state.hasProgressAtRisk() {
		emitTrace(r.Diagnostics, traceEvent{
			component: "session", operation: "discard", decision: "progress_at_risk",
			operationID: id, intentDigest: state.meta.Intent.Digest(),
		})
		return journalState{}, RecoverySummary{
			valid: true, operationID: id, intentDigest: state.meta.Intent.Digest(),
			stateGeneration: state.meta.StateGen, state: RecoveryOperationProgressAtRisk,
		}, nil
	}
	return state, RecoverySummary{}, nil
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
	return Recovery{RootPath: rootPath}.Discard(ctx, opID, receivecontract.DiscardAllowProgressLoss)
}

func (r Recovery) Discard(
	ctx context.Context,
	opID receivecontract.OperationID,
	policy receivecontract.DiscardPolicy,
) (summary RecoverySummary, resultErr error) {
	rootPath := r.RootPath
	if ctx == nil || opID.IsZero() || !policy.Valid() {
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
		failure := diagnoseDestinationBindingFailure(bindingStepOpenContainer, err)
		if d, ok := DiagnosticFor(failure); ok && d.DestinationBinding == DestinationBindingNotFound {
			return absentOperation(opID), nil
		}
		return RecoverySummary{}, failure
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
		return discardDirectoryLookup(opID, err, dirLock.Close())
	}

	opDirName := hex.EncodeToString(opID.Bytes())
	opDir, err := containerfs.OpenChildDir(ctrlDir, opDirName)
	if err != nil {
		closeErr := errors.Join(ctrlDir.Close(), dirLock.Close())
		return discardDirectoryLookup(opID, err, closeErr)
	}

	state, stop, err := r.inspectDiscard(opDir, opID, policy)
	if err != nil || stop.Valid() {
		return stop, freezeFailure(err, errors.Join(opDir.Close(), ctrlDir.Close(), dirLock.Close()))
	}
	plan := planOfflineDiscard(state)
	releaseErr := opDir.Close()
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
	removeErr, closeErr := removeOperationLocked(root, ctrlDir, dirLock, opDirName, retirementIntent{mode: plan.mode}, scratch, removeMarker)
	summary = RecoverySummary{
		valid:           true,
		operationID:     opID,
		stateGeneration: max(state.meta.StateGen, initialStateGeneration),
		state:           RecoveryOperationDiscarded,
		attention:       AttentionNone,
	}
	if state.hasMeta {
		summary.intentDigest = state.meta.Intent.Digest()
	}
	if removeErr != nil {
		marker.close()
		summary.state = RecoveryOperationCleanupPending
		summary.attention = cleanupAttention(removeErr)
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
