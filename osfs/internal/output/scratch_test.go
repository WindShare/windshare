//go:build windows || linux || darwin

package output

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func requireScratchContents(t *testing.T, name, expected string) {
	t.Helper()
	got, err := os.ReadFile(name)
	if err != nil || string(got) != expected {
		t.Fatalf("%s = %q, %v, want %q", name, got, err, expected)
	}
}

func requireRetiredSelection(t *testing.T, root string, intent transfer.ReceiveIntent) {
	t.Helper()
	ctx := t.Context()
	inv, err := ListOperations(ctx, root)
	if err != nil || inv.Status() != RecoveryListReady || inv.UnknownEntries() || len(inv.Summaries()) != 0 {
		t.Fatalf("residual data affected inventory: %+v, %v", inv, err)
	}
	byID, err := receivecontract.SelectOperationID(intent.OperationID())
	if err != nil {
		t.Fatal(err)
	}
	previous := newBoundAuthority(t, root)
	defer previous.Close()
	if lookup, err := previous.SelectOperation(ctx, intent.SelectionSpec(), byID); err != nil || lookup.Kind() != LookupNotFound {
		t.Fatalf("retired operation reopened: %v, %v", lookup.Kind(), err)
	}
	auth := newBoundAuthority(t, root)
	defer auth.Close()
	lookup, err := auth.SelectOperation(ctx, intent.SelectionSpec(), receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupCreateReady {
		t.Fatalf("next download = %v, %v", lookup.Kind(), err)
	}
}

func TestScratchRetirementPreservesUnknownObjects(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"complete", "discard", "offline"} {
		t.Run(mode, func(t *testing.T) {
			ctx, root := t.Context(), t.TempDir()
			auth, op, s, intent, dir := openSettlementTestSession(t, root, 0x71, diagnostics.Sink{})
			defer auth.Close()
			f := testMaterializationFile(t, s, intent, 0x73, "first.bin", 1, dir)
			slot := filepath.Join(op.opDir.Path(), partFileName(f.Descriptor().FileID(), f.Target().Locator().Digest()))
			note := slot
			if mode == "complete" {
				if err := os.WriteFile(slot, []byte("foreign"), privateFileMode); err != nil {
					t.Fatal(err)
				}
			}
			start, err := s.BeginFile(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			tx, _, ok := start.Transaction()
			if !ok {
				t.Fatal("expected independent writer")
			}
			if err := tx.WriteRange(ctx, 0, []byte("x")); err != nil {
				t.Fatal(err)
			}
			if mode == "complete" {
				if result, err := tx.Commit(ctx); err != nil || result.Kind() != transfer.FilePublished {
					t.Fatal(result.Kind(), err)
				}
			} else {
				if _, err := tx.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(slot, filepath.Join(root, "moved")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(slot, privateDirMode); err != nil {
					t.Fatal(err)
				}
				note = filepath.Join(slot, "keep.txt")
				if err := os.WriteFile(note, []byte("foreign"), privateFileMode); err != nil {
					t.Fatal(err)
				}
				settled, err := tx.Retire(ctx)
				if _, reason, ok := settled.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
					t.Fatalf("stage block = %v, %v", reason, err)
				}
			}
			commitSmallSettlementFile(t, s, intent, dir, 0x76, "sibling.bin")
			result := filepath.Join(op.resultDir.Path(), "sibling.bin")
			op.journal.mu.Lock()
			err = op.journal.compactLocked()
			op.journal.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "complete" {
				if _, err := s.FinalizeDirectory(ctx, dir); err != nil {
					t.Fatal(err)
				}
				if r, err := s.FinalizeTree(ctx, transfer.TreeFinalization{Outcome: transfer.DirectTreeOutcomeSuccess}); err != nil || r.Kind() != transfer.DirectTreeSettlementSuccess {
					t.Fatal(r.Kind(), err)
				}
			} else {
				if _, err := s.PauseTree(ctx); err != nil {
					t.Fatal(err)
				}
				if mode == "discard" {
					if err := op.Discard(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := auth.Close(); err != nil {
						t.Fatal(err)
					}
					if r, err := DiscardOperation(ctx, root, intent.OperationID()); err != nil || r.State() != RecoveryOperationDiscarded {
						t.Fatal(r.State(), err)
					}
				}
			}
			if mode == "complete" {
				// Without a claim, the file at the exact stage name is
				// indistinguishable from an interrupted one-shot writer.
				if op.Retirement() != OperationCleanupReview {
					t.Fatalf("unverified stage retirement = %v", op.Retirement())
				}
				requireScratchContents(t, note, "foreign")
				checkCleanupReview(t, root, intent, 2, 1+uint64(len("small-payload")))
				saved := filepath.Join(root, "saved")
				if err := os.Rename(note, saved); err != nil {
					t.Fatal(err)
				}
				note = saved
				if r, err := DiscardOperation(ctx, root, intent.OperationID()); err != nil || r.State() != RecoveryOperationDiscarded {
					t.Fatal(r.State(), err)
				}
			} else if mode != "offline" && op.Retirement() != OperationRetired {
				t.Fatalf("retirement = %v", op.Retirement())
			}
			requireScratchContents(t, note, "foreign")
			requireScratchContents(t, result, "small-payload")
			requireRetiredSelection(t, root, intent)
		})
	}
}

func checkCleanupReview(t *testing.T, root string, intent transfer.ReceiveIntent, files, size uint64) {
	t.Helper()
	ctx := t.Context()
	for range 2 {
		inv, err := ListOperations(ctx, root)
		if err != nil || inv.UnknownEntries() || len(inv.Summaries()) != 1 {
			t.Fatalf("review inventory = %+v, %v", inv, err)
		}
		s := inv.Summaries()[0]
		delivery, finalized := s.FinalizedDelivery()
		if !finalized || !delivery.CountersExact || delivery.SourceOmittedEntries != 0 || s.PublishedFiles() != files || s.PublishedBytes() != size ||
			len(s.Items()) != 0 || s.OperationID() != intent.OperationID() || s.State() != RecoveryOperationCleanupPending ||
			s.NeedsAttentionReason() != AttentionUnclaimed || s.StagedBytes() != 0 || s.selection != nil {
			t.Fatalf("unexpected cleanup record: %+v", s)
		}
		auth := newBoundAuthority(t, root)
		lookup, err := auth.SelectOperation(ctx, intent.SelectionSpec(), receivecontract.AutomaticOperation())
		if err = errors.Join(err, auth.Close()); err != nil || lookup.Kind() != LookupCreateReady {
			t.Fatalf("completed task blocked a new download: %v, %v", lookup.Kind(), err)
		}
		r, err := DiscardOperation(ctx, root, intent.OperationID())
		if !errors.Is(err, errUnclaimedStage) || r.State() != RecoveryOperationCleanupPending || r.NeedsAttentionReason() != AttentionUnclaimed {
			t.Fatalf("retry lost unverified stage: %+v, %v", r, err)
		}
	}
}

func TestRetiringMissingSelectionDoesNotProveDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := interruptSmallWriter(t)
	if _, err := d.session.PauseTree(ctx); err != nil {
		t.Fatal(err)
	}
	// A missing selection also retires private scratch while preserving
	// public output, without a successful tree finalization.
	if err := d.session.op.Retire(ctx); !errors.Is(err, errUnclaimedStage) {
		t.Fatalf("retire = %v", err)
	}
	inv, err := ListOperations(ctx, d.root)
	if err != nil || len(inv.Summaries()) != 1 {
		t.Fatalf("review = %+v, %v", inv, err)
	}
	s := inv.Summaries()[0]
	if _, done := s.FinalizedDelivery(); done || s.NeedsAttentionReason() != AttentionUnclaimed || s.selection != nil {
		t.Fatalf("released selection reported as delivered: %+v", s)
	}
}

func replacementBlockReason(p partialEntry) transfer.ItemBlockReason {
	if p.StageIdentity.Valid() {
		return transfer.ItemBlockOwnedObjectUnknown
	}
	return transfer.ItemBlockCheckpointInvalid
}

func requireReplacementDiscard(t *testing.T, d *stagedDownload, p partialEntry, err error) {
	t.Helper()
	journal := filepath.Join(filepath.Dir(d.part), journalFileName)
	if p.StageIdentity.Valid() {
		if err != nil {
			t.Fatal(err)
		}
		requireDiscarded(t, journal)
	} else {
		if !errors.Is(err, errUnclaimedStage) {
			t.Fatalf("unconfirmed replacement discard = %v", err)
		}
		requirePresent(t, journal)
	}
}

func TestReplacedCheckpointSurvivesRestartAndCleanup(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"resume", "discard", "same bytes"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			d := newStagedDownload(t, 2)
			foreign := "y"
			if mode == "same bytes" {
				foreign = "x"
			}
			p := d.replacePausedStage(t, "x", foreign)
			if mode == "same bytes" && p.StageIdentity == "" {
				t.Skip("volume has no persistent identity")
			}
			slot := d.part
			if mode != "discard" {
				requireStageConflict(t, d, replacementBlockReason(p))
				assertSavedRecoveryItem(t, d, RecoveryItemBlocked, 0)
				d.reopen(t, 2)
				requireStageConflict(t, d, replacementBlockReason(p))
				slot = moveConflictingStage(t, d)
				fresh := d.begin(t, 0)
				if err := fresh.WriteRange(ctx, 0, []byte("ab")); err != nil {
					t.Fatal(err)
				}
				if r, err := fresh.Commit(ctx); err != nil || r.Kind() != transfer.FilePublished {
					t.Fatal(r.Kind(), err)
				}
				requireScratchContents(t, d.final, "ab")
			}
			if _, err := d.session.PauseTree(ctx); err != nil {
				t.Fatal(err)
			}
			err := d.session.op.Discard(ctx)
			if mode == "discard" {
				requireReplacementDiscard(t, d, p, err)
			} else if err != nil {
				t.Fatal(err)
			}
			requireScratchContents(t, slot, foreign)
		})
	}
}

func TestCompactionRejectsJournalReplacement(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"unknown", "copied journal"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			auth, op, _ := openActiveSingleFileOp(t, root, 0x47)
			defer auth.Close()
			path := filepath.Join(op.opDir.Path(), journalFileName)
			moved := filepath.Join(root, "moved")
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			replacement := []byte("foreign")
			if kind == "copied journal" {
				var err error
				replacement, err = os.ReadFile(moved)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, replacement, privateFileMode); err != nil {
				t.Fatal(err)
			}
			op.journal.mu.Lock()
			err := op.journal.compactLocked()
			op.journal.mu.Unlock()
			if !errors.Is(err, containerfs.ErrStageDisplaced) {
				t.Fatalf("rename over replacement: %v", err)
			}
			if err := op.journal.writable(); err == nil {
				t.Fatal("displaced journal still accepts appends")
			}
			requireScratchContents(t, path, string(replacement))
		})
	}
}

func TestDiscardRetainsUnknownControlFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	auth, op, intent := openActiveSingleFileOp(t, root, 0x63)
	dir := op.opDir.Path()
	compact := filepath.Join(dir, "state.log.compact")
	if err := os.WriteFile(compact, []byte("foreign"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	op.journal.mu.Lock()
	err := op.journal.compactLocked()
	op.journal.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.Close(); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, taskLockFileName)
	if err := os.WriteFile(lock, bytes.Repeat([]byte("x"), receivecontract.StableIdentityBytes), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscardOperation(t.Context(), root, intent.OperationID()); err != nil {
		t.Fatal(err)
	}
	if s, err := DiscardOperation(t.Context(), root, intent.OperationID()); err != nil || s.State() != RecoveryOperationAlreadyAbsent {
		t.Fatalf("retirement receipt with preserved foreign entries = %+v, %v", s, err)
	}
	requireScratchContents(t, compact, "foreign")
	requireRetiredSelection(t, root, intent)
	requireScratchContents(t, lock, string(bytes.Repeat([]byte("x"), receivecontract.StableIdentityBytes)))

	_, sibling, _ := createPausedSingleFileOp(t, root, 0x64)
	inv, err := ListOperations(t.Context(), root)
	if err != nil || inv.UnknownEntries() || len(inv.Summaries()) != 1 || inv.Summaries()[0].OperationID() != sibling.OperationID() {
		t.Fatalf("retired entries obscured sibling: %+v, %v", inv, err)
	}
	if _, err := DiscardOperation(t.Context(), root, sibling.OperationID()); err != nil {
		t.Fatal(err)
	}
	requireScratchContents(t, compact, "foreign")
}
