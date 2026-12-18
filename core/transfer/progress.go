package transfer

import (
	"math"
	"strconv"
	"sync"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer/revisionwait"
)

type ConnectionSizeClass uint8

const (
	ConnectionSizeUnknown ConnectionSizeClass = iota
	ConnectionSizeSmall
	ConnectionSizeLarge
)

type DiscoveryStatus uint8

const (
	DiscoveryOpen DiscoveryStatus = iota + 1
	DiscoveryComplete
	DiscoveryFailed
)

func (value DiscoveryStatus) Valid() bool {
	return value >= DiscoveryOpen && value <= DiscoveryFailed
}

// SavedProgress is a presentation hint. A receipt and partial ranges for
// the same file are mutually exclusive, even during publication recovery.
type SavedProgress struct {
	PublishedFiles uint64
	PublishedBytes uint64
	StagedBytes    uint64
}

// ResumeProgress distinguishes a journal that has not opened from one
// whose last checkpoint has been resolved, possibly to zero bytes.
type ResumeProgress struct {
	Known   bool
	Pending SavedProgress
}

// ReceiveProgressSnapshot combines authenticated receive facts with bounded
// receiver scheduling state. CapacityWait exposes timestamps but leaves the
// caller's clock and presentation decision outside core, so polling still
// cannot affect transfer authority or introduce I/O on the data path.
type ReceiveProgressSnapshot struct {
	// SourceOmittedEntries counts children the source could not include in selected
	// directories, independently of transfer failures and discovered-file counters.
	// An omitted directory counts once for its entire subtree.
	SourceOmittedEntries     uint64
	DiscoveredFiles          uint64
	DiscoveredBytes          uint64
	PublishedFiles           uint64
	PublishedBytes           uint64
	PreviouslyPublishedBytes uint64
	VerifiedBytes            uint64
	NewlyVerifiedBytes       uint64
	// RestartReusableBytes counts persisted partial ranges backed by the last
	// confirmed output state. A later non-resumable settlement can withdraw that evidence.
	RestartReusableBytes uint64
	// Resume never contributes to verification, rate, or completion.
	Resume        ResumeProgress
	FileOutcomes  FileOutcomeSummary
	CapacityWait  revisionwait.Snapshot
	Discovery     DiscoveryStatus
	CountersExact bool
}

// CompletedBytes includes historical delivery without presenting it as verified
// content. Previously published files are disjoint from this run's range progress.
func (snapshot ReceiveProgressSnapshot) CompletedBytes() uint64 {
	completed, _ := checkedAdd(snapshot.VerifiedBytes, snapshot.PreviouslyPublishedBytes)
	return completed
}

// HasOutputEvidence distinguishes an empty journal from a job that has only
// discovered catalog entries. Some output adapters do not expose resume history.
func (snapshot ReceiveProgressSnapshot) HasOutputEvidence() bool {
	return snapshot.Resume.Known || snapshot.PublishedFiles != 0 || snapshot.CompletedBytes() != 0 || snapshot.RestartReusableBytes != 0
}

// PendingResumeBytes is the unvisited part of the previous operation. Its
// receipts and staged ranges are disjoint from this attempt's CompletedBytes.
func (snapshot ReceiveProgressSnapshot) PendingResumeBytes() uint64 {
	pending := snapshot.Resume.Pending
	total, _ := checkedAdd(pending.PublishedBytes, pending.StagedBytes)
	return total
}

// PriorDeliveries includes receipts for files the current attempt has not
// reached yet. Pausing or discarding partial data cannot undo those deliveries.
func (snapshot ReceiveProgressSnapshot) PriorDeliveries() (files, bytes uint64, exact bool) {
	pending := snapshot.Resume.Pending
	files, exact = saturatingAdd(snapshot.FileOutcomes.PreviouslyPublishedFiles, pending.PublishedFiles, snapshot.CountersExact)
	bytes, exact = saturatingAdd(snapshot.PreviouslyPublishedBytes, pending.PublishedBytes, exact)
	return files, bytes, exact
}

func (snapshot ReceiveProgressSnapshot) ConnectionSizeClass() ConnectionSizeClass {
	if !snapshot.CountersExact || snapshot.DiscoveredFiles >= SmallTransferFileLimit ||
		snapshot.DiscoveredBytes >= SmallTransferByteLimit {
		return ConnectionSizeLarge
	}
	if snapshot.Discovery == DiscoveryComplete {
		return ConnectionSizeSmall
	}
	return ConnectionSizeUnknown
}

type discoveredSelection struct {
	sourceOmittedEntries uint64
	files                uint64
	bytes                uint64
	exact                bool
}

func newDiscoveredSelection() discoveredSelection {
	return discoveredSelection{exact: true}
}

func (selection *discoveredSelection) addFile(size uint64) {
	selection.files, selection.exact = saturatingAdd(selection.files, 1, selection.exact)
	selection.bytes, selection.exact = saturatingAdd(selection.bytes, size, selection.exact)
}

type receiveProgressTracker struct {
	mu       sync.RWMutex
	snapshot ReceiveProgressSnapshot
	updates  chan ReceiveProgressSnapshot
	closed   bool
}

func newReceiveProgressTracker() receiveProgressTracker {
	initial := ReceiveProgressSnapshot{Discovery: DiscoveryOpen, CountersExact: true}
	updates := make(chan ReceiveProgressSnapshot, 1)
	updates <- initial
	return receiveProgressTracker{snapshot: initial, updates: updates}
}

func (tracker *receiveProgressTracker) addDiscovery(selection discoveredSelection) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.snapshot.Discovery == DiscoveryComplete {
		return
	}
	tracker.snapshot.DiscoveredFiles, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.DiscoveredFiles, selection.files, tracker.snapshot.CountersExact,
	)
	tracker.snapshot.DiscoveredBytes, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.DiscoveredBytes, selection.bytes, tracker.snapshot.CountersExact,
	)
	tracker.snapshot.SourceOmittedEntries, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.SourceOmittedEntries, selection.sourceOmittedEntries, tracker.snapshot.CountersExact,
	)
	tracker.snapshot.CountersExact = tracker.snapshot.CountersExact && selection.exact
	tracker.validateExactLocked()
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) beginResume(saved SavedProgress) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.snapshot.Resume = ResumeProgress{Known: true, Pending: saved}
	tracker.publishLocked()
}

// Retire the old contribution and credit the admission in the same snapshot.
// Observers can skip any number of updates, including the first one.
func (tracker *receiveProgressTracker) resolveSavedLocked(saved SavedProgress) {
	pending := &tracker.snapshot.Resume.Pending
	pending.PublishedFiles -= min(pending.PublishedFiles, saved.PublishedFiles)
	pending.PublishedBytes -= min(pending.PublishedBytes, saved.PublishedBytes)
	pending.StagedBytes -= min(pending.StagedBytes, saved.StagedBytes)
}

func (tracker *receiveProgressTracker) admitCoverage(saved SavedProgress, verified, persisted uint64) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.resolveSavedLocked(saved)
	tracker.snapshot.VerifiedBytes, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.VerifiedBytes, verified, tracker.snapshot.CountersExact,
	)
	tracker.snapshot.RestartReusableBytes, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.RestartReusableBytes, persisted, tracker.snapshot.CountersExact,
	)
	tracker.validateExactLocked()
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) addNewlyVerified(bytes uint64) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.snapshot.VerifiedBytes, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.VerifiedBytes, bytes, tracker.snapshot.CountersExact,
	)
	tracker.snapshot.NewlyVerifiedBytes, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.NewlyVerifiedBytes, bytes, tracker.snapshot.CountersExact,
	)
	tracker.validateExactLocked()
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) replaceRestartReusable(previous, next uint64) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.snapshot.RestartReusableBytes < previous {
		tracker.snapshot.CountersExact = false
		return
	}
	tracker.snapshot.RestartReusableBytes -= previous
	tracker.snapshot.RestartReusableBytes, tracker.snapshot.CountersExact = saturatingAdd(tracker.snapshot.RestartReusableBytes, next, tracker.snapshot.CountersExact)
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) replaceReadmittedCoverage(
	previousVerified, previousNewly, previousPersisted, verified, newly, persisted uint64,
) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	snapshot := &tracker.snapshot
	if snapshot.VerifiedBytes < previousVerified || snapshot.NewlyVerifiedBytes < previousNewly ||
		snapshot.RestartReusableBytes < previousPersisted {
		snapshot.CountersExact = false
		tracker.publishLocked()
		return
	}
	snapshot.VerifiedBytes, snapshot.CountersExact = saturatingAdd(snapshot.VerifiedBytes-previousVerified, verified, snapshot.CountersExact)
	snapshot.NewlyVerifiedBytes, snapshot.CountersExact = saturatingAdd(snapshot.NewlyVerifiedBytes-previousNewly, newly, snapshot.CountersExact)
	snapshot.RestartReusableBytes, snapshot.CountersExact = saturatingAdd(snapshot.RestartReusableBytes-previousPersisted, persisted, snapshot.CountersExact)
	tracker.validateExactLocked()
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) acceptImmediateSettlement(saved SavedProgress, settlement FileSettlement, expectedSize uint64) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	// Verified ranges already replaced their hint at admission. A collision
	// alone says nothing about the hidden partial's validity.
	if _, verified := settlement.VerifiedProgress(); !verified && settlement.Kind() != FileCollision {
		tracker.resolveSavedLocked(saved)
	}
	tracker.acceptFileSettlementLocked(settlement, expectedSize)
}

func (tracker *receiveProgressTracker) acceptFileSettlement(
	settlement FileSettlement,
	expectedSize uint64,
) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.acceptFileSettlementLocked(settlement, expectedSize)
}

func (tracker *receiveProgressTracker) acceptFileSettlementLocked(settlement FileSettlement, expectedSize uint64) {
	outcomes := &tracker.snapshot.FileOutcomes
	switch settlement.Kind() {
	case FilePublished, FilePreviouslyPublished:
		if settlement.Kind() == FilePreviouslyPublished {
			tracker.recordHistoricalDeliveryLocked(expectedSize)
		} else {
			tracker.recordPublicationLocked(expectedSize)
		}
		if provenance, ok := settlement.PublicationProvenance(); ok {
			switch provenance {
			case FileDownloaded:
				outcomes.DownloadedFiles, tracker.snapshot.CountersExact = saturatingAdd(
					outcomes.DownloadedFiles, 1, tracker.snapshot.CountersExact,
				)
			case FileResumed:
				outcomes.ResumedFiles, tracker.snapshot.CountersExact = saturatingAdd(
					outcomes.ResumedFiles, 1, tracker.snapshot.CountersExact,
				)
			}
		}
	case FilePaused:
		outcomes.PausedFiles, tracker.snapshot.CountersExact = saturatingAdd(
			outcomes.PausedFiles, 1, tracker.snapshot.CountersExact,
		)
	case FileCollision:
		outcomes.CollisionFiles, tracker.snapshot.CountersExact = saturatingAdd(
			outcomes.CollisionFiles, 1, tracker.snapshot.CountersExact,
		)
	case FileItemBlocked:
		outcomes.ItemBlockedFiles, tracker.snapshot.CountersExact = saturatingAdd(
			outcomes.ItemBlockedFiles, 1, tracker.snapshot.CountersExact,
		)
		_, reason, hasReason := settlement.ItemBlock()
		if !hasReason {
			break
		}
		switch reason {
		case ItemBlockRevisionConflict:
			outcomes.RevisionConflictFiles, tracker.snapshot.CountersExact = saturatingAdd(
				outcomes.RevisionConflictFiles, 1, tracker.snapshot.CountersExact,
			)
		case ItemBlockCheckpointInvalid:
			outcomes.CheckpointInvalidFiles, tracker.snapshot.CountersExact = saturatingAdd(
				outcomes.CheckpointInvalidFiles, 1, tracker.snapshot.CountersExact,
			)
		case ItemBlockOwnedObjectUnknown:
			outcomes.OwnedObjectUnknownFiles, tracker.snapshot.CountersExact = saturatingAdd(
				outcomes.OwnedObjectUnknownFiles, 1, tracker.snapshot.CountersExact,
			)
		}
	case FileFailed:
		outcomes.FailedFiles, tracker.snapshot.CountersExact = saturatingAdd(
			outcomes.FailedFiles, 1, tracker.snapshot.CountersExact,
		)
	}
	for _, warning := range settlement.MetadataWarnings() {
		if warning == FileMetadataModifiedTime {
			outcomes.ModifiedTimeWarnings, tracker.snapshot.CountersExact = saturatingAdd(
				outcomes.ModifiedTimeWarnings, 1, tracker.snapshot.CountersExact,
			)
		}
	}
	tracker.validateExactLocked()
	tracker.publishLocked()
}

// acceptUnadmittedFileFailure records an isolated file failure that concluded
// before output admission (so no FileSettlement exists) while the job continues
// past the file.
func (tracker *receiveProgressTracker) acceptUnadmittedFileFailure() {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	outcomes := &tracker.snapshot.FileOutcomes
	outcomes.FailedFiles, tracker.snapshot.CountersExact = saturatingAdd(
		outcomes.FailedFiles, 1, tracker.snapshot.CountersExact,
	)
	tracker.validateExactLocked()
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) acceptHistoricalDelivery(delivery HistoricalDelivery, discoveredSize uint64, saved SavedProgress) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.resolveSavedLocked(saved)
	// Discovery may now advertise a different revision. Progress describes the
	// historical work fulfilled by this task, without opening that new revision.
	if tracker.snapshot.DiscoveredBytes >= discoveredSize {
		tracker.snapshot.DiscoveredBytes -= discoveredSize
		tracker.snapshot.DiscoveredBytes, tracker.snapshot.CountersExact = saturatingAdd(tracker.snapshot.DiscoveredBytes, delivery.Size, tracker.snapshot.CountersExact)
	} else {
		tracker.snapshot.CountersExact = false
	}
	tracker.recordHistoricalDeliveryLocked(delivery.Size)
	tracker.validateExactLocked()
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) recordHistoricalDeliveryLocked(size uint64) {
	outcomes := &tracker.snapshot.FileOutcomes
	outcomes.PreviouslyPublishedFiles, tracker.snapshot.CountersExact = saturatingAdd(
		outcomes.PreviouslyPublishedFiles, 1, tracker.snapshot.CountersExact,
	)
	tracker.snapshot.PreviouslyPublishedBytes, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.PreviouslyPublishedBytes, size, tracker.snapshot.CountersExact,
	)
	tracker.recordPublicationLocked(size)
}

func (tracker *receiveProgressTracker) recordPublicationLocked(size uint64) {
	tracker.snapshot.PublishedFiles, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.PublishedFiles, 1, tracker.snapshot.CountersExact,
	)
	tracker.snapshot.PublishedBytes, tracker.snapshot.CountersExact = saturatingAdd(
		tracker.snapshot.PublishedBytes, size, tracker.snapshot.CountersExact,
	)
}

func (tracker *receiveProgressTracker) setRevisionWait(snapshot revisionwait.Snapshot) {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.snapshot.CapacityWait = snapshot
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) failDiscovery() {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.snapshot.Discovery != DiscoveryOpen {
		return
	}
	tracker.snapshot.Discovery = DiscoveryFailed
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) finishDiscovery() {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.snapshot.Discovery != DiscoveryOpen {
		return
	}
	tracker.snapshot.Discovery = DiscoveryComplete
	tracker.publishLocked()
}

func (tracker *receiveProgressTracker) closeUpdates() {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.updates == nil {
		tracker.closed = true
		return
	}
	if tracker.closed {
		return
	}
	tracker.publishLocked()
	close(tracker.updates)
	tracker.closed = true
}

func (tracker *receiveProgressTracker) publishLocked() {
	if tracker.updates == nil || tracker.closed {
		return
	}
	select {
	case <-tracker.updates:
	default:
	}
	tracker.updates <- tracker.snapshot
}

func (tracker *receiveProgressTracker) Updates() <-chan ReceiveProgressSnapshot {
	return tracker.updates
}

func (tracker *receiveProgressTracker) snapshotValue() ReceiveProgressSnapshot {
	tracker.mu.RLock()
	defer tracker.mu.RUnlock()
	return tracker.snapshot
}

func (tracker *receiveProgressTracker) validateExactLocked() {
	if !tracker.snapshot.CountersExact {
		return
	}
	publishedOutcomes, exact := checkedAdd(
		tracker.snapshot.FileOutcomes.DownloadedFiles,
		tracker.snapshot.FileOutcomes.ResumedFiles,
	)
	publishedOutcomes, publishedExact := checkedAdd(publishedOutcomes, tracker.snapshot.FileOutcomes.PreviouslyPublishedFiles)
	completedBytes, completedExact := checkedAdd(tracker.snapshot.VerifiedBytes, tracker.snapshot.PreviouslyPublishedBytes)
	if !exact || !publishedExact || !completedExact ||
		tracker.snapshot.NewlyVerifiedBytes > tracker.snapshot.VerifiedBytes ||
		completedBytes > tracker.snapshot.DiscoveredBytes ||
		tracker.snapshot.PreviouslyPublishedBytes > tracker.snapshot.PublishedBytes ||
		tracker.snapshot.PublishedBytes > completedBytes ||
		tracker.snapshot.PublishedFiles > tracker.snapshot.DiscoveredFiles ||
		tracker.snapshot.PublishedFiles != publishedOutcomes {
		// Once an upstream authority violates an exact relationship, consumers must
		// not derive percentages or completion from a misleading exact snapshot.
		tracker.snapshot.CountersExact = false
	}
}

func saturatingAdd(current, delta uint64, exact bool) (uint64, bool) {
	if delta > math.MaxUint64-current {
		return math.MaxUint64, false
	}
	return current + delta, exact
}

func checkedAdd(left, right uint64) (uint64, bool) {
	if right > math.MaxUint64-left {
		return math.MaxUint64, false
	}
	return left + right, true
}

func rangeSetByteCount(ranges content.RangeSet) (uint64, bool) {
	var total uint64
	for _, current := range ranges.Ranges() {
		var exact bool
		total, exact = checkedAdd(total, current.Length())
		if !exact {
			return math.MaxUint64, false
		}
	}
	return total, true
}

// fileTransferProgress retains only the proof necessary to classify one
// unconfirmed write: a pending interval is in flight or written but not yet
// acknowledged, so its bytes may or may not have reached the output. The
// operation tracker therefore never becomes a second file/range manifest.
type fileTransferProgress struct {
	initial content.RangeSet
	// recovered tracks the subset of trusted ranges not newly verified in this
	// task, keeping readmission progress reconciliation exact across 2+ reopens.
	recovered      content.RangeSet
	persisted      VerifiedRanges
	persistedBytes uint64
	retainsRanges  bool
	trusted        VerifiedRanges
	pending        content.Range
	hasPending     bool
	transientEnd   uint64
}

func newFileTransferProgress(
	transaction FileTransaction,
	checkpoint VerifiedRanges,
	restart bool,
) (fileTransferProgress, uint64, bool) {
	if transaction == nil || checkpoint.Binding() != transaction.Binding() ||
		((checkpoint.Retention() == RangesAfterRestart) != restart) {
		return fileTransferProgress{}, 0, false
	}
	bytes, exact := rangeSetByteCount(checkpoint.Ranges())
	if !exact || bytes > transaction.Binding().ExactSize() {
		return fileTransferProgress{}, 0, false
	}
	progress := fileTransferProgress{
		initial: checkpoint.Ranges(), recovered: checkpoint.Ranges(),
		retainsRanges: checkpoint.Retention() != RangesTransient, trusted: checkpoint,
	}
	if restart {
		progress.persisted, progress.persistedBytes = checkpoint, bytes
	}
	return progress, bytes, true
}

func (progress *fileTransferProgress) observePersistence(value FileProgress) (uint64, bool) {
	persisted, ok := value.Persisted()
	if !ok {
		return 0, progress.persisted.retention == 0
	}
	if _, err := NewFileProgress(value.Accepted(), persisted); err != nil {
		return 0, false
	}
	if progress.persisted.retention != 0 &&
		(persisted.CheckpointGeneration() < progress.persisted.CheckpointGeneration() ||
			!rangesContain(persisted.Ranges(), progress.persisted.Ranges()) ||
			persisted.CheckpointGeneration() == progress.persisted.CheckpointGeneration() && !exactRangeSetsEqual(persisted.Ranges(), progress.persisted.Ranges())) {
		return 0, false
	}
	bytes, exact := rangeSetByteCount(persisted.Ranges())
	if !exact || bytes < progress.persistedBytes {
		return 0, false
	}
	delta := bytes - progress.persistedBytes
	progress.persisted, progress.persistedBytes = persisted, bytes
	return delta, true
}

func (progress *fileTransferProgress) beginPending(requested content.Range) bool {
	if progress == nil || progress.hasPending || requested.Offset >= requested.End {
		return false
	}
	progress.pending = requested
	progress.hasPending = true
	return true
}

func (progress *fileTransferProgress) acknowledge(
	transaction FileTransaction,
	next VerifiedRanges,
) (uint64, bool) {
	if progress == nil || !progress.hasPending {
		return 0, false
	}
	valid := checkpointExactlyAdvances(transaction, progress.trusted, progress.pending, next)
	if !progress.retainsRanges {
		valid = checkpointAcknowledgesTransientWrite(transaction, progress.trusted, next)
	}
	if !valid {
		return 0, false
	}
	return progress.acceptPending(next), true
}

func (progress *fileTransferProgress) reconcileSettlement(
	transaction FileTransaction,
	settlement FileSettlement,
) (uint64, bool) {
	checkpoint, hasCheckpoint := settlement.VerifiedProgress()
	if !hasCheckpoint {
		return 0, true
	}
	if transaction == nil || checkpoint.Binding() != transaction.Binding() ||
		(checkpoint.Retention() != progress.trusted.Retention() &&
			(checkpoint.Retention() != RangesAfterRestart || progress.trusted.Retention() != RangesInProcess)) {
		return 0, false
	}
	if keepsTrustedCoverage(checkpoint, progress.trusted) {
		// Keeping the trusted coverage declines any pending interval: bytes that
		// were in flight or written but unconfirmed never become progress.
		progress.trusted = checkpoint
		progress.pending, progress.hasPending = content.Range{}, false
		return 0, true
	}
	if !progress.hasPending {
		return 0, false
	}
	// Terminal persistence may use a different generation from in-process
	// acknowledgements. Coverage, not the two independent clocks, decides it.
	requested, _ := content.NewRangeSet([]content.Range{progress.pending})
	expected, mergeErr := MergeRanges(progress.trusted.Ranges(), requested)
	if mergeErr == nil && exactRangeSetsEqual(checkpoint.Ranges(), expected) {
		return progress.acceptPending(checkpoint), true
	}
	return 0, false
}

// keepsTrustedCoverage reports whether a settlement checkpoint covers exactly
// the trusted ranges. A settlement may take a fresh checkpoint, so within one
// retention kind the generation must not move backwards; restart and
// in-process generations are independent clocks and are not compared.
func keepsTrustedCoverage(checkpoint, trusted VerifiedRanges) bool {
	return exactRangeSetsEqual(checkpoint.Ranges(), trusted.Ranges()) &&
		(checkpoint.Retention() != trusted.Retention() ||
			checkpoint.CheckpointGeneration() >= trusted.CheckpointGeneration())
}

func (progress *fileTransferProgress) acceptPending(next VerifiedRanges) uint64 {
	delta := progress.pending.Length()
	if !progress.retainsRanges {
		progress.transientEnd = progress.pending.End
	}
	progress.trusted = next
	progress.pending = content.Range{}
	progress.hasPending = false
	return delta
}

// DiagnosticName belongs to the source vocabulary; recorders accept new values.
func (value DiscoveryStatus) DiagnosticName() string {
	switch value {
	case DiscoveryOpen:
		return "open"
	case DiscoveryComplete:
		return "complete"
	case DiscoveryFailed:
		return "failed"
	default:
		return "unknown_" + strconv.FormatUint(uint64(value), 10)
	}
}
