//go:build windows || linux || darwin

package output

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/windshare/windshare/core/transfer"
)

func newProofDownload(t *testing.T, size uint64) *displacedDownload {
	t.Helper()
	root := t.TempDir()
	auth, s, intent, dir := openTestResultRootSession(t, root, retrySeed)
	f := testMaterializationFile(t, s, intent, retrySeed+2, retryLeaf, size, dir)
	d := &displacedDownload{root: root, auth: auth, session: s, file: f,
		part:  filepath.Join(s.op.opDir.Path(), partFileName(f.Descriptor().FileID(), f.Target().Locator().Digest())),
		final: filepath.Join(s.op.resultDir.Path(), retryLeaf)}
	t.Cleanup(func() { d.session.PauseTree(t.Context()); d.auth.Close() })
	return d
}

func TestRecoveryRejectsForeignStage(t *testing.T) {
	const size = 32 << 10
	// Outside all three sample windows for both the half and full payload.
	const off = 5 << 10
	data := makePatternPayload(size, retrySeed)
	for _, tc := range []struct {
		name                                        string
		partial, loseBlock, changeSample, identical bool
	}{
		{name: "partial", partial: true},
		{name: "pending after collision"},
		{name: "lost block", loseBlock: true},
		{name: "different samples", loseBlock: true, changeSample: true},
		{name: "same bytes", loseBlock: true, identical: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := newProofDownload(t, size)
			tx := d.begin(t, 0)
			n := len(data)
			if tc.partial {
				n /= 2
			}
			if err := tx.WriteRange(ctx, 0, data[:n]); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
			checkpoint, ok := d.session.op.journal.lookupPartial(d.file.MaterializationRelativePath().String())
			if !ok {
				t.Fatal("missing checkpoint")
			}
			if tc.identical && checkpoint.Proof.ByContent() {
				t.Skip("this volume can establish only byte equivalence")
			}
			original := filepath.Join(d.root, "original")
			other := bytes.Clone(data[:n])
			switch {
			case tc.changeSample:
				other[0] ^= 1
			case !tc.identical:
				other[off] ^= 1
			}
			swap := func() error {
				if err := os.Rename(d.part, original); err != nil {
					return err
				}
				return os.WriteFile(d.part, other, 0600)
			}
			switch {
			case tc.loseBlock:
				lost := errors.New("interrupted block append")
				j := d.session.op.journal
				j.appendHook = func(kind string) error {
					if kind != "publishing" {
						return nil
					}
					j.appendHook = func(string) error { return lost }
					return swap()
				}
				_, err := tx.Commit(ctx)
				j.appendHook = nil
				if !errors.Is(err, lost) {
					t.Fatalf("commit = %v, expected lost block", err)
				}
				// Compaction must carry the same evidence as the original append.
				j.mu.Lock()
				err = j.compactLocked()
				j.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			case tc.partial:
				if _, err := tx.Pause(ctx); err != nil {
					t.Fatal(err)
				}
				if err := swap(); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(d.final, []byte("occupied"), 0600); err != nil {
					t.Fatal(err)
				}
				if s, err := tx.Commit(ctx); err != nil || s.Kind() != transfer.FileCollision {
					t.Fatalf("collision: %v, %v", s.Kind(), err)
				}
				if err := os.Remove(d.final); err != nil {
					t.Fatal(err)
				}
				if err := swap(); err != nil {
					t.Fatal(err)
				}
			}
			d.reopen(t, size)
			start, err := d.session.BeginFile(ctx, d.file)
			if err != nil {
				t.Fatal(err)
			}
			settled, _ := start.ImmediateSettlement()
			if _, reason, ok := settled.ItemBlock(); !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
				t.Fatalf("replacement admitted: settlement=%v reason=%v", settled.Kind(), reason)
			}
			if !checkpoint.Proof.ByContent() {
				items, _ := projectJournalRecoveryItems(d.session.op.journal.state)
				if len(items) != 1 || items[0].State() != RecoveryItemBlocked {
					t.Fatalf("displaced checkpoint not reported as blocked: %+v", items)
				}
			}
			if got, err := os.ReadFile(d.part); err != nil || !bytes.Equal(got, other) {
				t.Fatalf("replacement changed: %v", err)
			}
			if _, err := os.Stat(d.final); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("unexpected publication: %v", err)
			}
			if err := os.Rename(d.part, filepath.Join(d.root, "other")); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(original, d.part); err != nil {
				t.Fatal(err)
			}
			d.reopen(t, size)
			tx = d.begin(t, uint64(n))
			if n < size {
				if err := tx.WriteRange(ctx, uint64(n), data[n:]); err != nil {
					t.Fatal(err)
				}
			}
			if result, err := tx.Commit(ctx); err != nil || result.Kind() != transfer.FilePublished {
				t.Fatalf("restored commit: %v, %v", result.Kind(), err)
			}
			if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("restored content mismatch: %v", err)
			}
		})
	}
}

func TestJournalRejectsStageRecordsWithoutEvidence(t *testing.T) {
	d := newProofDownload(t, 1)
	ctx := t.Context()
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	j := d.session.op.journal
	path := d.file.MaterializationRelativePath().String()
	p, ok := j.lookupPartial(path)
	if !ok {
		t.Fatal("no partial")
	}
	for _, kind := range []string{"partial", "publishing"} {
		rec := partialToRecord(p)
		rec.Kind = kind
		rec.Proof = ""
		if kind == "publishing" {
			rec.Ranges = nil
		}
		state := newJournalState()
		if err := state.apply(rec); !errors.Is(err, errJournalCorrupt) {
			t.Fatalf("%s admitted samples alone: %v", kind, err)
		}
	}
}

func TestRecoveryDoesNotInferDeliveryForAnotherFile(t *testing.T) {
	ctx := t.Context()
	const size = 32 << 10
	d := newProofDownload(t, size)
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
	_, err := tx.Commit(ctx)
	j.appendHook = nil
	if !errors.Is(err, lost) {
		t.Fatalf("commit = %v", err)
	}
	original := filepath.Join(d.root, "original")
	if err := os.Rename(d.final, original); err != nil {
		t.Fatal(err)
	}
	data[5<<10] ^= 1
	if err := os.WriteFile(d.final, data, 0600); err != nil {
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
		t.Fatal("expected destination collision")
	}
	if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, data) {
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
