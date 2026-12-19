//go:build windows || linux || darwin

package output

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

func requireDestinationCollision(t *testing.T, d *stagedDownload) {
	t.Helper()
	start, err := d.session.BeginFile(t.Context(), d.file)
	if result, ok := start.ImmediateSettlement(); err != nil || !ok || result.Kind() != transfer.FileCollision {
		t.Fatalf("collision: start=%+v err=%v", start, err)
	}
}

func requireDestinationReview(t *testing.T, d *stagedDownload, state RecoveryItemState, saved uint64) RecoverySummary {
	t.Helper()
	s := assertSavedRecoveryItem(t, d, state, saved)
	item := s.Items()[0]
	target := item.ReviewTarget()
	if item.BlockReason() != RecoveryItemBlockDestinationCollision || item.RestartID() != "" ||
		item.CanonicalPath() != d.file.ArtifactPath().String() || target.Kind != receivecontract.ReviewDestinationFile ||
		filepath.Join(d.root, filepath.FromSlash(target.Path)) != d.final {
		t.Fatalf("wrong destination review: %+v", item)
	}
	return s
}

func TestDestinationCollisionPreservesReusableDataAcrossRetries(t *testing.T) {
	for _, tc := range []struct {
		stage string
		saved uint64
	}{{"partial", 1}, {"publishing", 2}} {
		t.Run(tc.stage, func(t *testing.T) {
			t.Parallel()
			d := prepareRecoveryCheckpoint(t, tc.stage)
			if err := os.WriteFile(d.final, []byte("other"), privateFileMode); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				requireDestinationCollision(t, d)
				// Compaction must replay the collision after its checkpoint.
				j := d.session.op.journal
				j.mu.Lock()
				err := j.compactLocked()
				j.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				s := requireDestinationReview(t, d, RecoveryItemResumable, tc.saved)
				if s.State() != RecoveryOperationResumable || s.UnverifiedBytes() != 0 || s.PartialFiles() != 1 {
					t.Fatalf("collision withdrew or duplicated saved progress: %+v", s)
				}
				d.reopen(t, recoveryFileSize)
			}
			requireScratchContents(t, d.final, "other")
			if err := os.Rename(d.final, filepath.Join(d.root, "moved")); err != nil {
				t.Fatal(err)
			}
			tx := d.begin(t, tc.saved)
			if tc.saved < recoveryFileSize {
				if err := tx.WriteRange(t.Context(), tc.saved, []byte("b")); err != nil {
					t.Fatal(err)
				}
			}
			if settled, err := tx.Commit(t.Context()); err != nil || settled.Kind() != transfer.FilePublished {
				t.Fatalf("retry: %v, %v", settled.Kind(), err)
			}
			item := assertSavedRecoveryItem(t, d, RecoveryItemPublished, 0).Items()[0]
			if item.BlockReason() != RecoveryItemBlockNone || item.ReviewTarget().Valid() {
				t.Fatalf("obsolete collision after delivery: %+v", item)
			}
			requireScratchContents(t, d.final, "ab")
		})
	}
}

func TestDestinationCollisionWithoutCheckpoint(t *testing.T) {
	t.Parallel()
	d := newStagedDownload(t, recoveryFileSize)
	if err := os.WriteFile(d.final, []byte("other"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	requireDestinationCollision(t, d)
	s := requireDestinationReview(t, d, RecoveryItemIncomplete, 0)
	if s.PartialFiles() != 0 || s.UnverifiedBytes() != 0 || s.State() != RecoveryOperationIncomplete {
		t.Fatalf("collision invented progress: %+v", s)
	}
	if err := os.Rename(d.final, filepath.Join(d.root, "moved")); err != nil {
		t.Fatal(err)
	}
	r := Recovery{RootPath: d.root}
	review, err := r.Lookup(t.Context(), s.OperationID())
	if err != nil || len(review.Items()) != 1 {
		t.Fatalf("lookup: %+v, %v", review, err)
	}
	target := review.Items()[0].ReviewTarget()
	if target.Kind != receivecontract.ReviewDirectory || filepath.Join(d.root, filepath.FromSlash(target.Path)) != filepath.Dir(d.final) {
		t.Fatalf("expected verified parent: %+v", target)
	}
	d.reopen(t, recoveryFileSize)
	tx := d.begin(t, 0)
	if err := tx.WriteRange(t.Context(), 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Pause(t.Context()); err != nil {
		t.Fatal(err)
	}
	if item := assertSavedRecoveryItem(t, d, RecoveryItemResumable, 1).Items()[0]; item.BlockReason() != RecoveryItemBlockNone {
		t.Fatalf("new checkpoint retained stale collision: %+v", item)
	}
}

func TestResolvedDestinationDoesNotReturnAfterPauseWithoutWriting(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	if err := os.WriteFile(d.final, []byte("other"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	requireDestinationCollision(t, d)
	if err := os.Rename(d.final, filepath.Join(d.root, "moved")); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, recoveryFileSize)
	d.begin(t, 1)
	item := assertSavedRecoveryItem(t, d, RecoveryItemResumable, 1).Items()[0]
	if item.BlockReason() != RecoveryItemBlockNone {
		t.Fatalf("successful admission left a stale conflict: %+v", item.inspection())
	}
}

func TestPendingPublicationReviewSurvivesLookupAndRetry(t *testing.T) {
	t.Parallel()
	d := publishWithoutReceipt(t, []byte("ab"))
	if err := os.Rename(d.final, filepath.Join(d.root, "original")); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, recoveryFileSize)
	if _, err := d.begin(t, 0).Pause(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, recoveryFileSize)
	if err := os.WriteFile(d.final, []byte("other"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if _, found, err := d.session.LookupDelivery(t.Context(), d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String()); found || err != nil {
		t.Fatalf("lookup: %t, %v", found, err)
	}
	if s := requireDestinationReview(t, d, RecoveryItemIncomplete, 0); s.UnverifiedBytes() != recoveryFileSize {
		t.Fatalf("lost original publication evidence: %+v", s)
	}
	d.reopen(t, recoveryFileSize)
	requireDestinationCollision(t, d)
	requireDestinationReview(t, d, RecoveryItemIncomplete, 0)
}

func TestConcurrentCheckpointAndDestinationReview(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	if err := os.WriteFile(d.part, []byte("z"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.final, []byte("other"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	requireDestinationCollision(t, d)
	item := assertSavedRecoveryItem(t, d, RecoveryItemBlocked, 0).Items()[0]
	other := item.ConcurrentDestination()
	if item.BlockReason() != RecoveryItemBlockCheckpointInvalid || item.RestartID() != "" ||
		item.ReviewTarget().Kind != receivecontract.ReviewTemporaryFile ||
		filepath.Join(d.root, filepath.FromSlash(item.ReviewTarget().Path)) != d.part ||
		other.Kind != receivecontract.ReviewDestinationFile || filepath.Join(d.root, filepath.FromSlash(other.Path)) != d.final {
		t.Fatalf("lost independent review location: %+v", item.inspection())
	}
	if err := os.WriteFile(d.part, []byte("a"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, recoveryFileSize)
	requireDestinationCollision(t, d)
	s := requireDestinationReview(t, d, RecoveryItemResumable, 1)
	if s.UnverifiedBytes() != 0 || s.Items()[0].ConcurrentDestination().Valid() {
		t.Fatalf("restored stage still in dispute: %+v", s)
	}
	requireScratchContents(t, d.final, "other")
}

func TestCollisionRecordFailurePreservesSettlementAndCheckpoint(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	if err := os.WriteFile(d.final, []byte("other"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	d.session.op.journal.appendHook = func(kind string) error {
		if kind == "collision" {
			return errors.New("advisory record unavailable")
		}
		return nil
	}
	requireDestinationCollision(t, d)
	assertSavedRecoveryItem(t, d, RecoveryItemResumable, 1)
	requireScratchContents(t, d.final, "other")
}
