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
	if err := s.op.journal.writable(); err != nil {
		return transfer.FileStart{}, journalAdmissionFailure(err)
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

	// A displaced entry cannot be adopted from samples alone, even if the
	// original publishing intent survives in the journal.
	if guard, ok := s.op.journal.lookupGuard(canonicalPath); ok {
		if guard.FileID != desc.FileID() {
			guard.PartName = partFileName(target.FileID(), target.Locator().Digest())
			guard.Reason = 0
		}
		return s.beginGuardedRetryLocked(ctx, file, binding, parent, physLeaf, guard.PartName, guard.Reason)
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
	kind, _, err := containerfs.LstatChild(s.op.opDir, pub.PartName)
	if err != nil {
		return false, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect staged file", err)
	}
	if kind != containerfs.EntryAbsent {
		return false, nil
	}
	result, err := s.reconcileDestination(ctx, pub, parentDir, physLeaf)
	if err == nil && result == publicationMissing {
		// Lookup may be the last operation before a pause. Do not wait for
		// BeginFile to invalidate a checkpoint whose two names are absent.
		err = s.recordPendingRetry(ctx, stageGuard{FileID: pub.FileID, Path: pub.Path, PartName: pub.PartName})
	}
	return result == publicationVerified && err == nil, err
}

type publicationResult uint8

const (
	publicationMissing publicationResult = iota + 1
	publicationCollision
	publicationVerified
)

// A collision withdraws progress but must keep the original ID and samples:
// the user may restore the public file before the next delivery lookup.
func (s *Session) publicationConflict(ctx context.Context, pub publishingEntry, decision string) (publicationResult, error) {
	if pub.BlockedReason != transfer.ItemBlockPublicationAmbiguous {
		pub.BlockedReason = transfer.ItemBlockPublicationAmbiguous
		if err := s.op.journal.recordPublishing(pub, true); err != nil {
			s.traceCheckpointDecision(pub.FileID, "failed", decision, err)
			return 0, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "record publication collision", err))
		}
	}
	s.traceCheckpointDecision(pub.FileID, "collision", decision, nil)
	return publicationCollision, nil
}

func (s *Session) reconcileDestination(ctx context.Context, pub publishingEntry, parentDir *containerfs.Dir, physLeaf string) (publicationResult, error) {
	kind, size, statErr := containerfs.LstatChild(parentDir, physLeaf)
	if statErr != nil {
		return 0, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect published file", statErr)
	}
	if kind == containerfs.EntryAbsent {
		return publicationMissing, nil
	}
	if kind != containerfs.EntryRegularFile || size != pub.ExactSize {
		return s.publicationConflict(ctx, pub, "publication_mismatch")
	}
	if pub.PublicationIdentity == "" {
		// Volumes without persistent file identities cannot prove in O(1) that
		// an existing public destination entry is this task's renamed stage.
		// Report collision rather than adopting an unverified file or rereading.
		return s.publicationConflict(ctx, pub, "publication_identity_unavailable")
	}
	destFile, openErr := s.openPublishedFile(ctx, pub.FileID, parentDir, physLeaf)
	if errors.Is(openErr, fs.ErrNotExist) {
		return publicationMissing, nil
	}
	if errors.Is(openErr, ErrUnsafeNamespace) {
		return s.publicationConflict(ctx, pub, "publication_mismatch")
	}
	if openErr != nil {
		return 0, wrapFileFault(ctx, transferfault.OutputStateIO, "open published file", openErr)
	}
	defer destFile.Close()
	actualID, idErr := s.identifyFile(destFile)
	if idErr != nil {
		return 0, wrapFileFault(ctx, transferfault.OutputStateIO, "identify published file", idErr)
	}
	if actualID == "" || actualID != pub.PublicationIdentity {
		return s.publicationConflict(ctx, pub, "publication_mismatch")
	}
	actualFP, fpErr := samplePublicationFingerprint(destFile, pub.ExactSize)
	if fpErr != nil {
		return 0, wrapFileFault(ctx, transferfault.OutputStateIO, "verify published file", fpErr)
	}
	if actualFP != pub.Fingerprint {
		return s.publicationConflict(ctx, pub, "publication_mismatch")
	}
	if err := s.op.journal.recordDelivered(deliveredEntry{
		FileID:    pub.FileID,
		Path:      pub.Path,
		Revision:  pub.Revision,
		ExactSize: pub.ExactSize,
	}, true); err != nil {
		return 0, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "reconcile delivery receipt", err))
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
	return publicationVerified, nil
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
	tx := newFileTransaction(s, binding, canonicalPath, parent, physLeaf, transactionStage{StagedFile: stage, ownership: stageRecovered}, persisted, checkpointGen)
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
	if partKind == containerfs.EntryAbsent && pub.canReconcileDelivery() {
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

	proof := pub.evidence()
	stage, start, err := s.recoverStageLocked(
		ctx, file, binding, parent, physLeaf, pub.PartName, proof,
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
		file, binding, parent, physLeaf, stage, proof.ranges,
		pub.CheckpointGen, prevEvidence.FileRevision, comparison.Reason, pub.ExactSize,
	)
}

// recoverStageLocked validates an existing private .part checkpoint using O(1)
// size and sample checks. An absent or truncated stage has no payload
// to duplicate. An unverifiable non-empty slot blocks only its own file.
func (s *Session) recoverStageLocked(
	ctx context.Context,
	file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding,
	parent fileParent,
	physLeaf, partName string,
	proof stageEvidence,
) (containerfs.StagedFile, transfer.FileStart, error) {
	target := file.Target()
	path := file.MaterializationRelativePath().String()
	part, err := containerfs.OpenChildFile(s.op.opDir, partName, os.O_RDWR, publicFileMode)
	if errors.Is(err, fs.ErrNotExist) {
		start, err := s.beginGuardedRetryLocked(ctx, file, binding, parent, physLeaf, partName, 0)
		return containerfs.StagedFile{}, start, err
	}
	if err != nil {
		return containerfs.StagedFile{}, transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "open staged file", err)
	}
	verdict, err := proof.verifyResume(part, s.identifyFile)
	if err == nil && verdict.matches() {
		return containerfs.NewStagedFile(s.op.opDir, partName, part), transfer.FileStart{}, nil
	}
	if err = errors.Join(err, part.Close()); err != nil {
		s.traceCheckpointDecision(target.FileID(), "retained", "unverified", err)
		return containerfs.StagedFile{}, transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "verify staged file", err)
	}

	if verdict == stageTruncated || verdict == stageEmptyUnidentified {
		// Keep a separate cleanup claim until the empty entry can be verified
		// again. A fresh exclusive writer must never inherit the old ranges.
		s.traceCheckpointDecision(target.FileID(), "rejected", "truncated", nil)
		if err := s.updateRecoveryRecord(target.FileID(), retiredRecord(target.FileID(), path)); err != nil {
			return containerfs.StagedFile{}, transfer.FileStart{}, err
		}
		start, err := s.beginFreshFileLocked(ctx, file, binding, parent, physLeaf)
		return containerfs.StagedFile{}, start, err
	}
	guard := stageGuard{FileID: target.FileID(), Path: path, PartName: partName}
	if err := s.recordStageConflict(ctx, &guard, verdict); err != nil {
		return containerfs.StagedFile{}, transfer.FileStart{}, err
	}
	occupied, err := destinationOccupied(ctx, parent.dir, physLeaf)
	if err != nil {
		return containerfs.StagedFile{}, transfer.FileStart{}, err
	}
	if occupied {
		start, err := s.settleCollisionLocked(path, target)
		return containerfs.StagedFile{}, start, err
	}
	start, err := s.blockFileLocked(path, target, guard.Reason)
	return containerfs.StagedFile{}, start, err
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
	result, err := s.reconcileDestination(ctx, pub, parent.dir, physLeaf)
	if err != nil {
		return transfer.FileStart{}, err
	}
	if result == publicationVerified {
		settlement, err := transfer.NewPreviouslyPublishedFileSettlement(binding)
		if err != nil {
			return transfer.FileStart{}, err
		}
		return transfer.NewFileSettlementStart(settlement)
	}
	if result == publicationCollision {
		return s.settleCollisionLocked(canonicalPath, file.Target())
	}
	// A new entry can appear after the last absence check. Only an exclusive
	// create can start a fresh download without unlinking it.
	return s.beginGuardedRetryLocked(ctx, file, binding, parent, physLeaf, pub.PartName, 0)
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

	if partial.FileID != desc.FileID() {
		s.traceCheckpointDecision(desc.FileID(), "rejected", "partial_file_id_mismatch", nil)
		if err := s.updateRecoveryRecord(desc.FileID(), retiredRecord(partial.FileID, canonicalPath)); err != nil {
			return transfer.FileStart{}, err
		}
		return s.beginFreshFileLocked(ctx, file, binding, parent, physLeaf)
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

	proof := partial.evidence()
	stage, start, err := s.recoverStageLocked(
		ctx, file, binding, parent, physLeaf, partial.PartName, proof,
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
		file, binding, parent, physLeaf, stage, proof.ranges,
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
			total = saturatingAddUint64(total, r.Length())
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
