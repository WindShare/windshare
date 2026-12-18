//go:build windows || linux || darwin

package output

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

func volatileFileIdentity(*os.File) (containerfs.NativeObjectID, error) { return "", nil }

func TestRecoveryDoesNotInferDeliveryForAnotherFile(t *testing.T) {
	ctx := t.Context()
	const size = 32 << 10
	data := makePatternPayload(size, retrySeed)
	d := publishWithoutReceipt(t, data)
	original := filepath.Join(d.root, "original")
	if err := os.Rename(d.final, original); err != nil {
		t.Fatal(err)
	}
	// Mutate a byte strictly outside the three 4 KiB sample windows.
	foreign := bytes.Clone(data)
	foreign[5<<10] ^= 1
	if err := os.WriteFile(d.final, foreign, 0o600); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, size)
	lookup := func() bool {
		t.Helper()
		_, found, err := d.session.LookupDelivery(ctx, d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String())
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if lookup() {
		t.Fatal("inferred delivery from a different file with identical samples")
	}
	start, err := d.session.BeginFile(ctx, d.file)
	if err != nil {
		t.Fatal(err)
	}
	if result, ok := start.ImmediateSettlement(); !ok || result.Kind() != transfer.FileCollision {
		t.Fatalf("expected destination collision, got %+v", start)
	}
	if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, foreign) {
		t.Fatalf("destination changed: %v", err)
	}
	if err := os.Remove(d.final); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(original, d.final); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, size)
	if !lookup() {
		t.Fatal("original publication no longer recoverable")
	}
}

func TestPublicationRecoveryRequiresMatchingPendingGuard(t *testing.T) {
	id, other := catalog.FileID{1}, catalog.FileID{2}
	intent := publishingEntry{FileID: id, PartName: "original.part"}
	for _, guard := range []stageGuard{
		{FileID: other, PartName: intent.PartName},
		{FileID: id, PartName: "other.part"},
		{FileID: id, PartName: intent.PartName, Reason: transfer.ItemBlockOwnedObjectUnknown},
		{FileID: id, PartName: intent.PartName, Reason: transfer.ItemBlockPublicationAmbiguous},
	} {
		recovery := publicationRecovery{intent: &intent, guard: &guard}
		if recovery.canReconcileDelivery(id) {
			t.Fatalf("guard allowed unrelated or blocked publication: %+v", guard)
		}
	}
}

func TestRestoredPublicationDuringRetry(t *testing.T) {
	const size = 32 << 10
	payload := makePatternPayload(size, retrySeed)
	missing := func(t *testing.T) (*stagedDownload, string) {
		t.Helper()
		d := publishWithoutReceipt(t, payload)
		moved := filepath.Join(d.root, "moved")
		if err := os.Rename(d.final, moved); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, size)
		return d, moved
	}
	lookup := func(t *testing.T, d *stagedDownload) bool {
		t.Helper()
		_, found, err := d.session.LookupDelivery(t.Context(), d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String())
		if err != nil {
			t.Fatal(err)
		}
		return found
	}

	requireSettlement := func(t *testing.T, d *stagedDownload, want transfer.FileSettlementKind) {
		t.Helper()
		start, err := d.session.BeginFile(t.Context(), d.file)
		if result, ok := start.ImmediateSettlement(); err != nil || !ok || result.Kind() != want {
			t.Fatalf("BeginFile = (immediate=%t, kind=%v, err=%v), want %v", ok, result.Kind(), err, want)
		}
	}

	t.Run("lookup before opening the source", func(t *testing.T) {
		t.Parallel()
		d, moved := missing(t)
		if lookup(t, d) {
			t.Fatal("missing destination counted as delivered")
		}
		if err := os.Rename(moved, d.final); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, size)
		// A rename cannot be inferred while both names are occupied.
		if err := os.WriteFile(d.part, payload, privateFileMode); err != nil {
			t.Fatal(err)
		}
		if lookup(t, d) {
			t.Fatal("inferred delivery with a reappeared private entry")
		}
		if err := os.Remove(d.part); err != nil {
			t.Fatal(err)
		}
		if !lookup(t, d) {
			t.Fatal("pending retry hid the restored publication")
		}
		if err := os.Remove(d.final); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, size)
		if !lookup(t, d) {
			t.Fatal("reconciled receipt did not survive restart")
		}
	})

	t.Run("admission after an interrupted retry", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		d, moved := missing(t)
		if _, err := d.begin(t, 0).Pause(ctx); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, size)
		path := d.file.MaterializationRelativePath().String()
		guard := d.session.op.journal.publicationRecovery(path).guard
		if guard == nil || guard.Reason != 0 {
			t.Fatal("expected a pending retry")
		}
		// A copy matches every sample but must not release the old slot.
		if err := os.WriteFile(d.final, payload, privateFileMode); err != nil {
			t.Fatal(err)
		}
		if lookup(t, d) {
			t.Fatal("adopted a different object")
		}
		requireSettlement(t, d, transfer.FileCollision)
		if err := os.Remove(d.final); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(moved, d.final); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, size)
		if current := d.session.op.journal.publicationRecovery(path).guard; current == nil || *current != *guard {
			t.Fatal("destination collision released the stage guard")
		}
		requireSettlement(t, d, transfer.FilePreviouslyPublished)
	})

	t.Run("new checkpoint supersedes the publication", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		d, moved := missing(t)
		tx := d.begin(t, 0)
		if err := os.Rename(moved, d.final); err != nil {
			t.Fatal(err)
		}
		if lookup(t, d) {
			t.Fatal("reconciled delivery during an active retry")
		}
		if err := tx.WriteRange(ctx, 0, payload[:stageSampleBytes]); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Pause(ctx); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, size)
		if lookup(t, d) {
			t.Fatal("old publication superseded a new checkpoint")
		}
		requireSettlement(t, d, transfer.FileCollision)
		if err := os.Remove(d.final); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, size)
		d.begin(t, stageSampleBytes)
	})
}

func publishWithoutReceipt(t *testing.T, data []byte) *stagedDownload {
	t.Helper()
	ctx := t.Context()
	d := newStagedDownload(t, uint64(len(data)))
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, data); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	lost := errors.New("lost receipt")
	j := d.session.op.journal
	j.appendHook = func(kind string) error {
		if kind == "delivered" {
			return lost
		}
		return nil
	}
	if _, err := tx.Commit(ctx); !errors.Is(err, lost) {
		t.Fatalf("commit = %v", err)
	}
	j.appendHook = nil
	pub, ok := j.lookupPublishing(d.file.MaterializationRelativePath().String())
	if !ok {
		t.Fatal("missing publishing record")
	}
	if pub.PublicationIdentity == "" {
		t.Skip("test filesystem does not provide persistent native file identities")
	}
	return d
}

func TestInferredDeliveryRetriesTransientOpenOnce(t *testing.T) {
	ctx := t.Context()
	const size = 32 << 10
	d := publishWithoutReceipt(t, makePatternPayload(size, retrySeed))
	d.reopen(t, size)
	id, path := d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String()
	attempts := 0
	cause := os.ErrPermission
	d.auth.openReadOnly = func(*containerfs.Dir, string) (*os.File, error) {
		attempts++
		return nil, &os.PathError{Op: "stat", Path: d.final, Err: cause}
	}
	if _, found, err := d.session.LookupDelivery(ctx, id, path); found || !errors.Is(err, os.ErrPermission) || attempts != 1 {
		t.Fatalf("permission failure: found=%v err=%v attempts=%d", found, err, attempts)
	}
	attempts = 0
	cause = testMetadataIO
	if _, found, err := d.session.LookupDelivery(ctx, id, path); found || !errors.Is(err, testMetadataIO) || attempts != 2 {
		t.Fatalf("persistent I/O failure: found=%v err=%v attempts=%d", found, err, attempts)
	}
	attempts = 0
	if _, err := d.session.BeginFile(ctx, d.file); !errors.Is(err, testMetadataIO) || attempts != 2 {
		t.Fatalf("admission: err=%v attempts=%d", err, attempts)
	}
	if _, ok := d.session.op.journal.lookupPublishing(path); !ok {
		t.Fatal("lost publishing evidence after I/O failure")
	}
	attempts = 0
	d.auth.openReadOnly = func(dir *containerfs.Dir, name string) (*os.File, error) {
		attempts++
		if attempts == 1 {
			return nil, testMetadataIO
		}
		return openReadOnlyChild(dir, name)
	}
	if _, found, err := d.session.LookupDelivery(ctx, id, path); !found || err != nil || attempts != 2 {
		t.Fatalf("transient I/O failure: found=%v err=%v attempts=%d", found, err, attempts)
	}
}

func TestCheckpointIdentityReadFailureIsRetryable(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	injected := errors.New("identity lookup failed")
	unreadable := func(*os.File) (nativeObjectID, error) { return "", injected }
	stable := func(*os.File) (nativeObjectID, error) {
		return containerfs.FormatNativeObjectID("original"), nil
	}
	d := newStagedDownload(t, 2)
	d.auth.identifyFile = unreadable
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(ctx); !errors.Is(err, injected) {
		t.Fatalf("checkpoint error = %v", err)
	}
	d.auth.identifyFile = stable
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	d.reopenWithIdentity(t, 2, unreadable, diagnostics.Sink{})
	if _, err := d.session.BeginFile(ctx, d.file); !errors.Is(err, injected) {
		t.Fatalf("resume error = %v", err)
	}
	requireScratchContents(t, d.part, "a")
	d.auth.identifyFile = stable
	d.begin(t, 1)
}

func TestVolatileRetirementAllowsNewAttempt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := newStagedDownload(t, 2)
	d.auth.identifyFile = volatileFileIdentity
	if err := d.begin(t, 0).WriteRange(ctx, 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	d.reopenWithIdentity(t, 2, volatileFileIdentity, diagnostics.Sink{})
	tx := d.begin(t, 1)
	if settled, err := tx.Retire(ctx); err != nil || settled.Kind() != transfer.FileFailed {
		t.Fatalf("source invalidation = %v, %v", settled.Kind(), err)
	}
	requireDiscarded(t, d.part)
	d.reopenWithIdentity(t, 2, volatileFileIdentity, diagnostics.Sink{})
	d.begin(t, 0)
}

func TestInferredDeliveryPropagatesIdentityReadFailure(t *testing.T) {
	ctx := t.Context()
	const size = 32 << 10
	d := publishWithoutReceipt(t, makePatternPayload(size, retrySeed))
	injected := errors.New("transient identity query failure")
	d.reopenWithIdentity(t, size, func(*os.File) (containerfs.NativeObjectID, error) {
		return "", injected
	}, diagnostics.Sink{})
	if _, found, err := d.session.LookupDelivery(ctx, d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String()); found || !errors.Is(err, injected) {
		t.Fatalf("LookupDelivery = (found=%t, err=%v), want injected error", found, err)
	}
	if _, err := d.session.BeginFile(ctx, d.file); !errors.Is(err, injected) {
		t.Fatalf("BeginFile = %v, want injected error", err)
	}
}

func TestVolatileVolumeRefusesInferredDeliveryWithoutRereading(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const size = 32 << 10
	d := newStagedDownload(t, size)
	d.auth.identifyFile = volatileFileIdentity
	data := makePatternPayload(size, retrySeed)
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, data); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	lost := errors.New("lost receipt")
	j := d.session.op.journal
	j.appendHook = func(kind string) error {
		if kind == "delivered" {
			return lost
		}
		return nil
	}
	if _, err := tx.Commit(ctx); !errors.Is(err, lost) {
		t.Fatalf("commit = %v", err)
	}
	j.appendHook = nil
	pub, ok := j.lookupPublishing(d.file.MaterializationRelativePath().String())
	if !ok || pub.PublicationIdentity != "" {
		t.Fatalf("volatile volume recorded unexpected publication identity: %+v", pub)
	}

	stream, err := diagnostics.NewStream(32, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.reopenWithIdentity(t, size, volatileFileIdentity, stream.Sink())
	if _, found, err := d.session.LookupDelivery(ctx, d.file.Descriptor().FileID(), d.file.MaterializationRelativePath().String()); err != nil || found {
		t.Fatalf("LookupDelivery on volatile volume = (found=%t, err=%v), want false/nil", found, err)
	}
	start, err := d.session.BeginFile(ctx, d.file)
	if err != nil {
		t.Fatal(err)
	}
	if result, ok := start.ImmediateSettlement(); !ok || result.Kind() != transfer.FileCollision {
		t.Fatalf("volatile lost receipt = %+v, want FileCollision", start)
	}
	if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("published file altered: %v", err)
	}
	sawUnavailable := false
	for {
		select {
		case rec := <-stream.Records():
			if rec.Payload().Get("checkpoint_decision").Text() == "publication_identity_unavailable" {
				sawUnavailable = true
			}
		default:
			goto checked
		}
	}
checked:
	if !sawUnavailable {
		t.Fatal("expected publication_identity_unavailable trace event")
	}
	item := assertSavedRecoveryItem(t, d, RecoveryItemBlocked, 0).Items()[0]
	target := item.ReviewTarget()
	if item.BlockReason() != RecoveryItemBlockPublicationUnknown || item.RestartID() != "" ||
		target.Kind != receivecontract.ReviewDestinationFile || filepath.Join(d.root, filepath.FromSlash(target.Path)) != d.final {
		t.Fatalf("lost receipt must point at the published file: %+v", item)
	}
}

func TestVolatilePartialResumeToleratesIdenticalRestoredContent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const size = 32 << 10
	const half = size / 2
	data := makePatternPayload(size, retrySeed)
	d := newStagedDownload(t, size)
	d.auth.identifyFile = volatileFileIdentity
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, data[:half]); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Pause(ctx); err != nil {
		t.Fatal(err)
	}

	// Recreate the .part file via write+rename to allocate a brand-new native
	// file identity while preserving 100% identical bytes (e.g. backup restore,
	// sync tool, or cross-volume copy).
	recreated := d.part + ".copy"
	if err := os.WriteFile(recreated, data[:half], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.part); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(recreated, d.part); err != nil {
		t.Fatal(err)
	}

	d.reopenWithIdentity(t, size, volatileFileIdentity, diagnostics.Sink{})
	tx = d.begin(t, half)
	if err := tx.WriteRange(ctx, half, data[half:]); err != nil {
		t.Fatal(err)
	}
	if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
		t.Fatalf("commit after recreated identical stage = (%v, %v)", settled.Kind(), err)
	}
	if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("final content mismatch: %v", err)
	}
}

func TestEmptyCheckpointRestartsUnlessIdentityConflicts(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"original", "volatile", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			identify := volatileFileIdentity
			if mode != "volatile" {
				identify = nil
			}
			d := newStagedDownload(t, 2)
			d.auth.identifyFile = identify
			if err := d.begin(t, 0).WriteRange(ctx, 0, []byte("a")); err != nil {
				t.Fatal(err)
			}
			d.reopenWithIdentity(t, 2, identify, diagnostics.Sink{})
			p, _ := d.session.op.journal.lookupPartial(d.file.MaterializationRelativePath().String())
			old := d.part
			if mode == "replacement" {
				if !p.StageIdentity.Valid() {
					t.Skip("volume has no persistent identity")
				}
				if err := os.Rename(old, filepath.Join(d.root, "saved")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(old, nil, privateFileMode); err != nil {
				t.Fatal(err)
			}
			if mode == "replacement" {
				requireStageConflict(t, d, transfer.ItemBlockOwnedObjectUnknown)
				d.pauseAndClose(t)
				_, err := DiscardOperation(ctx, d.root, d.session.intent.OperationID())
				requireReplacementDiscard(t, d, p, err)
				requireScratchContents(t, old, "")
				return
			}
			tx := d.begin(t, 0)
			if d.part == old {
				t.Fatal("reused truncated stage")
			}
			if err := tx.WriteRange(ctx, 0, []byte("ab")); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := d.session.FinalizeDirectory(ctx, d.file.ParentMaterialization().Admission()); err != nil {
				t.Fatal(err)
			}
			if _, err := d.session.FinalizeTree(ctx, transfer.TreeFinalization{Outcome: transfer.DirectTreeOutcomeSuccess}); err != nil {
				t.Fatal(err)
			}
			requireScratchContents(t, d.final, "ab")
			if p.StageIdentity.Valid() {
				requireDiscarded(t, old)
			} else {
				requireScratchContents(t, old, "")
			}
		})
	}
}

func TestVolatileVolumeRedownloadsAfterCorruptStageIsMoved(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const size = 32 << 10
	const half = size / 2
	data := makePatternPayload(size, retrySeed)
	d := newStagedDownload(t, size)
	d.auth.identifyFile = volatileFileIdentity
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, data[:half]); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Pause(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate power-loss / dirty-unmount corruption on FAT/exFAT.
	if err := os.WriteFile(d.part, make([]byte, half/2), 0o600); err != nil {
		t.Fatal(err)
	}

	d.reopenWithIdentity(t, size, volatileFileIdentity, diagnostics.Sink{})
	requireStageConflict(t, d, transfer.ItemBlockCheckpointInvalid)
	saved := moveConflictingStage(t, d)
	tx = d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, data); err != nil {
		t.Fatal(err)
	}
	if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
		t.Fatalf("commit after volatile stage corruption = (%v, %v)", settled.Kind(), err)
	}
	requireScratchContents(t, saved, string(make([]byte, half/2)))
	if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("final content mismatch: %v", err)
	}
}

func TestJournalValidatesPublicationIdentity(t *testing.T) {
	for _, good := range []containerfs.NativeObjectID{
		containerfs.FormatNativeObjectID("sample"),
	} {
		if !good.Valid() {
			t.Fatalf("valid identity rejected: %q", good)
		}
	}
	for _, bad := range []containerfs.NativeObjectID{
		"",
		containerfs.NativeObjectID("coverage-v1:" + strings.Repeat("a", 64)),
		"native-v1:abcd",
		containerfs.NativeObjectID("native-v1:" + strings.Repeat("z", 64)),
	} {
		if bad.Valid() {
			t.Fatalf("malformed identity accepted: %q", bad)
		}
	}

	p := partialEntry{
		FileID: testID16[catalog.FileID](retrySeed), Revision: testID16[content.FileRevision](retrySeed + 1),
		Path: retryLeaf, PartName: "retry.part", ExactSize: 4, CheckpointGen: 1,
		Ranges: []content.Range{{End: 4}}, Fingerprint: [stageFingerprintBytes]byte{1},
	}
	// Start from a replayable record, so an unrelated validation error
	// cannot make a malformed identity look correctly rejected.
	valid := newJournalState()
	if err := valid.apply(partialToRecord(p)); err != nil {
		t.Fatal(err)
	}
	if _, ok := valid.partials[p.Path]; !ok {
		t.Fatal("missing partial")
	}

	// Partial records must never carry a publication identity.
	partialWithID := partialToRecord(p)
	partialWithID.PublicationIdentity = containerfs.FormatNativeObjectID("unexpected")
	state := newJournalState()
	if err := state.apply(partialWithID); !errors.Is(err, errJournalCorrupt) {
		t.Fatalf("partial with pub_id = %v, want errJournalCorrupt", err)
	}

	// Publishing records allow empty pub_id (volatile volumes) and valid pub_id,
	// but must reject malformed non-empty values.
	pubRec := partialToRecord(p)
	pubRec.Kind = "publishing"
	if err := state.apply(pubRec); !errors.Is(err, errJournalCorrupt) {
		t.Fatalf("publishing with partial ranges = %v, want errJournalCorrupt", err)
	}
	pubRec.Ranges = nil
	pubRec.StageIdentity = containerfs.FormatNativeObjectID("unexpected")
	if err := state.apply(pubRec); !errors.Is(err, errJournalCorrupt) {
		t.Fatalf("publishing with stage_id = %v, want errJournalCorrupt", err)
	}
	pubRec.StageIdentity = ""
	state = newJournalState()
	if err := state.apply(pubRec); err != nil {
		t.Fatalf("publishing with empty pub_id failed: %v", err)
	}
	pubRec.PublicationIdentity = containerfs.FormatNativeObjectID("ok")
	state = newJournalState()
	if err := state.apply(pubRec); err != nil {
		t.Fatalf("publishing with valid pub_id failed: %v", err)
	}
	pubRec.PublicationIdentity = "native-v1:bad"
	state = newJournalState()
	if err := state.apply(pubRec); !errors.Is(err, errJournalCorrupt) {
		t.Fatalf("publishing with malformed pub_id = %v, want errJournalCorrupt", err)
	}
}

func TestVolatileVolumePendingPublishBeforeRenameResumes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const size = 32 << 10
	data := makePatternPayload(size, retrySeed)
	d := newStagedDownload(t, size)
	d.auth.identifyFile = volatileFileIdentity
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, data); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	partHandle, err := containerfs.OpenChildFile(d.session.op.opDir, filepath.Base(d.part), os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fp, err := samplePublicationFingerprint(partHandle, size)
	_ = partHandle.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.session.op.journal.recordPublishing(publishingEntry{
		FileID:        d.file.Descriptor().FileID(),
		Path:          d.file.MaterializationRelativePath().String(),
		Revision:      d.file.Descriptor().FileRevision(),
		Metadata:      d.file.Descriptor().SourceMetadata(),
		ExactSize:     size,
		PartName:      filepath.Base(d.part),
		CheckpointGen: 2,
		Fingerprint:   fp,
	}, true); err != nil {
		t.Fatal(err)
	}

	d.reopenWithIdentity(t, size, volatileFileIdentity, diagnostics.Sink{})
	tx = d.begin(t, size)
	if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
		t.Fatalf("commit resumed pending publish on volatile volume = (%v, %v)", settled.Kind(), err)
	}
	if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("final content mismatch: %v", err)
	}
}
