//go:build windows || linux || darwin

package output

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

const recoveryFileSize = 2

func prepareRecoveryCheckpoint(t *testing.T, kind string) *stagedDownload {
	t.Helper()
	ctx := t.Context()
	d := newStagedDownload(t, recoveryFileSize)
	tx := d.begin(t, 0).(*fileTransaction)
	if err := tx.WriteRange(ctx, 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	if kind == "publishing" {
		if err := tx.WriteRange(ctx, 1, []byte("b")); err != nil {
			t.Fatal(err)
		}
		// Fail after the intent is durable, without depending on a platform rename race.
		tx.physLeaf = ""
		if _, err := tx.Commit(ctx); err == nil {
			t.Fatal("expected publication failure")
		}
	}
	d.reopen(t, recoveryFileSize)
	if tx.state != transactionSettled || len(tx.session.activeFiles) != 0 || tx.parentState.activeFiles != 0 {
		t.Fatal("PauseTree left the old transaction active")
	}
	return d
}

func changedRecoverySource(t *testing.T, d *stagedDownload) transfer.MaterializationFile {
	t.Helper()
	return testMaterializationFileWithIDs(t, d.session, d.session.intent, d.file.Descriptor().FileID(),
		testID16[content.FileRevision](retrySeed+4), retryLeaf, recoveryFileSize+1, d.file.ParentMaterialization().Admission())
}

func blockChangedSource(t *testing.T, d *stagedDownload) {
	t.Helper()
	start, err := d.session.BeginFile(t.Context(), changedRecoverySource(t, d))
	settlement, _ := start.ImmediateSettlement()
	if _, reason, ok := settlement.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockRevisionConflict {
		t.Fatalf("changed source = %v, %v, %v", settlement.Kind(), reason, err)
	}
}

func assertSavedRecoveryItem(t *testing.T, d *stagedDownload, want RecoveryItemState, bytes uint64) RecoverySummary {
	t.Helper()
	d.pauseAndClose(t)
	inv, err := ListOperations(t.Context(), d.root)
	if err != nil || len(inv.Summaries()) != 1 {
		t.Fatalf("inventory = %+v, %v", inv, err)
	}
	summary := inv.Summaries()[0]
	items := summary.Items()
	if len(items) != 1 || items[0].State() != want || summary.StagedBytes() != bytes {
		t.Fatalf("saved items = %+v, bytes = %d, want state %v and %d bytes", items, summary.StagedBytes(), want, bytes)
	}
	return summary
}

func TestRecoverySeparatesUnverifiedProgressPerFile(t *testing.T) {
	state := newJournalState()
	state.guards["pending"] = stageGuard{Path: "pending", PartName: "old"}
	state.partials["pending"] = partialEntry{
		PartName: "old", ExactSize: 10, Ranges: []content.Range{{Offset: 1, End: 4}},
	}
	state.publishing["collision"] = publishingEntry{ExactSize: 5, BlockedReason: transfer.ItemBlockPublicationAmbiguous}
	state.publishing["ready"] = publishingEntry{ExactSize: 7}
	state.delivered["done"] = deliveredEntry{Path: "done", ExactSize: 11}

	var summary RecoverySummary
	if !summary.projectJournal(state, reviewLocations{}) || summary.StagedBytes() != 7 || summary.UnverifiedBytes() != 8 ||
		summary.PartialFiles() != 3 || summary.PartialTotalBytes() != 22 || summary.PublishedBytes() != 11 {
		t.Fatalf("mixed progress = %+v", summary)
	}
}

func TestResumeHistoryMatchesJournalInventory(t *testing.T) {
	state := newJournalState()
	state.partials["partial"] = partialEntry{Ranges: []content.Range{{Offset: 1, End: 4}, {Offset: 7, End: 9}}}
	state.publishing["publishing"] = publishingEntry{ExactSize: 7}
	state.delivered["done"] = deliveredEntry{ExactSize: 11}
	state.delivered["empty"] = deliveredEntry{}
	state.guards["guarded"] = stageGuard{PartName: "old"}
	state.publishing["guarded"] = publishingEntry{PartName: "old", ExactSize: 13}
	state.partials["conflict"] = partialEntry{BlockedReason: transfer.ItemBlockRevisionConflict,
		Ranges: []content.Range{{End: 17}}}
	state.publishing["ambiguous"] = publishingEntry{ExactSize: 19, BlockedReason: transfer.ItemBlockPublicationAmbiguous}
	session := &Session{op: &Operation{journal: &taskJournal{state: state}}}
	var summary RecoverySummary
	summary.projectJournal(state, reviewLocations{})
	want := transfer.SavedProgress{PublishedFiles: 2, PublishedBytes: 11, StagedBytes: 12}
	if got := session.SavedProgress(); got != want || got.PublishedFiles != summary.PublishedFiles() ||
		got.PublishedBytes != summary.PublishedBytes() || got.StagedBytes != summary.StagedBytes() {
		t.Fatalf("resume = %+v, inventory = %+v", got, summary)
	}
	for path, expected := range map[string]transfer.SavedProgress{
		"partial": {StagedBytes: 5}, "publishing": {StagedBytes: 7},
		"done": {PublishedFiles: 1, PublishedBytes: 11}, "empty": {PublishedFiles: 1},
		"guarded": {}, "conflict": {}, "ambiguous": {}, "fresh": {},
	} {
		relative, err := transfer.NewMaterializationRootRelativePath(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := session.SavedFileProgress(relative); got != expected {
			t.Fatalf("%s: got %+v, want %+v", path, got, expected)
		}
	}
}

func TestNonRegularStageWithdrawsProgressAndProtectsReplacement(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"partial", "publishing"} {
		t.Run(kind, func(t *testing.T) {
			d := prepareRecoveryCheckpoint(t, kind)
			saved := d.session.SavedProgress().StagedBytes
			if err := os.Rename(d.part, filepath.Join(d.root, "original")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(d.part, privateDirMode); err != nil {
				t.Fatal(err)
			}
			foreign := filepath.Join(d.part, "foreign")
			if err := os.WriteFile(foreign, []byte("keep"), privateFileMode); err != nil {
				t.Fatal(err)
			}

			requireStageConflict(t, d, transfer.ItemBlockOwnedObjectUnknown)
			if saved == 0 || d.session.SavedProgress().StagedBytes != 0 {
				t.Fatalf("saved %d bytes before replacement, now %+v", saved, d.session.SavedProgress())
			}
			summary := assertSavedRecoveryItem(t, d, RecoveryItemBlocked, 0)
			item := summary.Items()[0]
			target := item.ReviewTarget()
			if summary.UnverifiedBytes() != saved || item.BlockReason() != RecoveryItemBlockOwnedObjectUnknown ||
				item.RestartID() != "" || target.Kind != receivecontract.ReviewDirectory ||
				filepath.Join(d.root, filepath.FromSlash(target.Path)) != filepath.Dir(d.part) {
				t.Fatalf("unexpected conflict: %+v, unverified bytes: %d", item, summary.UnverifiedBytes())
			}
			if _, err := DiscardOperation(t.Context(), d.root, d.session.intent.OperationID()); err != nil {
				t.Fatal(err)
			}
			requireScratchContents(t, foreign, "keep")
		})
	}
}

func TestResumeRejectsLinkEvenWhenItPointsToOriginalStage(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	original := filepath.Join(d.root, "original")
	if err := os.Rename(d.part, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(original, d.part); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	requireStageConflict(t, d, transfer.ItemBlockOwnedObjectUnknown)
	if err := os.Remove(d.part); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(original, d.part); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, recoveryFileSize)
	proof := d.session.op.journal.evidenceFor(d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String(), filepath.Base(d.part))
	if proof.identity.Valid() {
		d.begin(t, 1)
	} else {
		requireStageConflict(t, d, transfer.ItemBlockOwnedObjectUnknown)
	}
}

func TestDisplacementSupersedesSampleMismatch(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	if err := os.WriteFile(d.part, []byte("b"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	requireStageConflict(t, d, transfer.ItemBlockCheckpointInvalid)
	saved := moveConflictingStage(t, d)
	if err := os.Mkdir(d.part, privateDirMode); err != nil {
		t.Fatal(err)
	}
	requireStageConflict(t, d, transfer.ItemBlockOwnedObjectUnknown)

	// Once the slot was displaced, matching samples alone cannot restore ownership.
	if err := os.Remove(d.part); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saved, []byte("a"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, d.part); err != nil {
		t.Fatal(err)
	}
	d.reopenWithIdentity(t, recoveryFileSize, volatileFileIdentity, diagnostics.Sink{})
	requireStageConflict(t, d, transfer.ItemBlockOwnedObjectUnknown)
}

func TestMissingStageDoesNotOfferOldProgress(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"partial", "publishing"} {
		t.Run(kind, func(t *testing.T) {
			d := prepareRecoveryCheckpoint(t, kind)
			if err := os.Remove(d.part); err != nil {
				t.Fatal(err)
			}
			if _, err := d.begin(t, 0).Pause(t.Context()); err != nil {
				t.Fatal(err)
			}
			summary := assertSavedRecoveryItem(t, d, RecoveryItemIncomplete, 0)
			if summary.UnverifiedBytes() == 0 || summary.PartialTotalBytes() != recoveryFileSize {
				t.Fatalf("missing retry evidence: %+v", summary)
			}
			d.reopen(t, recoveryFileSize)
			d.begin(t, 0)
		})
	}
}

func TestMissingPublishingStageRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		lookup    bool
		collision bool
	}{
		{name: "collision at admission", collision: true},
		{name: "collision during lookup", lookup: true, collision: true},
		{name: "both names absent during lookup", lookup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := prepareRecoveryCheckpoint(t, "publishing")
			if err := os.Remove(d.part); err != nil {
				t.Fatal(err)
			}
			want := RecoveryItemIncomplete
			if tc.collision {
				want = RecoveryItemBlocked
				if err := os.WriteFile(d.final, []byte("foreign"), privateFileMode); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lookup {
				_, found, err := d.session.LookupDelivery(ctx, d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String())
				if err != nil || found {
					t.Fatalf("unexpected receipt: found=%t err=%v", found, err)
				}
			} else {
				start, err := d.session.BeginFile(ctx, d.file)
				settlement, ok := start.ImmediateSettlement()
				if err != nil || !ok || settlement.Kind() != transfer.FileCollision {
					t.Fatalf("expected collision, got %v, %v", settlement.Kind(), err)
				}
			}
			summary := assertSavedRecoveryItem(t, d, want, 0)
			if summary.State() != RecoveryOperationIncomplete || summary.UnverifiedBytes() != recoveryFileSize ||
				summary.PartialTotalBytes() != recoveryFileSize || summary.PartialFiles() != 1 {
				t.Fatalf("pending publication: %+v", summary)
			}
			if tc.collision {
				item := summary.Items()[0]
				target := item.ReviewTarget()
				if item.BlockReason() != RecoveryItemBlockPublicationUnknown || item.RestartID() != "" ||
					target.Kind != receivecontract.ReviewDestinationFile || filepath.Join(d.root, filepath.FromSlash(target.Path)) != d.final {
					t.Fatalf("unexpected publication conflict: %+v", item)
				}
				requireScratchContents(t, d.final, "foreign")
				if err := os.Remove(d.final); err != nil {
					t.Fatal(err)
				}
				current, err := (Recovery{RootPath: d.root}).Lookup(ctx, summary.OperationID())
				if err != nil || len(current.Items()) != 1 {
					t.Fatalf("lookup after move: %+v, %v", current, err)
				}
				target = current.Items()[0].ReviewTarget()
				if target.Kind != receivecontract.ReviewDirectory || filepath.Join(d.root, filepath.FromSlash(target.Path)) != filepath.Dir(d.final) {
					t.Fatalf("missing destination should reveal its parent: %+v", target)
				}
			}
			d.reopen(t, recoveryFileSize)
			d.begin(t, 0)
		})
	}
}
func TestRecoveryJournalRetriesRejectedRevisionUpdates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind  string
		bytes uint64
	}{{"partial", 1}, {"publishing", 2}} {
		t.Run(tc.kind, func(t *testing.T) {
			d := prepareRecoveryCheckpoint(t, tc.kind)
			failOnce := func(kind string) error {
				if kind != tc.kind {
					t.Fatalf("record = %s, want %s", kind, tc.kind)
				}
				d.session.op.journal.appendHook = nil
				return fs.ErrPermission
			}
			d.session.op.journal.appendHook = failOnce
			blockChangedSource(t, d)
			if got := assertSavedRecoveryItem(t, d, RecoveryItemBlocked, 0).UnverifiedBytes(); got != tc.bytes {
				t.Fatalf("unverified revision bytes = %d, want %d", got, tc.bytes)
			}

			d.reopen(t, recoveryFileSize)
			d.session.op.journal.appendHook = failOnce
			d.begin(t, tc.bytes)
			assertSavedRecoveryItem(t, d, RecoveryItemResumable, tc.bytes)
		})
	}
}

func TestRecoveryJournalKeepsVerifiedProgressOnAnnotationFailure(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.auth.diagnostics = stream.Sink()
	attempts := 0
	d.session.op.journal.appendHook = func(string) error { attempts++; return fs.ErrPermission }
	blockChangedSource(t, d)
	if attempts != 2 {
		t.Fatalf("append attempts = %d", attempts)
	}
	stream.Close()
	sawFailure := false
	for rec := range stream.Records() {
		p := rec.Payload()
		if p.Get("runtime_decision").Text() == "retained" && p.Get("checkpoint_decision").Text() == "partial_revision_conflict" &&
			p.Get("failed").Bool() && p.Get("native_error_class").Text() == NativeErrorAccessDenied.String() &&
			rec.Correlation().Get("file_id").Text() == diagnostics.Identity(d.file.Descriptor().FileID().Bytes()).Text() {
			sawFailure = true
		}
	}
	if !sawFailure {
		t.Fatal("missing correlated recovery failure trace")
	}

	d.reopen(t, recoveryFileSize)
	blockChangedSource(t, d)
	d.reopen(t, recoveryFileSize)
	d.session.op.journal.appendHook = func(string) error { return fs.ErrPermission }
	tx := d.begin(t, 1)
	d.session.op.journal.appendHook = nil
	if err := tx.WriteRange(t.Context(), 1, []byte("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Pause(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertSavedRecoveryItem(t, d, RecoveryItemResumable, recoveryFileSize)
}

func TestRecoveryJournalFlushesAppliedUpdateWithoutAppendingTwice(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	j := d.session.op.journal
	writes, syncs := 0, 0
	j.file = &faultyJournalFile{
		base:        j.file,
		writeAtHook: func(base journalFile, b []byte, off int64) (int, error) { writes++; return base.WriteAt(b, off) },
		syncHook: func(base journalFile) error {
			syncs++
			if syncs == 1 {
				return fs.ErrPermission
			}
			return base.Sync()
		},
	}
	blockChangedSource(t, d)
	if got := assertSavedRecoveryItem(t, d, RecoveryItemBlocked, 0).UnverifiedBytes(); got != 1 {
		t.Fatalf("unverified revision bytes = %d, want %d", got, 1)
	}
	if writes != 1 || syncs != 2 {
		t.Fatalf("writes = %d, syncs = %d", writes, syncs)
	}
}

func TestRecoveryJournalUnavailableStopsAdmission(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "publishing")
	blockChangedSource(t, d)
	d.reopen(t, recoveryFileSize)
	j := d.session.op.journal
	attempts := 0
	j.appendHook = func(string) error { attempts++; return fs.ErrClosed }
	_, err := d.session.BeginFile(t.Context(), d.file)
	assertOutputStateIODiagnostic(t, err, FailureDurability, fs.ErrClosed)
	if attempts != 1 || len(d.session.activeFiles) != 0 {
		t.Fatalf("attempts=%d, active files=%d", attempts, len(d.session.activeFiles))
	}
	d.reopen(t, recoveryFileSize)
	d.begin(t, recoveryFileSize)
}

func TestRecoveryJournalFailedRollbackPausesImmediately(t *testing.T) {
	t.Parallel()
	d := prepareRecoveryCheckpoint(t, "partial")
	j := d.session.op.journal
	broken := &faultyJournalFile{
		base:         j.file,
		writeAtHook:  func(base journalFile, b []byte, off int64) (int, error) { return base.WriteAt(b[:len(b)/2], off) },
		truncateHook: func(journalFile, int64) error { return fs.ErrPermission },
	}
	j.file = broken
	_, err := d.session.BeginFile(t.Context(), changedRecoverySource(t, d))
	assertOutputStateIODiagnostic(t, err, FailureDurability, errJournalTailDirty)
	if broken.writeCalls != 1 || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("writes=%d, error=%v", broken.writeCalls, err)
	}
	d.reopen(t, recoveryFileSize)
	d.begin(t, 1)
}

func TestRecoveryJournalRequiresRetirementBeforeReplacingFileID(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"partial", "publishing"} {
		t.Run(kind, func(t *testing.T) {
			d := prepareRecoveryCheckpoint(t, kind)
			other := testMaterializationFile(t, d.session, d.session.intent, retrySeed+3, retryLeaf, recoveryFileSize, d.file.ParentMaterialization().Admission())
			target := other.Target()
			path := filepath.Join(d.session.op.opDir.Path(), partFileName(target.FileID(), target.Locator().Digest()))
			d.session.op.journal.appendHook = func(string) error { return fs.ErrPermission }
			_, err := d.session.BeginFile(t.Context(), other)
			assertFileLocalOutputStateIOFault(t, err, fs.ErrPermission)
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("fresh stage created before retirement: %v", err)
			}
			d.session.op.journal.appendHook = nil
			d.file = other
			d.begin(t, 0)
		})
	}
}
