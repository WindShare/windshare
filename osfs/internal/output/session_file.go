package output

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func (s *Session) BeginFile(
	ctx context.Context,
	file transfer.MaterializationFile,
) (transfer.FileStart, error) {
	if ctx == nil {
		return transfer.FileStart{}, transfer.ErrInvalidOutputBinding
	}
	if err := ctx.Err(); err != nil {
		return transfer.FileStart{}, err
	}
	if !transfer.MaterializationFileMatchesIntent(s.intent, file) ||
		file.Target().OutputSessionID() != s.sessionID {
		return transfer.FileStart{}, transfer.ErrInvalidOutputBinding
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return transfer.FileStart{}, transfer.ErrDirectTreeSessionFatal
	}
	canonicalPath := file.MaterializationRelativePath().String()
	if outcome, exists := s.settledOutcomes[canonicalPath]; exists {
		return s.replaySettledOutcome(outcome, file.Target())
	}
	if _, active := s.activeFiles[canonicalPath]; active {
		return transfer.FileStart{}, transfer.ErrInvalidOutputBinding
	}
	parent, err := s.resolveFileParentLocked(file)
	if err != nil {
		return transfer.FileStart{}, err
	}

	desc := file.Descriptor()
	target := file.Target()
	binding, err := s.bindTarget(target)
	if err != nil {
		return transfer.FileStart{}, err
	}

	// 1. Check delivery receipt first: already-published files are skipped even
	// if the user moved, edited, or deleted the public output.
	if _, delivered := s.op.journal.lookupDelivered(desc.FileID(), canonicalPath); delivered {
		emitTrace(s.authority.diagnostics, traceEvent{
			component:    "file",
			operation:    "delivery_receipt",
			decision:     "reconciled",
			operationID:  s.intent.OperationID(),
			intentDigest: s.intent.Digest(),
			sessionID:    s.sessionID,
			fileID:       desc.FileID(),
		})
		settlement, err := transfer.NewPreviouslyPublishedFileSettlement(binding)
		if err != nil {
			return transfer.FileStart{}, err
		}
		return transfer.NewFileSettlementStart(settlement)
	}

	// Resolve physical filename inside parent.dir (reusing any persisted mapping).
	physLeaf, err := s.names.bindFileLeaf(canonicalPath, parent.dir)
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputNamespaceUnsafe, "map file name", err)
	}

	// 2. Reconcile an interrupted publish (renamed or pending rename before receipt).
	if pub, hasPub := s.op.journal.lookupPublishing(canonicalPath); hasPub {
		return s.reconcilePublishingFileLocked(ctx, file, binding, parent, physLeaf, pub)
	}

	// 3. Check existing partial progress in the journal.
	if partial, hasPartial := s.op.journal.lookupPartial(canonicalPath); hasPartial {
		return s.resumePartialFileLocked(ctx, file, binding, parent, physLeaf, partial)
	}

	// 4. Fresh file: preflight collision before allocating a .part file.
	return s.beginFreshFileLocked(ctx, file, binding, parent, physLeaf)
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
	_ = containerfs.RemoveChild(s.op.opDir, partName, false)
	return s.createStageLocked(ctx, binding, canonicalPath, parent, physLeaf, partName)
}

func (s *Session) createStageLocked(
	ctx context.Context, binding transfer.MaterializedFileBinding, canonicalPath string,
	parent fileParent, physLeaf, partName string,
) (transfer.FileStart, error) {
	stage := containerfs.NewStagedFile(s.op.opDir, partName, nil)
	if err := stage.EnsureWriter(publicFileMode); err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "create staged file", err)
	}
	return s.startEmptyFileLocked(binding, canonicalPath, parent, physLeaf, stage)
}

func (s *Session) retryPublicationLocked(
	ctx context.Context,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf string,
	reason transfer.ItemBlockReason,
) (transfer.FileStart, error) {
	// Inspect exactly the slot we will create, even if another file previously
	// occupied this logical path. A name or matching samples cannot prove ownership.
	target := binding.Target()
	path := target.Locator().CanonicalPath()
	stage := containerfs.NewStagedFile(s.op.opDir, partFileName(target.FileID(), target.Locator().Digest()), nil)
	pending := newPartialEntry(binding, path, stage.Name())
	kind, _, err := containerfs.LstatChild(stage.Dir(), stage.Name())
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
	// A cleared block grants permission to create, never to adopt a pathname.
	// Until data arrives there is no stage to lose on pause or process exit.
	if err := s.op.journal.recordPartial(pending, true); err != nil {
		s.traceCheckpointDecision(pending.FileID, "failed", "retry_pending", err)
		return transfer.FileStart{}, DiagnoseFailure(FailureDurability, wrapFileFaultError(transferfault.OutputStateIO, "record pending retry", err))
	}
	s.traceCheckpointDecision(pending.FileID, "reconciled", "retry_pending", nil)
	return s.startEmptyFileLocked(binding, path, parent, physLeaf, stage)
}

func (s *Session) startEmptyFileLocked(
	binding transfer.MaterializedFileBinding,
	canonicalPath string,
	parent fileParent,
	physLeaf string,
	stage containerfs.StagedFile,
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

func destinationOccupied(ctx context.Context, parentDir *containerfs.Dir, physLeaf string) (bool, error) {
	kind, _, statErr := containerfs.LstatChild(parentDir, physLeaf)
	if statErr != nil {
		return false, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect destination file", statErr)
	}
	return kind != containerfs.EntryAbsent, nil
}

func (s *Session) settleCollisionLocked(canonicalPath string, target transfer.FileMaterializationTarget) (transfer.FileStart, error) {
	settlement, err := transfer.NewCollisionFileSettlement(target)
	if err != nil {
		return transfer.FileStart{}, err
	}
	s.recordSettledOutcomeLocked(canonicalPath, nil, settledFileOutcome{
		fileID:   target.FileID(),
		revision: target.FileRevision(),
		kind:     transfer.FileCollision,
	})
	return transfer.NewFileSettlementStart(settlement)
}

func (s *Session) tryReconcilePublishingByPath(ctx context.Context, pub publishingEntry) (bool, error) {
	phys, err := s.names.resolve(pub.Path)
	if err != nil || phys == "" {
		return false, nil
	}
	parentRel, physLeaf := splitLogicalPath(phys)
	parentDir, owned, err := s.openRelativeDir(parentRel)
	if err != nil {
		return false, nil
	}
	if owned {
		defer parentDir.Close()
	}
	reconciled, _, err := s.tryReconcilePublished(ctx, pub, parentDir, physLeaf)
	return reconciled, err
}

// tryReconcilePublished verifies whether a publishing entry whose staged .part
// file already moved into the destination matches this task's pre-publish
// fingerprint. Matching files receive a durable delivery receipt; non-matching
// destination entries are reported as collisions and never overwritten.
func (s *Session) tryReconcilePublished(
	ctx context.Context,
	pub publishingEntry,
	parentDir *containerfs.Dir,
	physLeaf string,
) (reconciled bool, collided bool, err error) {
	partKind, _, partErr := containerfs.LstatChild(s.op.opDir, pub.PartName)
	if partErr != nil {
		return false, false, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect staged file", partErr)
	}
	if partKind != containerfs.EntryAbsent {
		return false, false, nil
	}
	kind, size, statErr := containerfs.LstatChild(parentDir, physLeaf)
	if statErr != nil {
		return false, false, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect published file", statErr)
	}
	if kind == containerfs.EntryAbsent {
		return false, false, nil
	}
	if kind != containerfs.EntryRegularFile || size != pub.ExactSize {
		return false, true, nil
	}
	if pub.PublicationIdentity == "" {
		// Volumes without persistent file identities cannot prove in O(1) that
		// an existing public destination entry is this task's renamed stage.
		// Report collision rather than adopting an unverified file or rereading.
		s.traceCheckpointDecision(pub.FileID, "collision", "publication_identity_unavailable", nil)
		return false, true, nil
	}
	destFile, openErr := s.openPublishedFile(ctx, pub.FileID, parentDir, physLeaf)
	if errors.Is(openErr, fs.ErrNotExist) {
		return false, false, nil
	}
	if errors.Is(openErr, ErrUnsafeNamespace) {
		return false, true, nil
	}
	if openErr != nil {
		return false, false, wrapFileFault(ctx, transferfault.OutputStateIO, "open published file", openErr)
	}
	defer destFile.Close()
	actualID, idErr := s.identifyFile(destFile)
	if idErr != nil {
		return false, false, wrapFileFault(ctx, transferfault.OutputStateIO, "identify published file", idErr)
	}
	if actualID == "" || actualID != pub.PublicationIdentity {
		s.traceCheckpointDecision(pub.FileID, "collision", "publication_mismatch", nil)
		return false, true, nil
	}
	actualFP, fpErr := samplePublicationFingerprint(destFile, pub.ExactSize)
	if fpErr != nil {
		return false, false, wrapFileFault(ctx, transferfault.OutputStateIO, "verify published file", fpErr)
	}
	if actualFP != pub.Fingerprint {
		s.traceCheckpointDecision(pub.FileID, "collision", "publication_mismatch", nil)
		return false, true, nil
	}
	if err := s.op.journal.recordDelivered(deliveredEntry{
		FileID:    pub.FileID,
		Path:      pub.Path,
		Revision:  pub.Revision,
		ExactSize: pub.ExactSize,
	}, true); err != nil {
		return false, false, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "reconcile delivery receipt", err))
	}
	emitTrace(s.authority.diagnostics, traceEvent{
		component:          "file",
		operation:          "delivery_receipt",
		decision:           "reconciled",
		checkpointDecision: "publishing_verified",
		operationID:        s.intent.OperationID(),
		intentDigest:       s.intent.Digest(),
		sessionID:          s.sessionID,
		fileID:             pub.FileID,
	})
	return true, false, nil
}

// preflightRecoveredStageCollision rejects an already-occupied destination
// before resuming or publishing a verified stage so no extra network transfer
// or redundant journal writes occur while the staged .part stays intact.
func (s *Session) preflightRecoveredStageCollisionLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	parentDir *containerfs.Dir,
	physLeaf string,
	partFile *os.File,
	prevRev content.FileRevision,
	reason content.RevisionComparisonReason,
	retainedBytes uint64,
) (transfer.FileStart, bool, error) {
	occupied, statErr := destinationOccupied(ctx, parentDir, physLeaf)
	if statErr != nil {
		_ = partFile.Close()
		return transfer.FileStart{}, true, statErr
	}
	if !occupied {
		return transfer.FileStart{}, false, nil
	}
	_ = partFile.Close()
	event := s.revisionTrace(file.Descriptor(), prevRev, reason)
	event.decision = "collision"
	event.checkpointDecision = "destination_collision"
	event.retainedBytes = retainedBytes
	emitTrace(s.authority.diagnostics, event)
	start, err := s.settleCollisionLocked(file.MaterializationRelativePath().String(), file.Target())
	return start, true, err
}

func (s *Session) admitRecoveredTransactionLocked(
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf string,
	stage containerfs.StagedFile,
	persisted content.RangeSet,
	checkpointGen uint64,
	prevRev content.FileRevision,
	reason content.RevisionComparisonReason,
	reusedBytes uint64,
) (transfer.FileStart, error) {
	canonicalPath := file.MaterializationRelativePath().String()
	event := s.revisionTrace(file.Descriptor(), prevRev, reason)
	event.decision = "reconciled"
	event.checkpointDecision = "exact"
	event.reusedBytes = reusedBytes
	emitTrace(s.authority.diagnostics, event)
	durable, err := transfer.VerifyRestartRanges(binding, transfer.CheckpointGeneration(checkpointGen), persisted)
	if err != nil {
		_ = stage.Close()
		return transfer.FileStart{}, err
	}
	tx := newFileTransaction(s, binding, canonicalPath, parent, physLeaf, stage, persisted, checkpointGen)
	start, err := transfer.NewFileTransactionStart(tx, durable)
	if err != nil {
		_ = stage.Close()
		return transfer.FileStart{}, err
	}
	s.registerActiveFileLocked(canonicalPath, tx)
	return start, nil
}

func (s *Session) reconcilePublishingFileLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf string,
	pub publishingEntry,
) (transfer.FileStart, error) {
	desc := file.Descriptor()
	canonicalPath := file.MaterializationRelativePath().String()

	if pub.FileID != desc.FileID() {
		if err := s.updateRecoveryRecord(desc.FileID(), retiredRecord(pub.FileID, canonicalPath)); err != nil {
			return transfer.FileStart{}, err
		}
		return s.beginFreshFileLocked(ctx, file, binding, parent, physLeaf)
	}

	partKind, _, partErr := containerfs.LstatChild(s.op.opDir, pub.PartName)
	if partErr != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect staged file", partErr)
	}
	if partKind == containerfs.EntryAbsent && pub.BlockedReason == 0 {
		return s.reconcilePublishedWithoutStageLocked(ctx, file, binding, parent, physLeaf, pub)
	}

	// Stage still exists (interrupted before rename completed), or the publishing
	// entry was previously blocked before rename: check source lineage before
	// resuming publication with zero re-download.
	prevEvidence := content.RevisionSourceEvidence{
		FileRevision:   pub.Revision,
		ExactSize:      pub.ExactSize,
		SourceMetadata: pub.Metadata,
	}
	comparison := content.CompareRevisionMetadata(prevEvidence, desc.SourceEvidence())
	if !comparison.AllowsReuse() {
		return s.handleRevisionMismatchLocked(file, prevEvidence, comparison, pub.ExactSize, publishingToRecord(pub))
	}

	fullSet, err := fullRangeSet(pub.ExactSize)
	if err != nil {
		return transfer.FileStart{}, err
	}
	stage, start, err := s.recoverStageLocked(
		ctx, file, binding, parent, physLeaf, pub.PartName, pub.CheckpointGen, pub.matchesStage,
	)
	if stage.File() == nil {
		return start, err
	}
	if start, settled, err := s.preflightRecoveredStageCollisionLocked(
		ctx, file, parent.dir, physLeaf, stage.File(), prevEvidence.FileRevision, comparison.Reason, pub.ExactSize,
	); settled {
		return start, err
	}

	if pub.Revision != desc.FileRevision() || pub.BlockedReason != 0 {
		pub.Revision = desc.FileRevision()
		pub.Metadata = desc.SourceMetadata()
		pub.BlockedReason = 0
		if err := s.updateRecoveryRecord(desc.FileID(), publishingToRecord(pub)); err != nil {
			return transfer.FileStart{}, errors.Join(err, stage.Close())
		}
	}
	return s.admitRecoveredTransactionLocked(
		file, binding, parent, physLeaf, stage, fullSet,
		pub.CheckpointGen, prevEvidence.FileRevision, comparison.Reason, pub.ExactSize,
	)
}

func inspectStageFile(part *os.File, matches func(*os.File, uint64) (bool, error)) (bool, error) {
	info, err := part.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return false, nil
	}
	return matches(part, uint64(info.Size()))
}

// recoverStageLocked validates an existing private .part checkpoint using O(1)
// size and sample checks across all filesystems. I/O failures leave the stage
// intact for retry, while invalid or missing stages preflight destination
// collisions before retiring and starting fresh.
func (s *Session) recoverStageLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf, partName string,
	prevCheckpointGen uint64,
	matches func(*os.File, uint64) (bool, error),
) (containerfs.StagedFile, transfer.FileStart, error) {
	target := file.Target()
	path := file.MaterializationRelativePath().String()
	part, err := containerfs.OpenChildFile(s.op.opDir, partName, os.O_RDWR, publicFileMode)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return containerfs.StagedFile{}, transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "open staged file", err)
	}
	stage := containerfs.NewStagedFile(s.op.opDir, partName, part)
	if !missing {
		valid, verifyErr := inspectStageFile(part, matches)
		if verifyErr != nil {
			_ = stage.Close()
			s.traceCheckpointDecision(target.FileID(), "retained", "unverified", verifyErr)
			return containerfs.StagedFile{}, transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "verify staged file", verifyErr)
		}
		if valid {
			return stage, transfer.FileStart{}, nil
		}
		s.traceCheckpointDecision(target.FileID(), "rejected", "invalid", nil)
	}
	// Preflight destination collision before discarding or recreating .part so
	// an already-occupied destination path never triggers a wasted download.
	occupied, err := destinationOccupied(ctx, parent.dir, physLeaf)
	if err != nil || occupied {
		_ = stage.Close()
		if err != nil {
			return containerfs.StagedFile{}, transfer.FileStart{}, err
		}
		if missing {
			s.traceCheckpointDecision(target.FileID(), "collision", "missing_stage_collision", nil)
		}
		start, collisionErr := s.settleCollisionLocked(path, target)
		return containerfs.StagedFile{}, start, collisionErr
	}
	if !missing {
		if start, blocked, err := s.retireInvalidStageLocked(ctx, binding, path, &stage, prevCheckpointGen); blocked || err != nil {
			return containerfs.StagedFile{}, start, err
		}
	}
	if err := s.op.journal.recordRetired(target.FileID(), path); err != nil {
		return containerfs.StagedFile{}, transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "retire invalid checkpoint", err)
	}
	start, err := s.createStageLocked(ctx, binding, path, parent, physLeaf, partName)
	return containerfs.StagedFile{}, start, err
}

func (s *Session) retireInvalidStageLocked(
	ctx context.Context,
	binding transfer.MaterializedFileBinding,
	path string,
	stage *containerfs.StagedFile,
	prevCheckpointGen uint64,
) (transfer.FileStart, bool, error) {
	removeErr := stage.Retire()
	closeErr := stage.Close()
	if errors.Is(removeErr, errStageDisplaced) {
		guarded := newPartialEntry(binding, path, stage.Name())
		guarded.CheckpointGen = prevCheckpointGen + 1
		guarded.BlockedReason = transfer.ItemBlockOwnedObjectUnknown
		recordErr := s.op.journal.recordPartial(guarded, true)
		err := errors.Join(recordErr, closeErr)
		s.traceCheckpointDecision(binding.FileID(), "blocked", "stage_displaced", err)
		if err != nil {
			return transfer.FileStart{}, false, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "record displaced stage", err))
		}
		start, blockErr := s.blockFileLocked(path, binding.Target(), transfer.ItemBlockOwnedObjectUnknown)
		return start, true, blockErr
	}
	if err := errors.Join(removeErr, closeErr); err != nil {
		return transfer.FileStart{}, false, wrapFileFault(ctx, transferfault.OutputStateIO, "remove invalid staged file", err)
	}
	return transfer.FileStart{}, false, nil
}

func (pub publishingEntry) matchesStage(part *os.File, size uint64) (bool, error) {
	if size != pub.ExactSize {
		return false, nil
	}
	fp, err := samplePublicationFingerprint(part, size)
	return err == nil && fp == pub.Fingerprint, err
}

func (s *Session) handleRevisionMismatchLocked(
	file transfer.MaterializationFile,
	prevEvidence content.RevisionSourceEvidence,
	comparison content.RevisionComparisonEvidence,
	retainedBytes uint64,
	checkpoint journalRecord,
) (transfer.FileStart, error) {
	desc := file.Descriptor()
	event := s.revisionTrace(desc, prevEvidence.FileRevision, comparison.Reason)
	event.retainedBytes = retainedBytes
	if comparison.Comparison == content.RevisionComparisonUnavailable {
		event.decision = "isolated_failure"
		emitTrace(s.authority.diagnostics, event)
		srcFault, _ := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceUnavailable)
		return transfer.FileStart{}, transferfault.Wrap(srcFault, errors.New("revision comparison evidence unavailable"))
	}
	event.decision = "rejected"
	event.checkpointDecision = "revision_conflict"
	emitTrace(s.authority.diagnostics, event)
	checkpoint.BlockedReason = uint16(transfer.ItemBlockRevisionConflict)
	if err := s.updateRecoveryRecord(desc.FileID(), checkpoint); err != nil {
		return transfer.FileStart{}, err
	}
	return s.blockFileLocked(checkpoint.Path, file.Target(), transfer.ItemBlockRevisionConflict)
}

// Revision annotations leave the existing byte evidence intact. A later
// checkpoint can refresh them. Replacing a file ID, however, requires retiring
// the old record before a fresh writer may take over the same logical path.
func (s *Session) updateRecoveryRecord(fileID catalog.FileID, rec journalRecord) error {
	retryCause, err := s.op.journal.updateRecovery(rec)
	if retryCause == nil && err == nil {
		return nil
	}
	action := rec.Kind + "_revision_refresh"
	if rec.Kind == "retired" {
		action = "retire_previous_file"
	} else if rec.BlockedReason != 0 {
		action = rec.Kind + "_revision_conflict"
	}
	if retryCause != nil {
		s.traceCheckpointDecision(fileID, "retry", action, retryCause)
	}
	if err == nil {
		return nil
	}
	if journalUnavailable(err) {
		s.traceCheckpointDecision(fileID, "failed", action, err)
		return DiagnoseFailure(FailureDurability, wrapOutputFaultError(transferfault.OutputStateIO, "update recovery record", err))
	}
	if rec.Kind == "retired" {
		s.traceCheckpointDecision(fileID, "failed", action, err)
		return DiagnoseFailure(FailureDurability, wrapFileFaultError(transferfault.OutputStateIO, "retire previous file", err))
	}
	s.traceCheckpointDecision(fileID, "retained", action, err)
	return nil
}

func (s *Session) blockFileLocked(path string, target transfer.FileMaterializationTarget, reason transfer.ItemBlockReason) (transfer.FileStart, error) {
	outcome := settledFileOutcome{fileID: target.FileID(), revision: target.FileRevision(), kind: transfer.FileItemBlocked, itemBlockReason: reason}
	start, err := s.replaySettledOutcome(outcome, target)
	if err == nil {
		s.recordSettledOutcomeLocked(path, nil, outcome)
	}
	return start, err
}

func (s *Session) reconcilePublishedWithoutStageLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf string,
	pub publishingEntry,
) (transfer.FileStart, error) {
	canonicalPath := file.MaterializationRelativePath().String()
	reconciled, collided, err := s.tryReconcilePublished(ctx, pub, parent.dir, physLeaf)
	if err != nil {
		return transfer.FileStart{}, err
	}
	if reconciled {
		settlement, err := transfer.NewPreviouslyPublishedFileSettlement(binding)
		if err != nil {
			return transfer.FileStart{}, err
		}
		return transfer.NewFileSettlementStart(settlement)
	}
	if collided {
		return s.settleCollisionLocked(canonicalPath, file.Target())
	}
	// A new entry can appear after the last absence check. Only an exclusive
	// create can start a fresh download without unlinking it.
	return s.retryPublicationLocked(ctx, binding, parent, physLeaf, 0)
}

func validatePartialStage(part *os.File, size, exactSize uint64, ranges []content.Range, fingerprint [stageFingerprintBytes]byte) (bool, error) {
	if size > exactSize || size < maxRangeEnd(ranges) {
		return false, nil
	}
	if len(ranges) == 0 {
		return size == 0, nil
	}
	if fingerprint == ([stageFingerprintBytes]byte{}) {
		return false, nil
	}
	fp, err := sampleStageRangesFingerprint(part, ranges)
	return err == nil && fp == fingerprint, err
}

func (s *Session) resumePartialFileLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf string,
	partial partialEntry,
) (transfer.FileStart, error) {
	desc := file.Descriptor()
	canonicalPath := file.MaterializationRelativePath().String()

	guarded := partial.requiresExclusiveCreate()
	if partial.FileID != desc.FileID() {
		s.traceCheckpointDecision(desc.FileID(), "rejected", "partial_file_id_mismatch", nil)
		if guarded {
			// Keep exclusive creation without inheriting the old file's block.
			// Retiring the guard first would expose the new slot to cleanup after a crash.
			return s.retryPublicationLocked(ctx, binding, parent, physLeaf, 0)
		}
		if err := s.updateRecoveryRecord(desc.FileID(), retiredRecord(partial.FileID, canonicalPath)); err != nil {
			return transfer.FileStart{}, err
		}
		return s.beginFreshFileLocked(ctx, file, binding, parent, physLeaf)
	}
	if guarded {
		return s.retryPublicationLocked(ctx, binding, parent, physLeaf, partial.BlockedReason)
	}

	prevEvidence := content.RevisionSourceEvidence{
		FileRevision:   partial.Revision,
		ExactSize:      partial.ExactSize,
		SourceMetadata: partial.Metadata,
	}
	comparison := content.CompareRevisionMetadata(prevEvidence, desc.SourceEvidence())
	if !comparison.AllowsReuse() {
		return s.handleRevisionMismatchLocked(file, prevEvidence, comparison, rangeTotalBytes(partial.Ranges), partialToRecord(partial))
	}

	persistedSet, rangeErr := content.NewRangeSet(partial.Ranges)
	matches := func(part *os.File, size uint64) (bool, error) {
		if rangeErr != nil {
			return false, nil
		}
		return validatePartialStage(part, size, desc.ExactSize(), partial.Ranges, partial.Fingerprint)
	}
	stage, start, err := s.recoverStageLocked(
		ctx, file, binding, parent, physLeaf, partial.PartName, partial.CheckpointGen, matches,
	)
	if stage.File() == nil {
		return start, err
	}

	reusedBytes := rangeTotalBytes(partial.Ranges)
	if start, settled, err := s.preflightRecoveredStageCollisionLocked(
		ctx, file, parent.dir, physLeaf, stage.File(), prevEvidence.FileRevision, comparison.Reason, reusedBytes,
	); settled {
		return start, err
	}

	// If metadata agreement bridged across a reopened revision, bind the new
	// revision in the journal so subsequent checkpoints carry current lineage.
	if partial.Revision != desc.FileRevision() || partial.BlockedReason != 0 {
		partial.Revision = desc.FileRevision()
		partial.Metadata = desc.SourceMetadata()
		partial.BlockedReason = 0
		if err := s.updateRecoveryRecord(desc.FileID(), partialToRecord(partial)); err != nil {
			return transfer.FileStart{}, errors.Join(err, stage.Close())
		}
	}

	return s.admitRecoveredTransactionLocked(
		file, binding, parent, physLeaf, stage, persistedSet,
		partial.CheckpointGen, prevEvidence.FileRevision, comparison.Reason, reusedBytes,
	)
}

func fullRangeSet(size uint64) (content.RangeSet, error) {
	if size == 0 {
		return content.NewRangeSet(nil)
	}
	return content.NewRangeSet([]content.Range{{Offset: 0, End: size}})
}

func ownedObjectIDFor(opID receivecontract.OperationID, locator transfer.MaterializationLocatorDigest) transfer.OwnedObjectID {
	h := sha256.New()
	_, _ = h.Write([]byte("windshare/owned-object/v1\x00"))
	_, _ = h.Write(opID.Bytes())
	_, _ = h.Write(locator[:])
	var id transfer.OwnedObjectID
	copy(id[:], h.Sum(nil))
	return id
}

func rangeTotalBytes(ranges []content.Range) uint64 {
	var total uint64
	for _, r := range ranges {
		if r.End > r.Offset {
			total += r.End - r.Offset
		}
	}
	return total
}

func maxRangeEnd(ranges []content.Range) uint64 {
	var maxEnd uint64
	for _, r := range ranges {
		if r.End > maxEnd {
			maxEnd = r.End
		}
	}
	return maxEnd
}
