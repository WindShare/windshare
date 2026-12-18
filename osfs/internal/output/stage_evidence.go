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

type identityRequirement uint8

const (
	allowSampledIdentity identityRequirement = iota
	requirePersistentIdentity
)

// A missing capability permits bounded samples. An I/O error must remain
// retryable, and a conflicting identity always vetoes a sample match.
func (c scratchClaim) verify(file *os.File, identify func(*os.File) (nativeObjectID, error), requirement identityRequirement) (bool, error) {
	if c.identity.Valid() {
		id, err := identify(file)
		if err != nil || (id.Valid() && id != c.identity) {
			return false, err
		}
		if !id.Valid() && requirement == requirePersistentIdentity {
			return false, nil
		}
	} else if requirement == requirePersistentIdentity {
		return false, nil
	}
	return inspectStageFile(file, c.matches)
}

func (e stageEvidence) canResume(file *os.File, identify func(*os.File) (nativeObjectID, error)) (bool, error) {
	if e.generation == 0 {
		return false, nil
	}
	// A paused writer can reuse verified ranges even if its tail changed.
	// Only bytes explicitly covered by those ranges are trusted.
	e.limit = e.source.ExactSize
	return e.verify(file, identify, allowSampledIdentity)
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
	if !proof.identity.Valid() {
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
	valid, err := proof.verify(part, s.identifyFile, requirePersistentIdentity)
	if !valid || err != nil {
		err = errors.Join(err, part.Close())
		s.traceCheckpointDecision(guard.FileID, "retained", "guard_unverified", err)
		if err != nil {
			return transfer.FileStart{}, true, wrapFileFault(ctx, transferfault.OutputStateIO, "verify guarded stage", err)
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
