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

const attemptIDBytes = 16

func journalAdmissionFailure(err error) error {
	return DiagnoseFailure(FailureDurability, wrapOutputFaultError(transferfault.OutputStateIO, "task journal unavailable", err))
}

func (tx *fileTransaction) recordStageBlockLocked(reason transfer.ItemBlockReason) error {
	name := tx.stage.Name()
	if tx.pendingGuardName != "" {
		name = tx.pendingGuardName
	}
	partial := newPartialEntry(tx.binding, tx.canonicalPath, name)
	partial.CheckpointGen = tx.persistedGen + 1
	partial.BlockedReason = reason
	return tx.session.op.journal.recordPartial(partial, true)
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
	err := stage.EnsureWriter(publicFileMode)
	if errors.Is(err, fs.ErrExist) {
		// An unjournaled entry could be a crash remnant or a replacement. Neither
		// its name nor its size gives a new writer permission to unlink it.
		stage, err = s.newAttemptLocked()
		if err == nil {
			s.traceCheckpointDecision(binding.FileID(), "retained", "occupied_stage", nil)
			err = stage.EnsureWriter(publicFileMode)
		}
	}
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "create staged file", err)
	}
	return s.startEmptyFileLocked(binding, canonicalPath, parent, physLeaf, stage, "")
}

// A pending guard must survive loss of the attempt's first journal record.
// Only a checkpoint or publishing intent binds this independent name to data.
func (s *Session) newAttemptLocked() (containerfs.StagedFile, error) {
	var id [attemptIDBytes]byte
	if _, err := io.ReadFull(s.authority.random, id[:]); err != nil {
		return containerfs.StagedFile{}, err
	}
	return containerfs.NewStagedFile(s.op.opDir, "attempt-"+hex.EncodeToString(id[:])+".part", nil), nil
}

func (s *Session) beginGuardedRetryLocked(
	ctx context.Context,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf, guardedName string,
	reason transfer.ItemBlockReason,
) (transfer.FileStart, error) {
	target := binding.Target()
	path := target.Locator().CanonicalPath()
	pending := newPartialEntry(binding, path, guardedName)
	kind, _, err := containerfs.LstatChild(s.op.opDir, guardedName)
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect blocked stage", err)
	}
	if kind != containerfs.EntryAbsent {
		if reason == 0 {
			reason = transfer.ItemBlockOwnedObjectUnknown
			pending.BlockedReason = reason
			if err := s.op.journal.recordPartial(pending, true); err != nil {
				return transfer.FileStart{}, DiagnoseFailure(FailureDurability, wrapFileFaultError(transferfault.OutputStateIO, "record displaced retry", err))
			}
		}
		return s.blockFileLocked(path, target, reason)
	}
	occupied, err := destinationOccupied(ctx, parent.dir, physLeaf)
	if err != nil {
		return transfer.FileStart{}, err
	}
	if occupied {
		if reason == transfer.ItemBlockPublicationAmbiguous {
			return s.blockFileLocked(path, target, reason)
		}
		return s.settleCollisionLocked(path, target)
	}
	stage, err := s.newAttemptLocked()
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "allocate retry stage", err)
	}
	if err := s.op.journal.recordPartial(pending, true); err != nil {
		s.traceCheckpointDecision(pending.FileID, "failed", "retry_pending", err)
		return transfer.FileStart{}, DiagnoseFailure(FailureDurability, wrapFileFaultError(transferfault.OutputStateIO, "record pending retry", err))
	}
	s.traceCheckpointDecision(pending.FileID, "reconciled", "retry_pending", nil)
	return s.startEmptyFileLocked(binding, path, parent, physLeaf, stage, guardedName)
}

func (s *Session) startEmptyFileLocked(
	binding transfer.MaterializedFileBinding,
	canonicalPath string,
	parent fileParent,
	physLeaf string,
	stage containerfs.StagedFile,
	pendingGuardName string,
) (transfer.FileStart, error) {
	emptyRanges, _ := content.NewRangeSet(nil)
	durable, err := transfer.VerifyRestartRanges(binding, 0, emptyRanges)
	if err != nil {
		return transfer.FileStart{}, errors.Join(err, stage.AbortCreation())
	}
	tx := newFileTransaction(s, binding, canonicalPath, parent, physLeaf, stage, emptyRanges, 0)
	tx.pendingGuardName = pendingGuardName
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
	if tx.pendingGuardName == "" {
		return nil
	}
	kind, _, err := containerfs.LstatChild(tx.session.op.opDir, tx.pendingGuardName)
	if err != nil {
		return err
	}
	if kind != containerfs.EntryAbsent {
		return errStageDisplaced
	}
	return nil
}

func (tx *fileTransaction) ensureRetryWriterLocked() (bool, error) {
	if tx.pendingGuardName == "" {
		return false, nil
	}
	if err := tx.checkRetryGuardLocked(); err != nil {
		return false, err
	}
	if err := tx.stage.EnsureWriter(publicFileMode); err != nil {
		return false, err
	}
	tx.pendingGuardName = ""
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
	if err := tx.stage.RemoveCreation(); err != nil {
		reason := "remove_failed"
		switch {
		case errors.Is(err, errStageSizeMismatch):
			reason = "stage_resized"
			tx.state = transactionOwnershipLost
		case errors.Is(err, errStageDisplaced):
			reason = "stage_displaced"
			tx.state = transactionOwnershipLost
		}
		tx.session.traceStageCleanupFailure(tx.binding.FileID(), reason, err)
	}
}

func (tx *fileTransaction) closeUnpublishedStageLocked(cause error) error {
	if tx.stage.File() != nil && tx.persistedGen == 0 && !errors.Is(cause, errStageSizeMismatch) {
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
	if tx.stage.File() != nil && (tx.unpersistedBytes > 0 || (tx.persistedGen == 0 && !tx.accepted.IsEmpty())) {
		persistErr = tx.persistLocked()
	}
	// A handle can outlive its directory entry. Do not give recovery a
	// checkpoint for a replacement, even if its sampled bytes are identical.
	if persistErr == nil && tx.stage.File() != nil && tx.persistedGen > 0 {
		if err := tx.stage.VerifyEntry(); errors.Is(err, errStageDisplaced) {
			tx.state = transactionOwnershipLost
		} else if err != nil {
			persistErr = err
		}
	}
	if err := tx.closeUnpublishedStageLocked(persistErr); err != nil {
		return err
	}
	// A retry may already have lost its writer while reporting a failed first
	// record. Settlement is the last chance to remember an observed replacement.
	if tx.state == transactionOwnershipLost {
		if err := tx.recordStageBlockLocked(transfer.ItemBlockOwnedObjectUnknown); err != nil {
			tx.session.traceCheckpointDecision(tx.binding.FileID(), "failed", "guard_displaced_stage", err)
			// A fresh start never removes an occupied slot. With no checkpoint
			// to invalidate, losing this annotation need not fail a clean pause.
			if tx.persistedGen > 0 || journalUnavailable(err) {
				return err
			}
		}
	}
	return nil
}
