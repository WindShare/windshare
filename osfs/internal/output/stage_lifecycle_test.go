//go:build windows || linux || darwin

package output

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
)

func TestGuardPreservesEvidenceAcrossCompactionAndReopen(t *testing.T) {
	for _, tc := range []struct {
		name              string
		publish, volatile bool
	}{
		{name: "partial"},
		{name: "publishing", publish: true},
		{name: "no persistent identity", volatile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const size = 4
			payload := []byte("test")
			d := newPublicationIdentityDownload(t, size, nil, diagnostics.Sink{})
			if tc.volatile {
				d.auth.identifyFile = volatileFileIdentity
			}
			tx := d.begin(t, 0)
			if err := tx.WriteRange(ctx, 0, payload[:2]); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
			if !tc.volatile {
				id, err := d.session.identifyFile(tx.(*fileTransaction).stage.File())
				if err != nil {
					t.Fatal(err)
				}
				if !id.Valid() {
					t.Skip("no persistent identity on this volume")
				}
			}
			want := uint64(2)
			if tc.publish {
				if err := tx.WriteRange(ctx, 2, payload[2:]); err != nil {
					t.Fatal(err)
				}
				want = size
			}
			moved := filepath.Join(d.root, "moved")
			if err := os.Rename(d.part, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(d.part, payload[:want], privateFileMode); err != nil {
				t.Fatal(err)
			}
			var settlement transfer.FileSettlement
			var err error
			if tc.publish {
				settlement, err = tx.Commit(ctx)
			} else {
				settlement, err = tx.Pause(ctx)
			}
			if err != nil || settlement.Kind() != transfer.FileItemBlocked {
				t.Fatalf("displaced: %v, %v", settlement.Kind(), err)
			}
			j := d.session.op.journal
			j.mu.Lock()
			err = j.compactLocked()
			j.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			d.reopen(t, size)
			var summary RecoverySummary
			resumable := summary.projectJournal(d.session.op.journal.state)
			items := summary.Items()
			if resumable || len(items) != 1 || items[0].State() != RecoveryItemBlocked ||
				summary.StagedBytes() != 0 || summary.UnverifiedBytes() != want ||
				summary.PartialFiles() != 1 || summary.PartialTotalBytes() != size {
				t.Fatalf("guarded progress: %+v, %+v", summary, items)
			}
			assertBlocked := func() {
				t.Helper()
				start, err := d.session.BeginFile(ctx, d.file)
				immediate, _ := start.ImmediateSettlement()
				if err != nil || immediate.Kind() != transfer.FileItemBlocked {
					t.Fatalf("adopted unverified file: %v, %v", immediate.Kind(), err)
				}
			}
			assertBlocked()
			if err := os.Rename(d.part, filepath.Join(d.root, "copy")); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(moved, d.part); err != nil {
				t.Fatal(err)
			}
			d.reopen(t, size)
			if tc.volatile {
				assertBlocked()
				return
			}
			restored := d.begin(t, want)
			if want < size {
				if err := restored.WriteRange(ctx, want, payload[want:]); err != nil {
					t.Fatal(err)
				}
			}
			if s, err := restored.Commit(ctx); err != nil || s.Kind() != transfer.FilePublished {
				t.Fatalf("restored: %v, %v", s.Kind(), err)
			}
			if data, err := os.ReadFile(d.final); err != nil || string(data) != string(payload) {
				t.Fatalf("published %q, %v", data, err)
			}
		})
	}
}

func TestOneShotPublishFailureReusesOneStage(t *testing.T) {
	ctx := t.Context()
	for _, payload := range []string{"", "complete"} {
		t.Run("file-"+payload, func(t *testing.T) {
			size := uint64(len(payload))
			d := newPublicationIdentityDownload(t, size, nil, diagnostics.Sink{})
			tx := d.begin(t, 0)
			original := d.part
			if err := tx.WriteRange(ctx, 0, []byte(payload)); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				// Force an error before rename, independently of scanner timing.
				tx.(*fileTransaction).physLeaf = ""
				if _, err := tx.Commit(ctx); err == nil {
					t.Fatal("expected publish failure")
				}
				d.reopen(t, size)
				tx = d.begin(t, size)
				if parts := partFilesInOpDirForTest(t, d.session.op.opDir.Path()); len(parts) != 1 || d.part != original {
					t.Fatalf("unexpected retry stages: %v", parts)
				}
			}
			if _, err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(d.final); err != nil || string(data) != payload {
				t.Fatalf("retry published %q, %v", data, err)
			}
		})
	}
}

func TestFailedPublishCheckpointCleansOnlyUnreferencedWriter(t *testing.T) {
	for _, replay := range []bool{false, true} {
		d := newPublicationIdentityDownload(t, 1, nil, diagnostics.Sink{})
		tx := d.begin(t, 0).(*fileTransaction)
		if err := tx.WriteRange(t.Context(), 0, []byte("x")); err != nil {
			t.Fatal(err)
		}
		tx.physLeaf = ""
		broken := failJournalRollback(t, d.session.op.journal, replay)
		if _, err := tx.Commit(t.Context()); !errors.Is(err, errJournalTailDirty) || broken.writeCalls != 1 {
			t.Fatalf("publish fault = %v", err)
		}
		if _, err := os.Stat(d.part); replay && err != nil || !replay && !os.IsNotExist(err) {
			t.Fatalf("replay=%t stage stat=%v", replay, err)
		}
		d.reopen(t, 1)
		if replay {
			d.begin(t, 1)
		} else {
			d.begin(t, 0)
		}
	}
}

func TestReplacementWhilePausedSurvivesRecoveryAndRetirement(t *testing.T) {
	for _, mode := range []string{"complete", "discard", "offline"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := newPublicationIdentityDownload(t, 3, nil, diagnostics.Sink{})
			tx := d.begin(t, 0)
			if err := tx.WriteRange(ctx, 0, []byte("old")); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Pause(ctx); err != nil {
				t.Fatal(err)
			}
			p, _ := d.session.op.journal.lookupPartial(d.file.MaterializationRelativePath().String())
			original := d.part
			saved := original
			if err := os.Rename(original, filepath.Join(d.root, "saved")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(original, []byte("new"), privateFileMode); err != nil {
				t.Fatal(err)
			}
			d.reopen(t, 3)
			switch mode {
			case "complete":
				requireStageConflict(t, d, replacementBlockReason(p))
				saved = moveConflictingStage(t, d)
				retry := d.begin(t, 0)
				if d.part == original {
					t.Fatal("reused replaced entry")
				}
				if err := retry.WriteRange(ctx, 0, []byte("old")); err != nil {
					t.Fatal(err)
				}
				if _, err := retry.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := d.session.FinalizeDirectory(ctx, d.file.ParentMaterialization().Admission()); err != nil {
					t.Fatal(err)
				}
				if _, err := d.session.FinalizeTree(ctx, transfer.DirectTreeOutcomeSuccess); err != nil {
					t.Fatal(err)
				}
			case "discard":
				if _, err := d.session.PauseTree(ctx); err != nil {
					t.Fatal(err)
				}
				err := d.session.op.Discard(ctx)
				requireReplacementDiscard(t, d, p, err)
			case "offline":
				if _, err := d.session.PauseTree(ctx); err != nil {
					t.Fatal(err)
				}
				if err := d.auth.Close(); err != nil {
					t.Fatal(err)
				}
				_, err := DiscardOperation(ctx, d.root, d.session.intent.OperationID())
				requireReplacementDiscard(t, d, p, err)
			}
			if b, err := os.ReadFile(saved); err != nil || string(b) != "new" {
				t.Fatalf("replacement lost: %q, %v", b, err)
			}
			if mode == "complete" {
				requireDiscarded(t, filepath.Join(filepath.Dir(original), journalFileName))
				requireScratchContents(t, d.final, "old")
			}
		})
	}
}

func TestRejectedPublishingIntentPreservesLastRange(t *testing.T) {
	ctx := t.Context()
	d := newPublicationIdentityDownload(t, 2, nil, diagnostics.Sink{})
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tx.WriteRange(ctx, 1, []byte("b")); err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("intent rejected")
	j := d.session.op.journal
	j.appendHook = func(kind string) error {
		if kind == "publishing" {
			return rejected
		}
		return nil
	}
	if _, err := tx.Commit(ctx); !errors.Is(err, rejected) {
		t.Fatalf("commit = %v", err)
	}
	j.appendHook = nil
	d.reopen(t, 2)
	if _, err := d.begin(t, 2).Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDiscardPreservesUnexplainedGrowth(t *testing.T) {
	ctx := t.Context()
	d := newPublicationIdentityDownload(t, 100, nil, diagnostics.Sink{})
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.session.PauseTree(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.part, []byte("additional"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := d.session.op.Discard(ctx); !errors.Is(err, errUnclaimedStage) || d.session.op.Retirement() != OperationCleanupPending {
		t.Fatalf("expected unresolved cleanup, got %v, %v", d.session.op.Retirement(), err)
	}
	if data, err := os.ReadFile(d.part); err != nil || string(data) != "additional" {
		t.Fatalf("unowned tail = %q, %v", data, err)
	}
}

func TestCompactionFailureKeepsOpenJournalWritable(t *testing.T) {
	auth, op, _ := openActiveSingleFileOp(t, t.TempDir(), 0xde)
	defer auth.Close()
	j := op.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	// Simulate an unavailable staging directory without losing the log handle.
	dir := j.opDir
	j.opDir = nil
	j.state.lineCount = journalCompactMinLines
	err := j.compactIfNeededLocked()
	j.opDir = dir
	if err != nil || j.file == nil || j.state.lineCount != journalCompactMinLines {
		t.Fatalf("failed compaction: lines=%d, err=%v", j.state.lineCount, err)
	}
	if err := j.appendLocked(journalRecord{Kind: "retired", Path: "noop.bin"}, true); err != nil {
		t.Fatal(err)
	}
	if j.shouldCompactLocked() {
		t.Fatal("next append did not retry compaction")
	}
}

func TestRollbackExcludesConcurrentStageMutation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rollback error
	}{
		{"repaired", nil},
		{"sealed", errors.New("truncate failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeErr := errors.New("append failed")
			j := &taskJournal{}
			started := make(chan struct{})
			result := make(chan error, 1)
			j.file = &faultyJournalFile{
				writeAtHook: func(journalFile, []byte, int64) (int, error) { return 0, writeErr },
				truncateHook: func(journalFile, int64) error {
					// Check the exact rollback boundary without relying on a race
					// between goroutines or sleeping through a filesystem retry.
					if j.mutations.TryRLock() {
						j.mutations.RUnlock()
						t.Error("journal truncation admitted a concurrent mutation")
					}
					go func() {
						close(started)
						result <- j.mutateStage(func() error { return nil })
					}()
					<-started
					return tc.rollback
				},
			}
			if err := j.recordGuard(stageGuard{Path: "file", PartName: "stage"}); !errors.Is(err, writeErr) {
				t.Fatalf("append = %v", err)
			}
			err := <-result
			if tc.rollback == nil && err != nil || tc.rollback != nil && !errors.Is(err, errJournalTailDirty) {
				t.Fatalf("concurrent mutation = %v", err)
			}
		})
	}
}
