//go:build windows || linux || darwin

package output

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
)

func closeScratchForDiscard(t *testing.T, d *displacedDownload) {
	t.Helper()
	if _, err := d.session.PauseTree(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.auth.Close(); err != nil {
		t.Fatal(err)
	}
}

func discardScratchAndCheck(t *testing.T, d *displacedDownload, paths ...string) {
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
	for _, mode := range []string{"volatile pause", "volatile crash", "crash", "resumed crash", "failed next checkpoint", "before first checkpoint", "torn close", "pause after crash"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			const size = 2 * SmallFileThreshold
			identify := volatileFileIdentity
			if mode != "volatile pause" && mode != "volatile crash" {
				identify = nil
			}
			d := newPublicationIdentityDownload(t, size, identify, diagnostics.Sink{})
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
			closeScratchForDiscard(t, d)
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

func TestDiscardSupersededStageAfterCompaction(t *testing.T) {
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
			closeScratchForDiscard(t, d)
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
	d := newPublicationIdentityDownload(t, 16, nil, diagnostics.Sink{})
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
	closeScratchForDiscard(t, d)
	requireUnresolvedDiscard(t, d)
	requireScratchContents(t, d.part, "additional")
}

func requireUnresolvedDiscard(t *testing.T, d *displacedDownload) {
	t.Helper()
	r, err := DiscardOperation(t.Context(), d.root, d.session.intent.OperationID())
	if !errors.Is(err, errUnclaimedStage) || r.State() != RecoveryOperationCleanupPending || r.NeedsAttentionReason() != AttentionUnclaimed {
		t.Fatalf("discard = %v, %v", r.State(), err)
	}
	requirePresent(t, filepath.Join(filepath.Dir(d.part), journalFileName))
}

func interruptSmallWriter(t *testing.T) *displacedDownload {
	t.Helper()
	ctx := t.Context()
	d := newPublicationIdentityDownload(t, 4, nil, diagnostics.Sink{})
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
	ctx := t.Context()
	d := interruptSmallWriter(t)
	closeScratchForDiscard(t, d)
	requireUnresolvedDiscard(t, d)
	requireScratchContents(t, d.part, "abc")
	inv, err := ListOperations(ctx, d.root)
	if err != nil || inv.UnknownEntries() || len(inv.Summaries()) != 1 || inv.Summaries()[0].NeedsAttentionReason() != AttentionUnclaimed {
		t.Fatalf("inventory=%+v, %v", inv, err)
	}
	if err := os.Remove(d.part); err != nil {
		t.Fatal(err)
	}
	discardScratchAndCheck(t, d, d.part)
}

func TestInitialClaimUsesAbsoluteOffsetsAndProtectsChangedSamples(t *testing.T) {
	for _, mode := range []string{"unchanged", "changed"} {
		t.Run(mode, func(t *testing.T) {
			d := newPublicationIdentityDownload(t, SmallFileThreshold, volatileFileIdentity, diagnostics.Sink{})
			tx := d.begin(t, 0)
			const offset = 8192
			if err := tx.WriteRange(t.Context(), offset, []byte("data")); err != nil {
				t.Fatal(err)
			}
			if err := tx.(*fileTransaction).stage.Close(); err != nil {
				t.Fatal(err)
			}
			closeScratchForDiscard(t, d)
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
	for _, payload := range []string{"", "abc"} {
		t.Run("bytes-"+payload, func(t *testing.T) {
			ctx := t.Context()
			d := newPublicationIdentityDownload(t, 4, volatileFileIdentity, diagnostics.Sink{})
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
			closeScratchForDiscard(t, d)
			requireScratchContents(t, d.part, payload)
			discardScratchAndCheck(t, d, d.part)
		})
	}
}
