//go:build windows || linux || darwin

package output

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/transfer"
)

func discardScratchAndCheck(t *testing.T, d *stagedDownload, paths ...string) {
	t.Helper()
	ctx := t.Context()
	result, err := DiscardOperation(ctx, d.root, d.session.intent.OperationID())
	if err != nil || result.State() != RecoveryOperationDiscarded {
		t.Fatalf("discard = %v, %v", result.State(), err)
	}
	for _, path := range paths {
		requireDiscarded(t, path)
	}
	requireDiscarded(t, filepath.Dir(d.part))
	inv, err := ListOperations(ctx, d.root)
	if err != nil || inv.UnknownEntries() || len(inv.Summaries()) != 0 {
		t.Fatalf("inventory after discard = %+v, %v", inv, err)
	}
}

func TestDiscardPrivateWriterAcrossInterruptions(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"volatile pause", "volatile crash", "crash", "resumed crash", "failed next checkpoint", "before first checkpoint", "torn close", "pause after crash"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			const size = 2 * SmallFileThreshold
			d := newStagedDownload(t, size)
			if mode == "volatile pause" || mode == "volatile crash" {
				d.auth.identifyFile = volatileFileIdentity
			}
			tx := d.begin(t, 0)
			if err := tx.WriteRange(ctx, 0, []byte("data")); err != nil {
				t.Fatal(err)
			}
			if mode != "before first checkpoint" {
				if _, err := tx.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "resumed crash" {
				d.reopen(t, size)
				tx = d.begin(t, 4)
			}
			if mode != "volatile pause" && mode != "torn close" {
				if err := tx.WriteRange(ctx, 4, []byte("tail")); err != nil {
					t.Fatal(err)
				}
				if mode == "failed next checkpoint" {
					j := d.session.op.journal
					noSpace := simulatedNoSpaceError()
					j.appendHook = func(kind string) error {
						if kind == "partial" {
							return noSpace
						}
						return nil
					}
					if _, err := tx.Pause(ctx); !errors.Is(err, noSpace) {
						t.Fatalf("pause = %v", err)
					}
					j.appendHook = nil
				} else {
					// Drop the writer without letting PauseTree flush newer ranges.
					if err := tx.(*fileTransaction).stage.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "pause after crash" {
				d.reopen(t, size)
				d.begin(t, 4)
			}
			d.pauseAndClose(t)
			if mode == "torn close" {
				journal := filepath.Join(filepath.Dir(d.part), journalFileName)
				info, err := os.Stat(journal)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(journal, info.Size()-1); err != nil {
					t.Fatal(err)
				}
			}
			inv, err := ListOperations(ctx, d.root)
			if err != nil || len(inv.Summaries()) != 1 {
				t.Fatalf("inventory = %+v, %v", inv, err)
			}
			want := uint64(4)
			if mode == "before first checkpoint" {
				want = 0
			}
			if got := inv.Summaries()[0].StagedBytes(); got != want {
				t.Fatalf("reusable = %d, want %d", got, want)
			}
			discardScratchAndCheck(t, d, d.part)
		})
	}
}

func TestDiscardShortWriteAfterAcceptedRange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		checkpoint bool
		offset     int64
		external   bool
	}{
		{name: "first checkpoint on pause", offset: 4},
		{name: "seal existing checkpoint", checkpoint: true, offset: 64},
		{name: "unexplained growth before pause", offset: 4, external: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := newStagedDownload(t, 2*SmallFileThreshold)
			tx := d.begin(t, 0)
			if err := tx.WriteRange(ctx, 0, []byte("data")); err != nil {
				t.Fatal(err)
			}
			if tc.checkpoint {
				if _, err := tx.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
			}
			// Only the writer sees the prefix that reached disk before an
			// error. The transaction cannot accept the incomplete range.
			stage := &tx.(*fileTransaction).stage
			if err := stage.WriteAt([]byte("ab"), tc.offset); err != nil {
				t.Fatal(err)
			}
			if tc.external {
				if _, err := stage.File().WriteAt([]byte("extra"), tc.offset+2); err != nil {
					t.Fatal(err)
				}
			}
			d.pauseAndClose(t)
			inv, err := ListOperations(ctx, d.root)
			if err != nil || len(inv.Summaries()) != 1 || inv.Summaries()[0].StagedBytes() != 4 {
				t.Fatalf("want only the accepted range after restart, got %+v, %v", inv, err)
			}
			if tc.external {
				requireUnresolvedDiscard(t, d)
				requireScratchContents(t, d.part, "dataabextra")
				return
			}
			discardScratchAndCheck(t, d, d.part)
		})
	}
}

func TestDiscardSupersededStageAfterCompaction(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"partial", "publishing"} {
		t.Run(kind, func(t *testing.T) {
			d := prepareRecoveryCheckpoint(t, kind)
			old := d.part
			d.file = testMaterializationFile(t, d.session, d.session.intent, retrySeed+3, retryLeaf, recoveryFileSize, d.file.ParentMaterialization().Admission())
			tx := d.begin(t, 0)
			if old == d.part {
				t.Fatal("same stage after file ID change")
			}
			if err := tx.WriteRange(t.Context(), 0, []byte("b")); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Pause(t.Context()); err != nil {
				t.Fatal(err)
			}
			j := d.session.op.journal
			j.mu.Lock()
			err := j.compactLocked()
			j.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			d.pauseAndClose(t)
			requirePresent(t, old)
			inv, err := ListOperations(t.Context(), d.root)
			if err != nil || len(inv.Summaries()) != 1 || inv.Summaries()[0].StagedBytes() != 1 {
				t.Fatalf("obsolete progress reported: %+v, %v", inv, err)
			}
			discardScratchAndCheck(t, d, old, d.part)
		})
	}
}

func TestReadmissionDoesNotAuthorizeExternalGrowth(t *testing.T) {
	t.Parallel()
	d := newStagedDownload(t, 16)
	tx := d.begin(t, 0)
	if err := tx.WriteRange(t.Context(), 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Pause(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.part, []byte("additional"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, 16)
	d.begin(t, 1)
	d.pauseAndClose(t)
	requireUnresolvedDiscard(t, d)
	requireScratchContents(t, d.part, "additional")
}

func TestGuardedRestorePreservesCleanupEvidence(t *testing.T) {
	t.Parallel()
	const prefix, tail = "data", "more"
	const saved = uint64(len(prefix))
	const size = 2 * uint64(len(prefix+tail))
	for _, tc := range []struct {
		name              string
		interruptedWriter bool
		interruptRestore  bool
	}{
		{name: "external growth then pause"},
		{name: "external growth then interruption", interruptRestore: true},
		{name: "uncheckpointed writer growth", interruptedWriter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := newStagedDownload(t, size)
			tx := d.begin(t, 0)
			if err := tx.WriteRange(ctx, 0, []byte(prefix)); err != nil {
				t.Fatal(err)
			}
			if tc.interruptedWriter {
				if _, err := tx.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
				if err := tx.WriteRange(ctx, saved, []byte(tail)); err != nil {
					t.Fatal(err)
				}
				if err := tx.(*fileTransaction).stage.Close(); err != nil {
					t.Fatal(err)
				}
			}
			d.pauseAndClose(t)

			// Both histories restore the same bytes and the same verified prefix.
			// Only the interrupted writer can account for the extra tail.
			if err := os.WriteFile(d.part, []byte("oops"+tail), privateFileMode); err != nil {
				t.Fatal(err)
			}
			d.reopen(t, size)
			requireStageConflict(t, d, transfer.ItemBlockCheckpointInvalid)
			if err := os.WriteFile(d.part, []byte(prefix+tail), privateFileMode); err != nil {
				t.Fatal(err)
			}
			d.reopen(t, size)
			restored := d.begin(t, saved)
			if tc.interruptRestore {
				if err := restored.(*fileTransaction).stage.Close(); err != nil {
					t.Fatal(err)
				}
			}
			d.pauseAndClose(t)
			if tc.interruptedWriter {
				discardScratchAndCheck(t, d, d.part)
				return
			}
			requireUnresolvedDiscard(t, d)
			requireScratchContents(t, d.part, prefix+tail)
		})
	}
}

func requireUnresolvedDiscard(t *testing.T, d *stagedDownload) {
	t.Helper()
	r, err := DiscardOperation(t.Context(), d.root, d.session.intent.OperationID())
	if !errors.Is(err, errUnclaimedStage) || r.State() != RecoveryOperationCleanupPending || r.NeedsAttentionReason() != AttentionUnclaimed {
		t.Fatalf("discard = %v, %v", r.State(), err)
	}
	requirePresent(t, filepath.Join(filepath.Dir(d.part), journalFileName))
}

func interruptSmallWriter(t *testing.T) *stagedDownload {
	t.Helper()
	ctx := t.Context()
	d := newStagedDownload(t, 4)
	tx := d.begin(t, 0)
	j := d.session.op.journal
	before := j.offset
	if err := tx.WriteRange(ctx, 0, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if j.offset != before {
		t.Fatal("small write added an intermediate journal record")
	}
	if err := tx.(*fileTransaction).stage.Close(); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestUnclaimedSmallWriterLeavesDiscardRetryable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := interruptSmallWriter(t)
	d.pauseAndClose(t)
	requireUnresolvedDiscard(t, d)
	requireScratchContents(t, d.part, "abc")
	inv, err := ListOperations(ctx, d.root)
	if err != nil || inv.UnknownEntries() || len(inv.Summaries()) != 1 || inv.Summaries()[0].NeedsAttentionReason() != AttentionUnclaimed {
		t.Fatalf("inventory=%+v, %v", inv, err)
	}
	if _, finalized := inv.Summaries()[0].FinalizedDelivery(); finalized {
		t.Fatal("discarding an interrupted writer claimed a finished download")
	}
	if err := os.Remove(d.part); err != nil {
		t.Fatal(err)
	}
	discardScratchAndCheck(t, d, d.part)
}

func TestInitialClaimUsesAbsoluteOffsetsAndProtectsChangedSamples(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"unchanged", "changed"} {
		t.Run(mode, func(t *testing.T) {
			d := newStagedDownload(t, SmallFileThreshold)
			d.auth.identifyFile = volatileFileIdentity
			tx := d.begin(t, 0)
			const offset = 8192
			if err := tx.WriteRange(t.Context(), offset, []byte("data")); err != nil {
				t.Fatal(err)
			}
			if err := tx.(*fileTransaction).stage.Close(); err != nil {
				t.Fatal(err)
			}
			d.pauseAndClose(t)
			if mode == "unchanged" {
				discardScratchAndCheck(t, d, d.part)
				return
			}
			f, err := os.OpenFile(d.part, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteAt([]byte("edit"), offset)
			if err = errors.Join(err, f.Close()); err != nil {
				t.Fatal(err)
			}
			requireUnresolvedDiscard(t, d)
			requirePresent(t, d.part)
		})
	}
}

func TestBlockedUncheckpointedRemovalSurvivesClose(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{"", "abc"} {
		t.Run("bytes-"+payload, func(t *testing.T) {
			ctx := t.Context()
			d := newStagedDownload(t, 4)
			d.auth.identifyFile = volatileFileIdentity
			tx := d.begin(t, 0)
			if err := tx.WriteRange(ctx, 0, []byte(payload)); err != nil {
				t.Fatal(err)
			}
			j := d.session.op.journal
			j.appendHook = func(kind string) error {
				if kind == "partial" {
					return fs.ErrPermission
				}
				return nil
			}
			release := blockPartUnlinkForTest(t, filepath.Dir(d.part), filepath.Base(d.part))
			_, err := tx.Pause(ctx)
			if payload != "" && !errors.Is(err, fs.ErrPermission) || payload == "" && err != nil {
				t.Fatalf("pause = %v", err)
			}
			j.appendHook = nil
			release()
			d.pauseAndClose(t)
			requireScratchContents(t, d.part, payload)
			discardScratchAndCheck(t, d, d.part)
		})
	}
}
