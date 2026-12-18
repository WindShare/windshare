package output

import (
	"context"
	"errors"
	"os"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

// Only a checkpoint carries source lineage and reusable progress. A scratch
// claim can outlive it, but cannot authorize either resume or publication.
type stageEvidence struct {
	scratchClaim
	source     content.RevisionSourceEvidence
	generation uint64
	ranges     content.RangeSet
}

func (p partialEntry) evidence() stageEvidence {
	ranges, err := content.NewRangeSet(p.Ranges)
	if err != nil {
		return stageEvidence{}
	}
	return stageEvidence{
		scratchClaim: p.claim(),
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

// Verification reports what the handle proves. A read error stays retryable
// and must never masquerade as a volume without persistent file IDs.
type stageVerification uint8

const (
	stageContentMismatch stageVerification = iota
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
	match := stageSamplesMatch
	if c.identity.Valid() {
		id, err := identify(file)
		if err != nil {
			return 0, err
		}
		if id.Valid() {
			if id != c.identity {
				return stageIdentityConflict, nil
			}
			match = stageIdentityAndSamplesMatch
		}
	}
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return stageContentMismatch, nil
	}
	ok, err := c.matches(file, uint64(info.Size()))
	if err != nil {
		return 0, err
	}
	if ok {
		return match, nil
	}
	// A truncated checkpoint has no payload to duplicate on restart. Only
	// a matching physical ID can still authorize removing its empty shell.
	if info.Size() == 0 {
		if match == stageIdentityAndSamplesMatch {
			return stageTruncated, nil
		}
		return stageEmptyUnidentified, nil
	}
	return stageContentMismatch, nil
}

func (e stageEvidence) verifyResume(file *os.File, identify func(*os.File) (nativeObjectID, error)) (stageVerification, error) {
	if e.generation == 0 {
		return stageContentMismatch, nil
	}
	// A paused writer can reuse verified ranges even if its tail changed.
	// Only bytes explicitly covered by those ranges are trusted.
	e.limit = e.source.ExactSize
	return e.verify(file, identify)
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
	part, err := containerfs.OpenChildFile(s.op.opDir, guard.PartName, os.O_RDWR, publicFileMode)
	if err != nil {
		return transfer.FileStart{}, true, wrapFileFault(ctx, transferfault.OutputStateIO, "open guarded stage", err)
	}
	verdict, err := proof.verifyResume(part, s.identifyFile)
	if err != nil || !guard.accepts(verdict) {
		err = errors.Join(err, part.Close())
		s.traceCheckpointDecision(guard.FileID, "retained", "guard_unverified", err)
		if err != nil {
			return transfer.FileStart{}, true, wrapFileFault(ctx, transferfault.OutputStateIO, "verify guarded stage", err)
		}
		// A later ID conflict supersedes the original sample failure. Persist
		// it before a remount can make identity comparison unavailable.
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
	if start, settled, err := s.preflightRecoveredStageCollisionLocked(ctx, file, parent.dir, leaf, part, proof.source.FileRevision, comparison.Reason, bytes); settled {
		return start, true, err
	}
	// Rebind to the current source revision before dropping the guard. A
	// recovered pre-rename intent is now a fully downloaded private file.
	entry := newPartialEntry(binding, guard.Path, guard.PartName)
	entry.StageIdentity = proof.identity
	entry.CheckpointGen = proof.generation + 1
	entry.Ranges = proof.ranges.Ranges()
	entry.Fingerprint, err = sampleStageRangesFingerprint(part, entry.Ranges)
	if err == nil {
		err = s.op.journal.recordPartial(entry, true)
	}
	if err != nil {
		return transfer.FileStart{}, true, DiagnoseFailure(FailureDurability, wrapFileFault(ctx, transferfault.OutputStateIO, "restore guarded stage", errors.Join(err, part.Close())))
	}
	s.traceCheckpointDecision(guard.FileID, "reconciled", "guard_verified", nil)
	stage := containerfs.NewStagedFile(s.op.opDir, guard.PartName, part)
	start, err := s.admitRecoveredTransactionLocked(file, binding, parent, leaf, stage, proof.ranges, entry.CheckpointGen, proof.source.FileRevision, comparison.Reason, bytes)
	return start, true, err
}
