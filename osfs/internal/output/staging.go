package output

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

const (
	attemptPrefix  = "attempt"
	attemptIDBytes = 16
)

type stageOwnership uint8

const (
	stagePending stageOwnership = iota
	stageCreated
	stageRecovered
	stageDisplaced
)

// An interrupted writer can explain the entire file seen on reopen. After a
// clean pause only the previously recorded portion belongs to the download.
type stageOrigin struct {
	size, owned uint64
}

// The writer's authority is independent of how many bytes survived a sync.
// A retry protects the old name until it acquires a different exclusive writer.
type transactionStage struct {
	containerfs.StagedFile
	ownership   stageOwnership
	origin      stageOrigin
	guardedName string
	identity    *nativeObjectID
}

func (s *transactionStage) writable() bool {
	return !s.Closed() && s.ownership != stageDisplaced
}

func (tx *fileTransaction) checkpointIdentityLocked() (nativeObjectID, error) {
	// A successful empty ID is a volume capability. Never cache a failed
	// lookup, so a subsequent checkpoint can retry on the same writer.
	if tx.stage.identity == nil {
		id, err := tx.session.identifyFile(tx.stage.File())
		if err != nil {
			tx.session.traceCheckpointDecision(tx.binding.FileID(), "retained", "stage_identity_failed", err)
			return "", err
		}
		tx.stage.identity = &id
	}
	return *tx.stage.identity, nil
}

func (tx *fileTransaction) retireStageLocked() error {
	j := tx.session.op.journal
	if tx.stage.Closed() && tx.stage.ownership != stageDisplaced {
		return fs.ErrClosed
	}
	switch tx.stage.ownership {
	case stagePending:
		if err := tx.checkRetryGuardLocked(); err != nil {
			return err
		}
	case stageRecovered:
		// This handle was admitted from an ordinary checkpoint. A known
		// replacement still vetoes retirement even on a sample match.
		proof := j.evidenceFor(tx.binding.FileID(), tx.canonicalPath, tx.stage.Name())
		if proof.generation == 0 {
			return errStageDisplaced
		}
		verdict, err := proof.verify(tx.stage.File(), tx.session.identifyFile)
		if err != nil {
			return err
		}
		if !verdict.matches() {
			return errStageDisplaced
		}
	case stageDisplaced:
		return errStageDisplaced
	}
	err := j.mutateStage(tx.stage.Retire)
	if errors.Is(err, errStageDisplaced) {
		tx.stage.ownership = stageDisplaced
	}
	return err
}

func journalAdmissionFailure(err error) error {
	return DiagnoseFailure(FailureDurability, wrapOutputFaultError(transferfault.OutputStateIO, "task journal unavailable", err))
}

func (tx *fileTransaction) recordStageBlockLocked(reason transfer.ItemBlockReason) error {
	name := tx.stage.Name()
	if tx.stage.ownership == stagePending {
		name = tx.stage.guardedName
	}
	return tx.session.op.journal.recordGuard(stageGuard{
		FileID: tx.binding.FileID(), Path: tx.canonicalPath, PartName: name, Reason: reason,
	})
}

func (s *Session) beginFreshFileLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf string,
) (transfer.FileStart, error) {
	target := file.Target()
	canonicalPath := file.MaterializationRelativePath().String()

	occupied, statErr := destinationOccupied(ctx, parent.dir, physLeaf)
	if statErr != nil {
		return transfer.FileStart{}, statErr
	}
	if occupied {
		return s.settleCollisionLocked(canonicalPath, target)
	}

	partName := partFileName(target.FileID(), target.Locator().Digest())
	return s.createStageLocked(ctx, binding, canonicalPath, parent, physLeaf, partName)
}

func (s *Session) createStageLocked(
	ctx context.Context, binding transfer.MaterializedFileBinding, canonicalPath string,
	parent fileParent, physLeaf, partName string,
) (transfer.FileStart, error) {
	stage := containerfs.NewStagedFile(s.op.opDir, partName, nil)
	create := func() error { return stage.EnsureWriter(publicFileMode) }
	err := s.op.journal.mutateStage(create)
	if errors.Is(err, fs.ErrExist) {
		// An unjournaled entry could be a crash remnant or a replacement. Neither
		// its name nor its size gives a new writer permission to unlink it.
		stage, err = s.newAttemptLocked()
		if err == nil {
			s.traceCheckpointDecision(binding.FileID(), "retained", "occupied_stage", nil)
			err = s.op.journal.mutateStage(create)
		}
	}
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "create staged file", err)
	}
	return s.startEmptyFileLocked(binding, canonicalPath, parent, physLeaf, transactionStage{StagedFile: stage, ownership: stageCreated})
}

// A pending guard must survive loss of the attempt's first journal record.
// Only a checkpoint or publishing intent binds this independent name to data.
func (s *Session) newAttemptLocked() (containerfs.StagedFile, error) {
	var id [attemptIDBytes]byte
	if _, err := io.ReadFull(s.authority.random, id[:]); err != nil {
		return containerfs.StagedFile{}, err
	}
	return containerfs.NewStagedFile(s.op.opDir, attemptPrefix+"-"+hex.EncodeToString(id[:])+".part", nil), nil
}

func (s *Session) beginGuardedRetryLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf, guardedName string,
	reason transfer.ItemBlockReason,
) (transfer.FileStart, error) {
	target := binding.Target()
	path := target.Locator().CanonicalPath()
	guard := stageGuard{FileID: binding.FileID(), Path: path, PartName: guardedName, Reason: reason}
	kind, _, err := containerfs.LstatChild(s.op.opDir, guardedName)
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect blocked stage", err)
	}
	if kind == containerfs.EntryRegularFile && reason != transfer.ItemBlockPublicationAmbiguous {
		if start, handled, err := s.restoreGuardedStageLocked(ctx, file, binding, parent, physLeaf, guard); handled {
			return start, err
		}
	}
	if kind != containerfs.EntryAbsent {
		if reason == 0 || (kind != containerfs.EntryRegularFile && reason == transfer.ItemBlockCheckpointInvalid) {
			if err := s.recordStageConflict(ctx, &guard, stageIdentityConflict); err != nil {
				return transfer.FileStart{}, err
			}
		}
		return s.blockFileLocked(path, target, guard.Reason)
	}
	occupied, err := destinationOccupied(ctx, parent.dir, physLeaf)
	if err != nil {
		return transfer.FileStart{}, err
	}
	if occupied && reason == transfer.ItemBlockPublicationAmbiguous {
		return s.blockFileLocked(path, target, reason)
	}
	// An occupied destination can prevent a new writer. The old checkpoint
	// still lost its backing file and must no longer count as saved bytes.
	if err := s.recordPendingRetry(ctx, guard); err != nil {
		return transfer.FileStart{}, err
	}
	if occupied {
		s.traceCheckpointDecision(guard.FileID, "collision", "missing_stage_collision", nil)
		return s.settleCollisionLocked(path, target)
	}
	stage, err := s.newAttemptLocked()
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "allocate retry stage", err)
	}
	s.traceCheckpointDecision(guard.FileID, "reconciled", "retry_pending", nil)
	return s.startEmptyFileLocked(binding, path, parent, physLeaf, transactionStage{StagedFile: stage, ownership: stagePending, guardedName: guardedName})
}

func (s *Session) recordPendingRetry(ctx context.Context, guard stageGuard) error {
	guard.Reason = 0
	if err := s.op.journal.recordGuard(guard); err != nil {
		s.traceCheckpointDecision(guard.FileID, "failed", "retry_pending", err)
		return DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "record pending retry", err))
	}
	return nil
}

func (s *Session) startEmptyFileLocked(
	binding transfer.MaterializedFileBinding,
	canonicalPath string,
	parent fileParent,
	physLeaf string,
	stage transactionStage,
) (transfer.FileStart, error) {
	emptyRanges, _ := content.NewRangeSet(nil)
	durable, err := transfer.VerifyRestartRanges(binding, 0, emptyRanges)
	if err != nil {
		return transfer.FileStart{}, errors.Join(err, stage.AbortCreation())
	}
	tx := newFileTransaction(s, binding, canonicalPath, parent, physLeaf, stage, emptyRanges, 0)
	start, err := transfer.NewFileTransactionStart(tx, durable)
	if err != nil {
		return transfer.FileStart{}, errors.Join(err, stage.AbortCreation())
	}
	s.registerActiveFileLocked(canonicalPath, tx)
	return start, nil
}

// Admission can precede the first byte by an arbitrary interval. If the
// protected entry reappears, keep its guard until the user resolves it.
func (tx *fileTransaction) checkRetryGuardLocked() error {
	if tx.stage.ownership != stagePending {
		return nil
	}
	kind, _, err := containerfs.LstatChild(tx.session.op.opDir, tx.stage.guardedName)
	if err != nil {
		return err
	}
	if kind != containerfs.EntryAbsent {
		return errStageDisplaced
	}
	return nil
}

func (tx *fileTransaction) ensureRetryWriterLocked() (bool, error) {
	if tx.stage.ownership != stagePending {
		return false, nil
	}
	if err := tx.checkRetryGuardLocked(); err != nil {
		return false, err
	}
	if err := tx.stage.EnsureWriter(publicFileMode); err != nil {
		if errors.Is(err, fs.ErrExist) {
			tx.stage.ownership = stageDisplaced
		}
		return false, err
	}
	tx.stage.ownership = stageCreated
	tx.stage.guardedName = ""
	return true, nil
}

func (tx *fileTransaction) removeUnreferencedCreationLocked() {
	decision, err := tx.session.op.journal.stageCleanup(tx.canonicalPath, tx.stage.Name())
	if decision != stageUnreferenced {
		if err != nil {
			tx.session.traceStageCleanupFailure(tx.binding.FileID(), "journal_unavailable", err)
		} else if decision == stageUncertain {
			tx.session.traceCheckpointDecision(tx.binding.FileID(), "retained", "append_may_replay", nil)
		}
		return
	}
	err = tx.stage.RemoveCreation()
	if err == nil {
		if err := tx.session.op.journal.forgetScratch(tx.stage.Name()); err != nil {
			tx.session.traceStageCleanupFailure(tx.binding.FileID(), "forget_cleanup_claim", err)
		}
		return
	}
	reason := "remove_failed"
	switch {
	case errors.Is(err, errStageSizeMismatch):
		reason = "stage_resized"
		tx.stage.ownership = stageDisplaced
	case errors.Is(err, errStageDisplaced):
		reason = "stage_displaced"
		tx.stage.ownership = stageDisplaced
	}
	tx.session.traceStageCleanupFailure(tx.binding.FileID(), reason, err)
	if tx.stage.ownership != stageDisplaced {
		if saveErr := tx.claimBlockedRemovalLocked(); saveErr != nil {
			tx.session.traceStageCleanupFailure(tx.binding.FileID(), "save_cleanup_claim", saveErr)
		}
	}
}

func (tx *fileTransaction) closeUnpublishedStageLocked(cause error) error {
	if tx.stage.ownership == stageCreated && tx.stage.File() != nil && !errors.Is(cause, errStageSizeMismatch) {
		tx.removeUnreferencedCreationLocked()
	}
	// A cleanup error must never downgrade a volume-wide failure to a file-local
	// fault. Close remains authoritative when there was no earlier failure.
	closeErr := tx.stage.Close()
	if cause == nil {
		return closeErr
	}
	if closeErr != nil {
		tx.session.traceStageCleanupFailure(tx.binding.FileID(), "close_failed", closeErr)
	}
	return cause
}

func (tx *fileTransaction) closeStageForPauseLocked() error {
	var persistErr error
	switch {
	case tx.stage.File() == nil:
	case tx.unpersistedBytes > 0 || (tx.persistedGen == 0 && !tx.accepted.IsEmpty()):
		persistErr = tx.persistCheckpointLocked(true)
	case tx.persistedGen > 0:
		persistErr = tx.sealCheckpointLocked()
	}
	if persistErr == nil {
		if err := tx.session.op.journal.resolveCollision(tx.canonicalPath); err != nil {
			tx.session.traceCheckpointDecision(tx.binding.FileID(), "failed", "resolve_destination_collision", err)
		}
	}
	return tx.finishPrivateStageLocked(persistErr)
}

// Recovery can reuse verified ranges even when a gap in the original file
// prevents cleanup. A sparse write past that gap cannot account for its bytes.
func (s *transactionStage) cleanupExtent(ranges []content.Range, closing bool) *uint64 {
	owned := s.origin.owned
	if owned < s.origin.size {
		for _, r := range ranges {
			if r.Offset > owned {
				break
			}
			owned = max(owned, r.End)
		}
		if owned < s.origin.size {
			return &owned
		}
	}
	if !closing {
		// An interrupted writer can leave data beyond its last checkpoint.
		return nil
	}
	extent := max(s.origin.size, s.WrittenEnd())
	return &extent
}

func (tx *fileTransaction) sealCheckpointLocked() error {
	extent := tx.stage.cleanupExtent(tx.persisted.Ranges(), true)
	return tx.session.op.journal.setClosedExtent(tx.canonicalPath, tx.stage.Name(), extent)
}

// A rejected publishing intent may be newer than the last range checkpoint.
// A failed sync, on the other hand, can already have applied the full intent.
func (tx *fileTransaction) closeAfterIntentFailureLocked(entry publishingEntry, cause error) error {
	if tx.unpersistedBytes == 0 || journalUnavailable(cause) {
		return tx.finishPrivateStageLocked(cause)
	}
	latest, ok := tx.session.op.journal.lookupPublishing(entry.Path)
	if ok && latest.PartName == entry.PartName && latest.CheckpointGen == entry.CheckpointGen {
		return tx.finishPrivateStageLocked(cause)
	}
	if err := tx.persistLocked(); err != nil {
		tx.session.traceCheckpointDecision(entry.FileID, "failed", "publication_checkpoint", err)
		if journalUnavailable(err) {
			cause = errors.Join(err, cause)
		}
	}
	return tx.finishPrivateStageLocked(cause)
}

// A failed rename leaves the one-shot path without a publishing intent. Only
// this failure path pays for a full checkpoint, while the writer is still open.
func (tx *fileTransaction) closeForPublicationRetryLocked(durablePublish bool) error {
	var checkpointErr error
	if !durablePublish {
		checkpointErr = tx.persistLocked()
		if checkpointErr != nil {
			tx.session.traceCheckpointDecision(tx.binding.FileID(), "failed", "publication_checkpoint", checkpointErr)
		} else {
			tx.session.traceCheckpointDecision(tx.binding.FileID(), "persisted", "publication_retry", nil)
		}
	}
	if err := tx.finishPrivateStageLocked(checkpointErr); err != nil {
		// Failure to save optional retry progress cannot change a collision.
		if errors.Is(err, checkpointErr) && !journalUnavailable(err) {
			return nil
		}
		return err
	}
	return nil
}

// A handle can outlive its directory entry during pause, sync or rename
// backoff. Keep the guard even if a previous checkpoint remains replayable.
func (tx *fileTransaction) finishPrivateStageLocked(cause error) error {
	if tx.stage.File() != nil {
		if err := tx.stage.VerifyEntry(); errors.Is(err, errStageDisplaced) {
			tx.stage.ownership = stageDisplaced
		} else if err != nil && cause == nil {
			cause = err
		}
	}
	closeErr := tx.closeUnpublishedStageLocked(cause)
	if tx.stage.ownership != stageDisplaced {
		return closeErr
	}
	reference, _ := tx.session.op.journal.stageCleanup(tx.canonicalPath, tx.stage.Name())
	if closeErr != nil && reference == stageUnreferenced {
		return closeErr
	}
	if err := tx.recordStageBlockLocked(transfer.ItemBlockOwnedObjectUnknown); err != nil {
		tx.session.traceCheckpointDecision(tx.binding.FileID(), "failed", "guard_displaced_stage", err)
		// A fresh start never removes an occupied slot. Losing an annotation
		// without any evidence to invalidate need not fail a clean pause.
		if journalUnavailable(err) || (closeErr == nil && reference != stageUnreferenced) {
			return err
		}
	}
	return closeErr
}

func (tx *fileTransaction) failedPublicationLocked(ctx context.Context, durable bool, cause error) (transfer.FileSettlement, error) {
	switch {
	case errors.Is(cause, errJournalTailDirty):
		return transfer.FileSettlement{}, journalAdmissionFailure(tx.closeUnpublishedStageLocked(cause))
	case errors.Is(cause, errPublicationUnverified):
		return tx.blockStageLocked("publish_file", transfer.ItemBlockPublicationAmbiguous, tx.stage.Close())
	case errors.Is(cause, errStageDisplaced):
		return tx.blockStageLocked("publish_file", transfer.ItemBlockOwnedObjectUnknown, tx.stage.Close())
	case errors.Is(cause, ErrNamespaceCollision), errors.Is(cause, fs.ErrExist):
		return tx.settleCommitCollisionLocked(durable)
	}
	if err := tx.closeForPublicationRetryLocked(durable); err != nil {
		if journalUnavailable(err) {
			return transfer.FileSettlement{}, journalAdmissionFailure(err)
		}
		tx.session.traceStageCleanupFailure(tx.binding.FileID(), "close_failed", err)
	}
	return transfer.FileSettlement{}, wrapFileFault(ctx, transferfault.OutputStateIO, "publish file", cause)
}
