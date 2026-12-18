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
		return previouslyPublishedStart(binding)
	}

	// Resolve physical filename inside parent.dir (reusing any persisted mapping).
	physLeaf, err := s.names.bindFileLeaf(canonicalPath, parent.dir)
	if err != nil {
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputNamespaceUnsafe, "map file name", err)
	}

	// 2. A restored public file can settle delivery before we need a writer.
	recovery := s.op.journal.publicationRecovery(canonicalPath)
	if recovery.canReconcileDelivery(desc.FileID()) {
		result, err := s.reconcilePublication(ctx, recovery, parent.dir, physLeaf)
		if err != nil {
			return transfer.FileStart{}, err
		}
		switch result {
		case publicationVerified:
			return previouslyPublishedStart(binding)
		case publicationCollision:
			return s.settleCollisionLocked(canonicalPath, target)
		case publicationMissing:
			return s.beginGuardedRetryLocked(ctx, file, binding, parent, physLeaf, recovery.intent.PartName, 0)
		case publicationStagePresent:
			// Only the guarded recovery path can authorize reuse of a protected slot.
		}
	}
	if guard := recovery.guard; guard != nil {
		if guard.FileID != desc.FileID() {
			name := partFileName(target.FileID(), target.Locator().Digest())
			return s.beginGuardedRetryLocked(ctx, file, binding, parent, physLeaf, name, 0)
		}
		return s.beginGuardedRetryLocked(ctx, file, binding, parent, physLeaf, guard.PartName, guard.Reason)
	}
	if recovery.intent != nil {
		return s.resumePublishingStageLocked(ctx, file, binding, parent, physLeaf, *recovery.intent)
	}

	// 3. Check existing partial progress in the journal.
	if partial, hasPartial := s.op.journal.lookupPartial(canonicalPath); hasPartial {
		return s.resumePartialFileLocked(ctx, file, binding, parent, physLeaf, partial)
	}

	// 4. Fresh file: preflight collision before allocating a .part file.
	return s.beginFreshFileLocked(ctx, file, binding, parent, physLeaf)
}

func previouslyPublishedStart(binding transfer.MaterializedFileBinding) (transfer.FileStart, error) {
	settlement, err := transfer.NewPreviouslyPublishedFileSettlement(binding)
	if err != nil {
		return transfer.FileStart{}, err
	}
	return transfer.NewFileSettlementStart(settlement)
}

func destinationOccupied(ctx context.Context, parentDir *containerfs.Dir, physLeaf string) (bool, error) {
	kind, _, statErr := containerfs.LstatChild(parentDir, physLeaf)
	if statErr != nil {
		return false, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect destination file", statErr)
	}
	return kind != containerfs.EntryAbsent, nil
}

func (s *Session) recordSettledOutcome(canonicalPath string, tx *fileTransaction, outcome settledFileOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordSettledOutcomeLocked(canonicalPath, tx, outcome)
}

func (s *Session) recordSettledOutcomeLocked(canonicalPath string, tx *fileTransaction, outcome settledFileOutcome) {
	s.detachActiveFileLocked(canonicalPath, tx)
	if s.settledOutcomes == nil {
		s.settledOutcomes = make(map[string]settledFileOutcome)
	}
	s.settledOutcomes[canonicalPath] = outcome
	if outcome.kind == transfer.FileCollision {
		s.rememberCollision(canonicalPath, outcome.fileID)
	}
}

// A failed advisory append must not turn a file collision into a lost
// settlement. The journal still fences all writes if rollback failed.
func (s *Session) rememberCollision(path string, id catalog.FileID) {
	if err := s.op.journal.recordCollision(path, id); err != nil {
		s.traceCheckpointDecision(id, "failed", "record_destination_collision", err)
	}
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

func (s *Session) tryReconcilePublishingByPath(ctx context.Context, recovery publicationRecovery) (bool, error) {
	pub := recovery.intent
	phys, err := s.names.resolve(pub.Path)
	if err != nil || phys == "" {
		return false, nil
	}
	parentRel, physLeaf := splitLogicalPath(phys)
	parentDir, owned, err := openRelativeDir(s.op.resultDir, parentRel)
	if err != nil {
		return false, nil
	}
	if owned {
		defer parentDir.Close()
	}
	result, err := s.reconcilePublication(ctx, recovery, parentDir, physLeaf)
	if err == nil && result == publicationMissing && recovery.guard == nil {
		// Lookup may be the last operation before a pause. Do not wait for
		// BeginFile to invalidate a checkpoint whose two names are absent.
		err = s.recordPendingRetry(ctx, stageGuard{FileID: pub.FileID, Path: pub.Path, PartName: pub.PartName})
	}
	return result == publicationVerified && err == nil, err
}

// A pending retry protects the old private name without invalidating proof
// of a public rename. The first replacement checkpoint supersedes both.
type publicationRecovery struct {
	intent *publishingEntry
	guard  *stageGuard
}

func (r publicationRecovery) canReconcileDelivery(id catalog.FileID) bool {
	p := r.intent
	if p == nil || p.FileID != id || (p.BlockedReason != 0 && p.BlockedReason != transfer.ItemBlockPublicationAmbiguous) {
		return false
	}
	return r.guard == nil || (r.guard.Reason == 0 && r.guard.protects(id, p.PartName))
}

type publicationResult uint8

const (
	publicationStagePresent publicationResult = iota + 1
	publicationMissing
	publicationCollision
	publicationVerified
)

func (s *Session) publicationConflict(ctx context.Context, recovery publicationRecovery, decision string) (publicationResult, error) {
	pub := *recovery.intent
	// A guard already withdraws progress. Replaying a new publishing intent
	// would release that guard even though we only inspected the public file.
	if recovery.guard == nil && pub.BlockedReason != transfer.ItemBlockPublicationAmbiguous {
		pub.BlockedReason = transfer.ItemBlockPublicationAmbiguous
		if err := s.op.journal.recordPublishing(pub, true); err != nil {
			s.traceCheckpointDecision(pub.FileID, "failed", decision, err)
			return 0, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "record publication collision", err))
		}
	}
	if recovery.guard != nil {
		// LookupDelivery can be the last call before pause. Its pending guard
		// protects the old name but has no publication block of its own.
		s.rememberCollision(pub.Path, pub.FileID)
	}
	s.traceCheckpointDecision(pub.FileID, "collision", decision, nil)
	return publicationCollision, nil
}

func (s *Session) reconcilePublication(ctx context.Context, recovery publicationRecovery, parentDir *containerfs.Dir, physLeaf string) (publicationResult, error) {
	pub := recovery.intent
	partKind, _, err := containerfs.LstatChild(s.op.opDir, pub.PartName)
	if err != nil {
		return 0, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect staged file", err)
	}
	if partKind != containerfs.EntryAbsent {
		return publicationStagePresent, nil
	}
	kind, size, statErr := containerfs.LstatChild(parentDir, physLeaf)
	if statErr != nil {
		return 0, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect published file", statErr)
	}
	if kind == containerfs.EntryAbsent {
		return publicationMissing, nil
	}
	if kind != containerfs.EntryRegularFile || size != pub.ExactSize {
		return s.publicationConflict(ctx, recovery, "publication_mismatch")
	}
	if pub.PublicationIdentity == "" {
		// Volumes without persistent file identities cannot prove in O(1) that
		// an existing public destination entry is this task's renamed stage.
		// Report collision rather than adopting an unverified file or rereading.
		return s.publicationConflict(ctx, recovery, "publication_identity_unavailable")
	}
	destFile, openErr := s.openPublishedFile(ctx, pub.FileID, parentDir, physLeaf)
	if errors.Is(openErr, fs.ErrNotExist) {
		return publicationMissing, nil
	}
	if errors.Is(openErr, ErrUnsafeNamespace) {
		return s.publicationConflict(ctx, recovery, "publication_mismatch")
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
		return s.publicationConflict(ctx, recovery, "publication_mismatch")
	}
	actualFP, fpErr := samplePublicationFingerprint(destFile, pub.ExactSize)
	if fpErr != nil {
		return 0, wrapFileFault(ctx, transferfault.OutputStateIO, "verify published file", fpErr)
	}
	if actualFP != pub.Fingerprint {
		return s.publicationConflict(ctx, recovery, "publication_mismatch")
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

// Reconcile private evidence before checking the public name. A restored
// checkpoint remains reusable even while the destination prevents admission.
func (s *Session) admitRecoveredTransactionLocked(
	ctx context.Context,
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
	occupied, err := destinationOccupied(ctx, parent.dir, physLeaf)
	if err != nil {
		return transfer.FileStart{}, errors.Join(err, stage.Close())
	}
	if occupied {
		_ = stage.Close()
		event.decision = "collision"
		event.checkpointDecision = "destination_collision"
		event.retainedBytes = reusedBytes
		emitTrace(s.authority.diagnostics, event)
		return s.settleCollisionLocked(canonicalPath, file.Target())
	}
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

func (s *Session) resumePublishingStageLocked(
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
		return s.handleRevisionMismatchLocked(ctx, file, binding, parent, physLeaf, comparison, pub.evidence(), publishingToRecord(pub))
	}

	proof := pub.evidence()
	stage, start, err := s.recoverStageLocked(
		ctx, file, binding, parent, physLeaf, pub.PartName, proof,
	)
	if stage.File() == nil {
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
		ctx, file, binding, parent, physLeaf, stage, proof.ranges,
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
	part, verdict, err := s.openVerifiedStage(ctx, partName, proof, nil)
	if err != nil {
		return containerfs.StagedFile{}, transfer.FileStart{}, err
	}
	if part != nil {
		return containerfs.NewStagedFile(s.op.opDir, partName, part), transfer.FileStart{}, nil
	}
	if verdict == stageAbsent {
		start, err := s.beginGuardedRetryLocked(ctx, file, binding, parent, physLeaf, partName, 0)
		return containerfs.StagedFile{}, start, err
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
		return s.handleRevisionMismatchLocked(ctx, file, binding, parent, physLeaf, comparison, partial.evidence(), partialToRecord(partial))
	}

	proof := partial.evidence()
	stage, start, err := s.recoverStageLocked(
		ctx, file, binding, parent, physLeaf, partial.PartName, proof,
	)
	if stage.File() == nil {
		return start, err
	}

	reusedBytes := rangeTotalBytes(partial.Ranges)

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
		ctx, file, binding, parent, physLeaf, stage, proof.ranges,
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
