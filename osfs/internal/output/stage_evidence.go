package output

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

// Only a checkpoint carries source lineage and reusable progress. A scratch
// claim can outlive it, but cannot authorize either resume or publication.
type stageEvidence struct {
	scratchClaim
	source     content.RevisionSourceEvidence
	generation uint64
	ranges     content.RangeSet

	// Resolving a conflict cannot explain growth after a pause. A nil
	// boundary still allows for writes interrupted before the next checkpoint.
	closedExtent *uint64
}

func (p partialEntry) evidence() stageEvidence {
	ranges, err := content.NewRangeSet(p.Ranges)
	if err != nil {
		return stageEvidence{}
	}
	return stageEvidence{
		scratchClaim: p.claim(),
		closedExtent: p.ClosedExtent,
		source:       content.RevisionSourceEvidence{FileRevision: p.Revision, ExactSize: p.ExactSize, SourceMetadata: p.Metadata},
		generation:   p.CheckpointGen, ranges: ranges,
	}
}

func (p publishingEntry) evidence() stageEvidence {
	ranges, err := fullRangeSet(p.ExactSize)
	if err != nil {
		return stageEvidence{}
	}
	return stageEvidence{
		scratchClaim: p.claim(),
		source:       content.RevisionSourceEvidence{FileRevision: p.Revision, ExactSize: p.ExactSize, SourceMetadata: p.Metadata},
		generation:   p.CheckpointGen, ranges: ranges,
	}
}

// Only confirmed observations can change checkpoint ownership. A failed
// query must never masquerade as displacement or lack of persistent IDs.
type stageVerification uint8

const (
	stageContentMismatch stageVerification = iota
	stageAbsent
	stageIdentityConflict
	stageTruncated
	stageEmptyUnidentified
	stageSamplesMatch
	stageIdentityAndSamplesMatch
)

func (v stageVerification) matches() bool {
	return v == stageSamplesMatch || v == stageIdentityAndSamplesMatch
}

func (c scratchClaim) verify(file *os.File, identify func(*os.File) (nativeObjectID, error)) (stageVerification, error) {
	verdict, _, err := c.inspect(file, identify)
	return verdict, err
}

// The size that passed verification is the only useful baseline for tracking
// later writes. A second stat could already include unrelated changes.
func (c scratchClaim) inspect(file *os.File, identify func(*os.File) (nativeObjectID, error)) (stageVerification, uint64, error) {
	match := stageSamplesMatch
	if c.identity.Valid() {
		id, err := identify(file)
		if err != nil {
			return 0, 0, err
		}
		if id.Valid() {
			if id != c.identity {
				return stageIdentityConflict, 0, nil
			}
			match = stageIdentityAndSamplesMatch
		}
	}
	info, err := file.Stat()
	if err != nil {
		return 0, 0, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return stageContentMismatch, 0, nil
	}
	ok, err := c.matches(file, uint64(info.Size()))
	if err != nil {
		return 0, 0, err
	}
	if ok {
		return match, uint64(info.Size()), nil
	}
	// A truncated checkpoint has no payload to duplicate on restart. Only
	// a matching physical ID can still authorize removing its empty shell.
	if info.Size() == 0 {
		if match == stageIdentityAndSamplesMatch {
			return stageTruncated, 0, nil
		}
		return stageEmptyUnidentified, 0, nil
	}
	return stageContentMismatch, 0, nil
}

// A successful open already verifies the handle type. Only probe the name
// after failure: access denial alone cannot distinguish a directory from a
// temporarily locked file. A failed probe preserves the original I/O error.
func (s *Session) openVerifiedStage(ctx context.Context, name string, proof stageEvidence, guard *stageGuard) (transactionStage, stageVerification, error) {
	part, err := containerfs.OpenChildFile(s.op.opDir, name, os.O_RDWR, publicFileMode)
	if err != nil {
		missing := errors.Is(err, fs.ErrNotExist)
		switch {
		case ctx.Err() != nil:
			return transactionStage{}, 0, ctx.Err()
		case missing && guard == nil:
			// Only an initial open can establish absence. A guarded retry
			// just observed a regular file, so a missing name there is a race.
			return transactionStage{}, stageAbsent, nil
		case !missing:
			kind, _, statErr := containerfs.LstatChild(s.op.opDir, name)
			if statErr == nil && (kind == containerfs.EntryDirectory || kind == containerfs.EntryOther) {
				return transactionStage{}, stageIdentityConflict, nil
			}
		}
		s.traceCheckpointDecision(proof.fileID, "retained", "open_failed", err)
		return transactionStage{}, 0, wrapFileFault(ctx, transferfault.OutputStateIO, "open staged file", err)
	}
	verdict, size, err := proof.verifyResume(part, s.identifyFile)
	if err == nil && guard.accepts(verdict) {
		return transactionStage{
			StagedFile: containerfs.NewStagedFile(s.op.opDir, name, part),
			ownership:  stageRecovered,
			origin:     stageOrigin{size: size, owned: min(size, proof.limit)},
		}, verdict, nil
	}
	if err = errors.Join(err, part.Close()); err != nil {
		s.traceCheckpointDecision(proof.fileID, "retained", "unverified", err)
		return transactionStage{}, 0, wrapFileFault(ctx, transferfault.OutputStateIO, "verify staged file", err)
	}
	return transactionStage{}, verdict, nil
}

func (e stageEvidence) verifyResume(file *os.File, identify func(*os.File) (nativeObjectID, error)) (stageVerification, uint64, error) {
	if e.generation == 0 {
		return stageContentMismatch, 0, nil
	}
	// A paused writer can reuse verified ranges even if its tail changed.
	// Only bytes explicitly covered by those ranges are trusted.
	e.limit = e.source.ExactSize
	return e.inspect(file, identify)
}

// A guard restricts use of a name, independently of the byte evidence saved
// for it. A pending retry (no block reason) still protects the old slot.
type stageGuard struct {
	FileID         catalog.FileID
	Path, PartName string
	Reason         transfer.ItemBlockReason
}

func (g stageGuard) protects(id catalog.FileID, partName string) bool {
	return g.FileID == id && g.PartName == partName
}

func (g stageGuard) record() journalRecord {
	return journalRecord{Kind: "guard", FileID: hex.EncodeToString(g.FileID.Bytes()),
		Path: g.Path, PartName: g.PartName, BlockedReason: uint16(g.Reason)}
}

// A known displacement (including a previously empty slot) requires the
// original identity. Bad samples alone can be resolved on volatile volumes.
func (g *stageGuard) accepts(v stageVerification) bool {
	switch {
	case g == nil, g.Reason == transfer.ItemBlockCheckpointInvalid:
		return v.matches()
	case g.Reason == transfer.ItemBlockPublicationAmbiguous:
		return false
	default:
		return v == stageIdentityAndSamplesMatch
	}
}

func (s *Session) recordStageConflict(ctx context.Context, guard *stageGuard, verdict stageVerification) error {
	decision := "invalid"
	guard.Reason = transfer.ItemBlockCheckpointInvalid
	if verdict == stageIdentityConflict {
		guard.Reason, decision = transfer.ItemBlockOwnedObjectUnknown, "identity_conflict"
	}
	s.traceCheckpointDecision(guard.FileID, "rejected", decision, nil)
	if err := s.op.journal.recordGuard(*guard); err != nil {
		return DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "record stage conflict", err))
	}
	return nil
}

func (j *taskJournal) evidenceFor(fileID catalog.FileID, path, name string) stageEvidence {
	j.mu.Lock()
	defer j.mu.Unlock()
	if p, ok := j.state.partials[path]; ok && p.FileID == fileID && p.PartName == name {
		return p.evidence()
	}
	if p, ok := j.state.publishing[path]; ok && p.FileID == fileID && p.PartName == name {
		return p.evidence()
	}
	return stageEvidence{}
}

// Keep the same verified handle through admission. Reopening the name after
// verification would allow a second replacement to inherit the checkpoint.
func (s *Session) restoreGuardedStageLocked(ctx context.Context, file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding, parent fileParent, leaf string, guard stageGuard,
) (transfer.FileStart, bool, error) {
	proof := s.op.journal.evidenceFor(guard.FileID, guard.Path, guard.PartName)
	if proof.generation == 0 {
		return transfer.FileStart{}, false, nil
	}
	comparison := content.CompareRevisionMetadata(proof.source, file.Descriptor().SourceEvidence())
	if !comparison.AllowsReuse() {
		return transfer.FileStart{}, false, nil
	}
	stage, verdict, err := s.openVerifiedStage(ctx, guard.PartName, proof, &guard)
	if err != nil {
		return transfer.FileStart{}, true, err
	}
	if stage.File() == nil {
		s.traceCheckpointDecision(guard.FileID, "retained", "guard_unverified", nil)
		// Displacement supersedes the original sample failure. Persist it
		// before a remount can make identity comparison unavailable.
		if verdict == stageIdentityConflict && guard.Reason == transfer.ItemBlockCheckpointInvalid {
			if err := s.recordStageConflict(ctx, &guard, verdict); err != nil {
				return transfer.FileStart{}, true, err
			}
			start, err := s.blockFileLocked(guard.Path, binding.Target(), guard.Reason)
			return start, true, err
		}
		return transfer.FileStart{}, false, nil
	}
	bytes := rangeTotalBytes(proof.ranges.Ranges())
	// Rebind to the current source revision before dropping the guard. A
	// recovered pre-rename intent is now a fully downloaded private file.
	entry := newPartialEntry(binding, guard.Path, guard.PartName)
	entry.StageIdentity = proof.identity
	entry.ClosedExtent = proof.closedExtent
	entry.CheckpointGen = proof.generation + 1
	entry.Ranges = proof.ranges.Ranges()
	entry.Fingerprint, err = sampleStageRangesFingerprint(stage.File(), entry.Ranges)
	if err == nil {
		err = s.op.journal.recordPartial(entry, true)
	}
	if err != nil {
		return transfer.FileStart{}, true, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "restore guarded stage", errors.Join(err, stage.Close())))
	}
	s.traceCheckpointDecision(guard.FileID, "reconciled", "guard_verified", nil)
	start, err := s.admitRecoveredTransactionLocked(ctx, file, binding, parent, leaf, stage, proof.ranges, entry.CheckpointGen, proof.source.FileRevision, comparison.Reason, bytes)
	return start, true, err
}

// The displayed filename is for inspection only. A restart confirms one
// revision of a checkpoint, never a pathname or the next writer at that name.
func revisionRestartID(op receivecontract.OperationID, rec journalRecord) string {
	if op.IsZero() || rec.BlockedReason != uint16(transfer.ItemBlockRevisionConflict) {
		return ""
	}
	encoded, err := encodeJournalLine(rec)
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write(op.Bytes())
	h.Write(encoded)
	return hex.EncodeToString(h.Sum(nil))
}

// Keep review data sparse. Inventory may also contain millions of receipts.
type fileReview struct {
	target, concurrentDestination receivecontract.ReviewTarget
	restartID                     string
	reason                        RecoveryItemBlockReason
}

func (i RecoveryItem) inspection() fileReview {
	if i.review == nil {
		return fileReview{}
	}
	return *i.review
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

type reviewLocations struct {
	root, opDir *containerfs.Dir
	diagnostics diagnostics.Sink
}

func (locations reviewLocations) inspect(state *journalState, key string, reason transfer.ItemBlockReason) *fileReview {
	id, collided := state.collisions[key]
	if !collided && reason == 0 {
		return nil
	}
	var review fileReview
	if reason != 0 {
		review.reason = projectItemBlockReason(reason)
		if state.hasMeta {
			locations.inspectCheckpoint(state, key, reason, &review)
		}
	}
	if !collided || reason == transfer.ItemBlockPublicationAmbiguous {
		return &review
	}
	target := state.destinationReviewTarget(locations.root, key)
	if reason == 0 {
		review.reason = RecoveryItemBlockDestinationCollision
		review.target = target
	} else {
		// Private-file evidence cannot confer replacement rights over the
		// public entry. Preserve both locations under one file identity.
		review.concurrentDestination = target
	}
	emitTrace(locations.diagnostics, traceEvent{
		component: "file", operation: "review_conflict", decision: string(target.Kind),
		checkpointDecision: "destination_collision", operationID: state.meta.Intent.OperationID(), fileID: id,
	})
	return &review
}

func (locations reviewLocations) inspectCheckpoint(state *journalState, key string, reason transfer.ItemBlockReason, review *fileReview) {
	op := state.meta.Intent.OperationID()
	var name string
	var id catalog.FileID
	var rec journalRecord
	g, guarded := state.guards[key]
	if guarded {
		id, name = g.FileID, g.PartName
	} else if p, ok := state.partials[key]; ok {
		id, name, rec = p.FileID, p.PartName, partialToRecord(p)
	} else if p, ok := state.publishing[key]; ok {
		id, name, rec = p.FileID, p.PartName, publishingToRecord(p)
	}
	if op.IsZero() || !managedStageName(name, id) {
		return
	}

	// A publishing conflict is recorded only after observing a missing stage.
	// A guard, in contrast, checks the private slot first on every retry.
	if reason == transfer.ItemBlockPublicationAmbiguous && !guarded {
		review.target = state.destinationReviewTarget(locations.root, key)
	} else {
		dir := path.Join(ControlDirName, hex.EncodeToString(op.Bytes()))
		kind, _, err := containerfs.LstatChild(locations.opDir, name)
		switch {
		case err == nil && kind == containerfs.EntryAbsent && reason == transfer.ItemBlockPublicationAmbiguous:
			review.target = state.destinationReviewTarget(locations.root, key)
		case err == nil && kind == containerfs.EntryRegularFile:
			review.target = receivecontract.ReviewTarget{Kind: receivecontract.ReviewTemporaryFile, Path: path.Join(dir, name)}
			review.restartID = revisionRestartID(op, rec)
		default:
			review.target = receivecontract.ReviewTarget{Kind: receivecontract.ReviewDirectory, Path: dir}
		}
	}
	// A native spelling may contain a drive or stream separator in the
	// portable control contract. Keep the operation visible for review.
	if !review.target.Valid() {
		review.target = receivecontract.ReviewTarget{Kind: receivecontract.ReviewDirectory, Path: "."}
	}
	emitTrace(locations.diagnostics, traceEvent{
		component: "file", operation: "review_conflict", decision: string(review.target.Kind),
		checkpointDecision: reason.DiagnosticName(), operationID: op, fileID: id,
	})
}

// Review is advisory. If the entry disappeared or became unsafe, reveal a
// verified parent without changing the checkpoint or granting write access.
func (state *journalState) destinationReviewTarget(root *containerfs.Dir, logical string) receivecontract.ReviewTarget {
	fallback := receivecontract.ReviewTarget{Kind: receivecontract.ReviewDirectory, Path: "."}
	if root == nil {
		return fallback
	}
	result, owned, err := openReservedResult(root, state.meta)
	if err != nil {
		return fallback
	}
	reservation, _ := state.meta.Intent.MaterializationPlan().DestinationReservation()
	if owned {
		defer result.Close()
		fallback.Path = reservation.PhysicalName()
		if !fallback.Valid() {
			return receivecontract.ReviewTarget{Kind: receivecontract.ReviewDirectory, Path: "."}
		}
	}
	layout := nameLayout{reservation: reservation, mappings: state.names}
	relative, err := layout.resolveRelative(logical)
	if err != nil || relative == "" {
		return fallback
	}
	parentPath, leaf := splitLogicalPath(relative)
	parent, closeParent, err := openRelativeDir(result, parentPath)
	if err != nil {
		return fallback
	}
	if closeParent {
		defer parent.Close()
		nested := receivecontract.ReviewTarget{Kind: receivecontract.ReviewDirectory, Path: path.Join(fallback.Path, parentPath)}
		if !nested.Valid() {
			return fallback
		}
		fallback = nested
	}
	if kind, _, err := containerfs.LstatChild(parent, leaf); err != nil || kind != containerfs.EntryRegularFile {
		return fallback
	}
	target := receivecontract.ReviewTarget{Kind: receivecontract.ReviewDestinationFile, Path: path.Join(fallback.Path, leaf)}
	if !target.Valid() {
		return fallback
	}
	return target
}

func (s *Session) handleRevisionMismatchLocked(
	ctx context.Context, file transfer.MaterializationFile, binding transfer.MaterializedFileBinding,
	parent fileParent, leaf string, comparison content.RevisionComparisonEvidence,
	proof stageEvidence, checkpoint journalRecord,
) (transfer.FileStart, error) {
	desc := file.Descriptor()
	event := s.revisionTrace(desc, proof.source.FileRevision, comparison.Reason)
	event.retainedBytes = rangeTotalBytes(proof.ranges.Ranges())
	if comparison.Comparison == content.RevisionComparisonUnavailable {
		event.decision = "isolated_failure"
		emitTrace(s.authority.diagnostics, event)
		srcFault, _ := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceUnavailable)
		return transfer.FileStart{}, transferfault.Wrap(srcFault, errors.New("revision comparison evidence unavailable"))
	}
	// Recheck inside the original operation's lease, after discovering the
	// current source. A restored source takes the normal reuse path instead.
	if checkpoint.BlockedReason == uint16(transfer.ItemBlockRevisionConflict) && managedStageName(checkpoint.PartName, desc.FileID()) {
		kind, _, err := containerfs.LstatChild(s.op.opDir, checkpoint.PartName)
		if err != nil {
			return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "inspect revision checkpoint", err)
		}
		if kind == containerfs.EntryAbsent {
			return s.beginGuardedRetryLocked(ctx, file, binding, parent, leaf, checkpoint.PartName, 0)
		}
		if token := s.authority.restartCheckpoint; token != "" && token == revisionRestartID(s.intent.OperationID(), checkpoint) {
			return s.restartRevisionLocked(ctx, file, binding, parent, leaf, proof.scratchClaim, checkpoint.PartName)
		}
		return s.blockFileLocked(checkpoint.Path, file.Target(), transfer.ItemBlockRevisionConflict)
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

func (s *Session) restartRevisionLocked(ctx context.Context, file transfer.MaterializationFile,
	binding transfer.MaterializedFileBinding, parent fileParent, leaf string, claim scratchClaim, name string,
) (transfer.FileStart, error) {
	key := file.MaterializationRelativePath().String()
	occupied, err := destinationOccupied(ctx, parent.dir, leaf)
	if err != nil {
		return transfer.FileStart{}, err
	}
	if occupied {
		return s.settleCollisionLocked(key, file.Target())
	}
	if err := ctx.Err(); err != nil {
		return transfer.FileStart{}, err
	}
	// Unlink through the verified handle. A replacement or unexplained
	// growth requires manual resolution even with explicit restart consent.
	verdict := stageIdentityConflict
	removed, err := removeScratchFile(s.op.opDir, name, func(f *os.File) (bool, error) {
		v, err := claim.verify(f, s.identifyFile)
		verdict = v
		return v.matches() || v == stageTruncated, err
	})
	if err != nil {
		s.traceCheckpointDecision(claim.fileID, "failed", "restart_revision", err)
		return transfer.FileStart{}, wrapFileFault(ctx, transferfault.OutputStateIO, "retire revision checkpoint", err)
	}
	if !removed {
		if verdict.matches() || verdict == stageTruncated {
			verdict = stageIdentityConflict
		}
		guard := stageGuard{FileID: claim.fileID, Path: key, PartName: name}
		if err := s.recordStageConflict(ctx, &guard, verdict); err != nil {
			return transfer.FileStart{}, err
		}
		return s.blockFileLocked(key, file.Target(), guard.Reason)
	}
	s.traceCheckpointDecision(claim.fileID, "reconciled", "restart_revision", nil)
	return s.beginGuardedRetryLocked(ctx, file, binding, parent, leaf, name, 0)
}
