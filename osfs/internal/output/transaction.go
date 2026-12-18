package output

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

const (
	// SmallFileThreshold separates single-shot small files (0 per-file fsync on
	// the hot path; batched journal sync) from large files that stream range
	// checkpoints to disk during transfer.
	SmallFileThreshold   uint64 = 8 << 20 // 8 MiB
	LargeCheckpointBytes uint64 = 8 << 20 // 8 MiB
	// LargeCheckpointInterval caps checkpoint lag during slow trickle writes
	// without spawning background idle timers; it is checked passively in Accept
	// while Pause and Commit flush any remaining bytes on stall, stop, or finish.
	LargeCheckpointInterval             = 2 * time.Second
	publicationFingerprintDomain        = "windshare/publication-samples/v1\x00"
	stageRangeFingerprintDomain         = "windshare/stage-range-samples/v1\x00"
	stageSampleBytes             uint64 = 4096
)

var errStageSizeMismatch = errors.New("osfs: staged file size does not match expected length")

// samplePublicationFingerprint hashes the file size together with up to three
// 4 KiB slices (head, middle, tail). It provides bounded O(1) reconciliation
// evidence for an interrupted publish, never authority to overwrite or delete
// an existing destination file.
func samplePublicationFingerprint(reader io.ReaderAt, size uint64) ([stageFingerprintBytes]byte, error) {
	h := sha256.New()
	_, _ = h.Write([]byte(publicationFingerprintDomain))
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], size)
	_, _ = h.Write(encoded[:])

	length := min(size, stageSampleBytes)
	if length > 0 {
		offsets := [3]uint64{0, (size - length) / 2, size - length}
		prev := ^uint64(0)
		buf := make([]byte, length)
		for _, off := range offsets {
			if off == prev {
				continue
			}
			prev = off
			n, err := reader.ReadAt(buf, int64(off))
			if n != len(buf) || (err != nil && !errors.Is(err, io.EOF)) {
				if err == nil {
					err = io.ErrUnexpectedEOF
				}
				return [stageFingerprintBytes]byte{}, err
			}
			binary.BigEndian.PutUint64(encoded[:], off)
			_, _ = h.Write(encoded[:])
			_, _ = h.Write(buf)
		}
	}
	var sum [stageFingerprintBytes]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// stageRangeSampleWindows chooses up to three deduplicated <=4 KiB slices
// strictly inside ranges (head, covered midpoint, tail) so sampling never reads
// unwritten holes between non-contiguous ranges.
func stageRangeSampleWindows(ranges []content.Range) []content.Range {
	total := rangeTotalBytes(ranges)
	if total == 0 {
		return nil
	}
	var windows []content.Range
	appendUnique := func(candidate content.Range) {
		if candidate.End <= candidate.Offset {
			return
		}
		if slices.Contains(windows, candidate) {
			return
		}
		windows = append(windows, candidate)
	}

	first := ranges[0]
	appendUnique(content.Range{
		Offset: first.Offset,
		End:    first.Offset + min(first.End-first.Offset, stageSampleBytes),
	})

	midPos := total / 2
	var acc uint64
	for _, r := range ranges {
		span := r.End - r.Offset
		if midPos < acc+span {
			length := min(span, stageSampleBytes)
			anchor := r.Offset + (midPos - acc)
			half := length / 2
			var start uint64
			switch {
			case anchor <= r.Offset+half:
				start = r.Offset
			case r.End-(anchor-half) < length:
				start = r.End - length
			default:
				start = anchor - half
			}
			appendUnique(content.Range{Offset: start, End: start + length})
			break
		}
		acc += span
	}

	last := ranges[len(ranges)-1]
	tailLen := min(last.End-last.Offset, stageSampleBytes)
	appendUnique(content.Range{
		Offset: last.End - tailLen,
		End:    last.End,
	})
	return windows
}

// sampleStageRangesFingerprint binds covered range geometry to up to three
// 4 KiB slices sampled strictly inside ranges. Omitting total file length and
// mtime preserves crash recovery after later in-place writes while catching
// restored, sync-replaced, or zeroed staging files in bounded O(1) I/O.
func sampleStageRangesFingerprint(reader io.ReaderAt, ranges []content.Range) ([stageFingerprintBytes]byte, error) {
	for _, r := range ranges {
		if r.Offset >= r.End {
			return [stageFingerprintBytes]byte{}, content.ErrNonCanonicalRange
		}
	}
	windows := stageRangeSampleWindows(ranges)
	if len(windows) == 0 {
		return [stageFingerprintBytes]byte{}, nil
	}
	h := sha256.New()
	_, _ = h.Write([]byte(stageRangeFingerprintDomain))
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], uint64(len(ranges)))
	_, _ = h.Write(encoded[:])
	for _, r := range ranges {
		binary.BigEndian.PutUint64(encoded[:], r.Offset)
		_, _ = h.Write(encoded[:])
		binary.BigEndian.PutUint64(encoded[:], r.End)
		_, _ = h.Write(encoded[:])
	}
	buf := make([]byte, stageSampleBytes)
	for _, w := range windows {
		slice := buf[:w.End-w.Offset]
		n, err := reader.ReadAt(slice, int64(w.Offset))
		if n != len(slice) || (err != nil && !errors.Is(err, io.EOF)) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return [stageFingerprintBytes]byte{}, err
		}
		binary.BigEndian.PutUint64(encoded[:], w.Offset)
		_, _ = h.Write(encoded[:])
		binary.BigEndian.PutUint64(encoded[:], uint64(len(slice)))
		_, _ = h.Write(encoded[:])
		_, _ = h.Write(slice)
	}
	var sum [stageFingerprintBytes]byte
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func verifyStagedFileSize(f *os.File, expected uint64) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || uint64(info.Size()) != expected {
		return errStageSizeMismatch
	}
	return nil
}

type fileTransaction struct {
	session       *Session
	binding       transfer.MaterializedFileBinding
	canonicalPath string
	parentState   *dirState
	parentDir     *containerfs.Dir
	physLeaf      string
	exactSize     uint64

	mu               sync.Mutex
	stage            containerfs.StagedFile
	accepted         content.RangeSet
	acceptedGen      uint64
	persisted        content.RangeSet
	persistedGen     uint64
	resumedBytes     uint64
	unpersistedBytes uint64
	lastCheckpoint   time.Time
	settled          bool
}

var _ transfer.FileTransaction = (*fileTransaction)(nil)

func newFileTransaction(
	session *Session,
	binding transfer.MaterializedFileBinding,
	canonicalPath string,
	parent fileParent,
	physLeaf string,
	stage containerfs.StagedFile,
	persisted content.RangeSet,
	persistedGen uint64,
) *fileTransaction {
	return &fileTransaction{
		session:        session,
		binding:        binding,
		canonicalPath:  canonicalPath,
		parentState:    parent.state,
		parentDir:      parent.dir,
		physLeaf:       physLeaf,
		exactSize:      binding.ExactSize(),
		stage:          stage,
		accepted:       persisted,
		acceptedGen:    persistedGen,
		persisted:      persisted,
		persistedGen:   persistedGen,
		resumedBytes:   rangeTotalBytes(persisted.Ranges()),
		lastCheckpoint: session.authority.now(),
	}
}

func (tx *fileTransaction) Binding() transfer.MaterializedFileBinding { return tx.binding }

func (tx *fileTransaction) WriteRange(ctx context.Context, offset uint64, data []byte) error {
	if ctx == nil {
		return transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.settled || tx.stage.Closed() {
		return transfer.ErrInvalidOutputBinding
	}
	if offset > tx.exactSize || uint64(len(data)) > tx.exactSize-offset {
		return ErrOutOfRange
	}
	if len(data) == 0 {
		return nil
	}
	added, err := content.NewRangeSet([]content.Range{{Offset: offset, End: offset + uint64(len(data))}})
	if err != nil {
		return err
	}
	merged, err := transfer.MergeRanges(tx.accepted, added)
	if err != nil {
		return err
	}
	firstRetryWrite := tx.stage.PendingRetry()
	if err := tx.stage.WriteAt(data, int64(offset), publicFileMode); err != nil {
		return wrapFileFault(ctx, transferfault.OutputStateIO, "write staged file range", err)
	}
	tx.accepted = merged
	tx.unpersistedBytes += uint64(len(data))
	if firstRetryWrite {
		// Waiting for Accept or Commit would leave our own file occupying a
		// slot that recovery must still treat as unowned after a restart.
		if err := tx.persistLocked(); err != nil {
			cause := tx.abortRetryCreationLocked(err)
			return DiagnoseFailure(FailureCheckpoint, wrapFileFaultError(transferfault.OutputStateIO, "checkpoint first retry range", cause))
		}
		tx.session.traceCheckpointDecision(tx.binding.FileID(), "persisted", "retry_first_range", nil)
	}
	return nil
}

func (tx *fileTransaction) abortRetryCreationLocked(cause error) error {
	// Before the first durable record, only the original writer can roll
	// back the create. Preserve a replacement or externally resized file.
	if err := verifyStagedFileSize(tx.stage.File(), maxRangeEnd(tx.accepted.Ranges())); err != nil {
		cause = errors.Join(cause, err, tx.stage.Close())
	} else {
		cause = errors.Join(cause, tx.stage.AbortCreation())
	}
	tx.session.traceCheckpointDecision(tx.binding.FileID(), "failed", "retry_creation", cause)
	return cause
}

func (tx *fileTransaction) Accept(ctx context.Context) (transfer.FileProgress, error) {
	if ctx == nil {
		return transfer.FileProgress{}, transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		return transfer.FileProgress{}, err
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.settled || tx.stage.Closed() {
		return transfer.FileProgress{}, transfer.ErrInvalidOutputBinding
	}

	// Only large files flush periodic checkpoints during transfer; small files
	// skip intermediate fsyncs and commit in one atomic rename.
	if tx.exactSize >= SmallFileThreshold && tx.unpersistedBytes > 0 {
		now := tx.session.authority.now()
		if tx.unpersistedBytes >= LargeCheckpointBytes || now.Sub(tx.lastCheckpoint) >= LargeCheckpointInterval {
			if err := tx.persistLocked(); err != nil {
				return transfer.FileProgress{}, DiagnoseFailure(FailureCheckpoint, wrapFileFault(ctx, transferfault.OutputStateIO, "checkpoint large file", err))
			}
		}
	}

	// In-process acknowledgements and restart-durable checkpoints advance on
	// independent monotonic clocks so small files can acknowledge ranges without
	// per-chunk fsync while still honoring the DurabilityProcessRestart contract.
	tx.acceptedGen++
	inProc, err := transfer.VerifyProcessRanges(tx.binding, transfer.CheckpointGeneration(tx.acceptedGen), tx.accepted)
	if err != nil {
		return transfer.FileProgress{}, err
	}
	durable, err := transfer.VerifyRestartRanges(tx.binding, transfer.CheckpointGeneration(tx.persistedGen), tx.persisted)
	if err != nil {
		return transfer.FileProgress{}, err
	}
	return transfer.NewFileProgress(inProc, durable)
}

func (tx *fileTransaction) Checkpoint(ctx context.Context) (transfer.VerifiedRanges, error) {
	if ctx == nil {
		return transfer.VerifiedRanges{}, transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		return transfer.VerifiedRanges{}, err
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.settled || tx.stage.Closed() {
		return transfer.VerifiedRanges{}, transfer.ErrInvalidOutputBinding
	}
	if tx.stage.File() != nil && (tx.unpersistedBytes > 0 || tx.persistedGen == 0) {
		if err := tx.persistLocked(); err != nil {
			return transfer.VerifiedRanges{}, DiagnoseFailure(FailureCheckpoint, wrapFileFault(ctx, transferfault.OutputStateIO, "checkpoint file", err))
		}
	}
	return transfer.VerifyRestartRanges(tx.binding, transfer.CheckpointGeneration(tx.persistedGen), tx.persisted)
}

func (tx *fileTransaction) persistLocked() error {
	if err := tx.stage.File().Sync(); err != nil {
		return err
	}
	ranges := tx.accepted.Ranges()
	info, err := tx.stage.File().Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 ||
		uint64(info.Size()) < maxRangeEnd(ranges) || uint64(info.Size()) > tx.exactSize {
		return errStageSizeMismatch
	}
	fp, err := sampleStageRangesFingerprint(tx.stage.File(), ranges)
	if err != nil {
		return err
	}
	partial := newPartialEntry(tx.binding, tx.canonicalPath, tx.stage.Name())
	partial.CheckpointGen = tx.persistedGen + 1
	partial.Ranges = ranges
	partial.Fingerprint = fp
	if err := tx.session.op.journal.recordPartial(partial, true); err != nil {
		return err
	}
	// Advance durability state only after the journal append and sync succeed so
	// a failed checkpoint never reports unpersisted progress or suppresses retry.
	tx.persistedGen = partial.CheckpointGen
	tx.persisted = tx.accepted
	tx.unpersistedBytes = 0
	tx.lastCheckpoint = tx.session.authority.now()
	return nil
}

func (tx *fileTransaction) Commit(ctx context.Context) (transfer.FileSettlement, error) {
	if ctx == nil {
		return transfer.FileSettlement{}, transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		return transfer.FileSettlement{}, err
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.settled || tx.stage.Closed() {
		return transfer.FileSettlement{}, transfer.ErrInvalidOutputBinding
	}
	if !transfer.RangesCoverFile(tx.exactSize, tx.accepted) {
		return transfer.FileSettlement{}, transfer.ErrIncompleteMaterializationFile
	}

	// Empty retries have no first range. The publishing intent itself can
	// replace their guard without a redundant empty checkpoint.
	emptyRetry := tx.stage.PendingRetry()
	if err := tx.stage.EnsureWriter(publicFileMode); err != nil {
		return transfer.FileSettlement{}, wrapFileFault(ctx, transferfault.OutputStateIO, "create empty retry stage", err)
	}
	isLarge := tx.exactSize >= SmallFileThreshold
	durablePublish := isLarge || tx.persistedGen > 0 || emptyRetry

	pubEntry, warnings, err := tx.prepareStageForPublishLocked(ctx, durablePublish)
	if err != nil {
		if emptyRetry && !tx.stage.Closed() {
			err = tx.abortRetryCreationLocked(err)
		}
		return transfer.FileSettlement{}, err
	}

	if durablePublish {
		// A crash between rename and receipt can only be reconciled with a
		// durable publishing intent and fingerprint.
		if err := tx.session.op.journal.recordPublishing(pubEntry, true); err != nil {
			if emptyRetry {
				err = tx.abortRetryCreationLocked(err)
			} else {
				err = errors.Join(err, tx.stage.Close())
			}
			return transfer.FileSettlement{}, DiagnoseFailure(FailureDurability, wrapFileFaultError(transferfault.OutputStateIO, "record publishing intent", err))
		}
	}

	publishErr := tx.stage.Publish(tx.parentDir, tx.physLeaf)
	if errors.Is(publishErr, ErrNamespaceCollision) || errors.Is(publishErr, fs.ErrExist) {
		return tx.settleCommitCollisionLocked(durablePublish)
	}
	closeErr := tx.stage.Close()
	switch {
	case errors.Is(publishErr, errPublicationUnverified):
		return tx.blockStageLocked("publish_file", transfer.ItemBlockPublicationAmbiguous, closeErr)
	case errors.Is(publishErr, errStageDisplaced):
		return tx.blockStageLocked("publish_file", transfer.ItemBlockOwnedObjectUnknown, closeErr)
	case publishErr != nil || closeErr != nil:
		return transfer.FileSettlement{}, wrapFileFault(ctx, transferfault.OutputStateIO, "publish file", errors.Join(publishErr, closeErr))
	}

	desc := tx.binding.Descriptor()
	if err := tx.session.op.journal.recordDelivered(deliveredEntry{
		FileID:    desc.FileID(),
		Path:      tx.canonicalPath,
		Revision:  desc.FileRevision(),
		ExactSize: tx.exactSize,
	}, isLarge); err != nil {
		return transfer.FileSettlement{}, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "record delivery receipt", err))
	}

	return tx.settlePublishedLocked(warnings)
}

func (tx *fileTransaction) prepareStageForPublishLocked(
	ctx context.Context,
	durablePublish bool,
) (publishingEntry, []transfer.FileMetadataWarning, error) {
	if err := verifyStagedFileSize(tx.stage.File(), tx.exactSize); err != nil {
		// Detach the corrupted stage so PauseTree does not checkpoint an
		// externally resized .part after Commit refuses to publish it.
		_ = tx.stage.Close()
		tx.settled = true
		tx.session.releaseActiveFile(tx.canonicalPath, tx)
		return publishingEntry{}, nil, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "verify staged file size", err))
	}
	var pubEntry publishingEntry
	if durablePublish {
		fp, err := samplePublicationFingerprint(tx.stage.File(), tx.exactSize)
		if err != nil {
			return publishingEntry{}, nil, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "fingerprint staged file", err))
		}
		pubID, err := tx.session.identifyFile(tx.stage.File())
		if err != nil {
			return publishingEntry{}, nil, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "identify staged file", err))
		}
		desc := tx.binding.Descriptor()
		pubEntry = publishingEntry{
			FileID:              desc.FileID(),
			Path:                tx.canonicalPath,
			Revision:            desc.FileRevision(),
			Metadata:            desc.SourceMetadata(),
			ExactSize:           tx.exactSize,
			PartName:            tx.stage.Name(),
			CheckpointGen:       tx.persistedGen + 1,
			Fingerprint:         fp,
			PublicationIdentity: pubID,
		}
	}

	var warnings []transfer.FileMetadataWarning
	if mod := tx.binding.Descriptor().ModifiedTime(); mod.Present() {
		if err := setFileModifiedTimeCatalog(tx.stage.File(), mod); err != nil {
			warnings = append(warnings, transfer.FileMetadataModifiedTime)
		}
	}

	if durablePublish {
		if err := tx.stage.File().Sync(); err != nil {
			return publishingEntry{}, nil, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "sync staged file", err))
		}
	}

	return pubEntry, warnings, nil
}

func (tx *fileTransaction) blockStageLocked(operation string, reason transfer.ItemBlockReason, closeErr error) (transfer.FileSettlement, error) {
	desc := tx.binding.Descriptor()
	emitTrace(tx.session.authority.diagnostics, traceEvent{
		component:          "file",
		operation:          operation,
		decision:           "blocked",
		checkpointDecision: reason.DiagnosticName(),
		operationID:        tx.session.intent.OperationID(),
		intentDigest:       tx.session.intent.Digest(),
		sessionID:          tx.session.sessionID,
		fileID:             desc.FileID(),
	})
	// Supersede even a durable publishing intent. A replacement with identical
	// samples must not be adopted as a completed file or a reusable checkpoint.
	partial := newPartialEntry(tx.binding, tx.canonicalPath, tx.stage.Name())
	partial.CheckpointGen = tx.persistedGen + 1
	partial.BlockedReason = reason
	err := tx.session.op.journal.recordPartial(partial, true)
	if err = errors.Join(err, closeErr); err != nil {
		return transfer.FileSettlement{}, DiagnoseFailure(FailureDurability, wrapFileFaultError(transferfault.OutputStateIO, "record stage block", err))
	}
	ref, err := transfer.NewMaterializationStateRef(tx.session.sessionID, tx.binding.Target().Locator().Digest())
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	settlement, err := transfer.NewTransactionItemBlockedFileSettlement(tx.binding, ref, reason)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	tx.settled = true
	tx.session.recordSettledOutcome(tx.canonicalPath, tx, settledFileOutcome{
		fileID:          desc.FileID(),
		revision:        desc.FileRevision(),
		kind:            transfer.FileItemBlocked,
		itemBlockReason: reason,
	})
	return settlement, nil
}

func (tx *fileTransaction) settleCommitCollisionLocked(durablePublish bool) (transfer.FileSettlement, error) {
	// The durable intent already contains the complete fingerprint. For a
	// one-shot file, checkpoint the writer itself while we still own it.
	if !durablePublish {
		if err := tx.persistLocked(); err != nil {
			// The destination collision remains authoritative even if we cannot
			// save a reusable checkpoint for the retry.
			nativeClass, _ := ClassifyNativeError(err)
			emitTrace(tx.session.authority.diagnostics, traceEvent{
				component:          "file",
				operation:          "publish_file",
				decision:           "collision",
				checkpointDecision: "checkpoint_failed",
				failed:             true,
				failureStage:       FailureCheckpoint,
				nativeClass:        nativeClass,
				operationID:        tx.session.intent.OperationID(),
				intentDigest:       tx.session.intent.Digest(),
				sessionID:          tx.session.sessionID,
				fileID:             tx.binding.FileID(),
			})
		}
	}
	if err := tx.stage.Close(); err != nil {
		return transfer.FileSettlement{}, wrapFileFaultError(transferfault.OutputStateIO, "close staged file", err)
	}
	settlement, err := transfer.NewTransactionCollisionFileSettlement(tx.binding)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	tx.settled = true
	tx.session.recordSettledOutcome(tx.canonicalPath, tx, settledFileOutcome{
		fileID:   tx.binding.FileID(),
		revision: tx.binding.FileRevision(),
		kind:     transfer.FileCollision,
		bound:    true,
	})
	return settlement, nil
}

func (tx *fileTransaction) settlePublishedLocked(warnings []transfer.FileMetadataWarning) (transfer.FileSettlement, error) {
	commitGen := tx.persistedGen + 1
	verified, err := transfer.VerifyRestartRanges(tx.binding, transfer.CheckpointGeneration(commitGen), tx.accepted)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	settlement, err := transfer.NewVerifiedFileSettlement(transfer.FilePublished, verified)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	provenance := transfer.FileDownloaded
	if tx.resumedBytes > 0 {
		provenance = transfer.FileResumed
	}
	settlement, err = settlement.WithPublicationProvenance(provenance)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	if len(warnings) > 0 {
		settlement, err = settlement.WithMetadataWarnings(warnings)
		if err != nil {
			return transfer.FileSettlement{}, err
		}
	}
	tx.settled = true
	// Delivery receipt is already recorded in op.journal; release the active
	// slot without retaining a per-file FileSettlement copy in Session.
	tx.session.releaseActiveFile(tx.canonicalPath, tx)
	return settlement, nil
}

func (tx *fileTransaction) hasJournalPartialLocked() bool {
	if tx.session == nil || tx.session.op == nil || tx.session.op.journal == nil {
		return false
	}
	_, ok := tx.session.op.journal.lookupPartial(tx.canonicalPath)
	return ok
}

func (tx *fileTransaction) persistAndCloseForPauseLocked() error {
	var persistErr error
	if tx.stage.File() != nil && (tx.unpersistedBytes > 0 || (tx.persistedGen == 0 && !tx.accepted.IsEmpty())) {
		persistErr = tx.persistLocked()
	}
	if tx.persistedGen == 0 && tx.stage.File() != nil && tx.stage.Dir() != nil &&
		!errors.Is(persistErr, errStageSizeMismatch) && !tx.hasJournalPartialLocked() {
		// No journal partial record references this freshly created .part file
		// (either zero ranges were accepted or the first checkpoint failed before
		// applying a partial record, e.g. ENOSPC). Unlink best-effort so pausing
		// on a full volume does not leak space without turning transient unlink
		// failures into durability errors or masking the original persistErr.
		_ = containerfs.UnlinkVerifiedFile(tx.stage.Dir(), tx.stage.Name(), tx.stage.File())
	}
	return errors.Join(persistErr, tx.stage.Close())
}

func (tx *fileTransaction) Pause(ctx context.Context) (transfer.FileSettlement, error) {
	if ctx == nil {
		return transfer.FileSettlement{}, transfer.ErrInvalidOutputBinding
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.settled {
		return transfer.FileSettlement{}, transfer.ErrInvalidOutputBinding
	}
	if persistErr := tx.persistAndCloseForPauseLocked(); persistErr != nil {
		tx.settled = true
		// Detach the closed transaction so a subsequent PauseTree does not
		// re-enter Pause and turn a durability error into an invalid-binding fault.
		tx.session.releaseActiveFile(tx.canonicalPath, tx)
		return transfer.FileSettlement{}, DiagnoseFailure(FailureDurability, wrapFileFaultError(transferfault.OutputStateIO, "pause staged file", persistErr))
	}
	verified, err := transfer.VerifyRestartRanges(tx.binding, transfer.CheckpointGeneration(tx.persistedGen), tx.persisted)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	settlement, err := transfer.NewVerifiedFileSettlement(transfer.FilePaused, verified)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	tx.settled = true
	// Paused files remain resumable within the same session (e.g. revision reopen).
	tx.session.releaseActiveFile(tx.canonicalPath, tx)
	return settlement, nil
}

// pauseForSessionClose drains an active transaction snapshotted by Session.PauseTree.
// Because PauseTree releases s.mu before acquiring tx.mu (lock order: tx.mu -> s.mu),
// a concurrent Commit/Pause/Retire may settle and detach tx before this call runs;
// observing tx.settled under tx.mu is therefore an expected no-op rather than a
// caller contract violation.
func (tx *fileTransaction) pauseForSessionClose() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.settled {
		return nil
	}
	persistErr := tx.persistAndCloseForPauseLocked()
	tx.settled = true
	tx.session.releaseActiveFile(tx.canonicalPath, tx)
	if persistErr != nil {
		return wrapOutputFaultError(transferfault.OutputStateIO, "pause staged file", persistErr)
	}
	return nil
}

func (tx *fileTransaction) Retire(ctx context.Context) (transfer.FileSettlement, error) {
	if ctx == nil {
		return transfer.FileSettlement{}, transfer.ErrInvalidOutputBinding
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.settled {
		return transfer.FileSettlement{}, transfer.ErrInvalidOutputBinding
	}
	removeErr := tx.stage.Retire()
	closeErr := tx.stage.Close()
	if errors.Is(removeErr, errStageDisplaced) {
		return tx.blockStageLocked("retire_file", transfer.ItemBlockOwnedObjectUnknown, closeErr)
	}
	if err := errors.Join(removeErr, closeErr); err != nil {
		return transfer.FileSettlement{}, wrapFileFaultError(transferfault.OutputStateIO, "retire staged file", err)
	}
	if err := tx.session.op.journal.recordRetired(tx.binding.FileID(), tx.canonicalPath); err != nil {
		return transfer.FileSettlement{}, wrapFileFaultError(transferfault.OutputStateIO, "retire staged file", err)
	}
	settlement, err := transfer.NewFailedFileSettlement(tx.binding)
	if err != nil {
		return transfer.FileSettlement{}, err
	}
	tx.settled = true
	tx.session.recordSettledOutcome(tx.canonicalPath, tx, settledFileOutcome{
		fileID:   tx.binding.FileID(),
		revision: tx.binding.FileRevision(),
		kind:     transfer.FileFailed,
		bound:    true,
	})
	return settlement, nil
}
