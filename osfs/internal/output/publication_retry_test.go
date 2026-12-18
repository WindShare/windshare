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
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

const retrySeed = 0x51
const retryLeaf = "retry.bin"

type displacedDownload struct {
	root, part, final string
	auth              *Authority
	session           *Session
	file              transfer.MaterializationFile
}

func displaceDownload(t *testing.T) *displacedDownload {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	auth, s, intent, dir := openTestResultRootSession(t, root, retrySeed)
	file := testMaterializationFile(t, s, intent, retrySeed+2, retryLeaf, 1, dir)
	d := &displacedDownload{
		root: root, auth: auth, session: s, file: file,
		part:  filepath.Join(s.op.opDir.Path(), partFileName(file.Descriptor().FileID(), file.Target().Locator().Digest())),
		final: filepath.Join(s.op.resultDir.Path(), retryLeaf),
	}
	t.Cleanup(func() { d.session.PauseTree(ctx); d.auth.Close() })
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(d.part, filepath.Join(root, "displaced.bin")); err != nil {
		t.Fatal(err)
	}
	settled, err := tx.Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, reason, ok := settled.ItemBlock(); !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
		t.Fatalf("displacement = %v, %v", settled.Kind(), reason)
	}
	d.reopen(t, 1)
	return d
}

func (d *displacedDownload) reopen(t *testing.T, size uint64) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.session.PauseTree(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.auth.Close(); err != nil {
		t.Fatal(err)
	}
	auth, err := New(Config{RootPath: d.root})
	if err != nil {
		t.Fatal(err)
	}
	d.auth = auth
	if err = auth.PrepareDestination(ctx); err != nil {
		t.Fatal(err)
	}
	lookup, err := auth.SelectOperation(ctx, testSelectionSpec(t, retrySeed), receivecontract.AutomaticOperation())
	if err != nil || lookup.Kind() != LookupReopened {
		t.Fatalf("reopen = %v, %v", lookup.Kind(), err)
	}
	intent, _ := lookup.Operation().ReceiveIntent()
	session, err := auth.OpenOperation(ctx, lookup.Operation())
	if err != nil {
		t.Fatal(err)
	}
	d.session = session.(*Session)
	dir := testAdmitRoot(t, session, intent, retrySeed+1)
	d.file = testMaterializationFile(t, session, intent, retrySeed+2, retryLeaf, size, dir)
}

func (d *displacedDownload) begin(t *testing.T, wantBytes uint64) transfer.FileTransaction {
	t.Helper()
	start, err := d.session.BeginFile(t.Context(), d.file)
	if err != nil {
		t.Fatal(err)
	}
	tx, verified, ok := start.Transaction()
	if !ok {
		settled, _ := start.ImmediateSettlement()
		_, reason, _ := settled.ItemBlock()
		t.Fatalf("expected transaction, got %v, %s", settled.Kind(), reason.DiagnosticName())
	}
	if got := rangeTotalBytes(verified.Ranges().Ranges()); got != wantBytes {
		t.Fatalf("resumed %d bytes, want %d", got, wantBytes)
	}
	d.part = filepath.Join(d.session.op.opDir.Path(), tx.(*fileTransaction).stage.Name())
	return tx
}

func TestPublicationRetryBeforeFirstWrite(t *testing.T) {
	ctx := t.Context()
	d := displaceDownload(t)
	tx := d.begin(t, 0)
	if _, err := tx.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, 1)
	var summary RecoverySummary
	resumable := summary.projectJournal(d.session.op.journal.state)
	items := summary.Items()
	if resumable || len(items) != 1 || items[0].State() != RecoveryItemIncomplete {
		t.Fatalf("recovery after empty pause = %+v, resumable=%t", items, resumable)
	}
	d.begin(t, 0)
	d.reopen(t, 1)
	tx = d.begin(t, 0)
	if ranges, err := tx.Checkpoint(ctx); err != nil || !ranges.Ranges().IsEmpty() {
		t.Fatalf("pre-write checkpoint = %v, %v", ranges.Ranges(), err)
	}
	// No previous plaintext needs to agree with the new source length.
	d.reopen(t, 2)
	tx = d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, []byte{2}); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, 2)
	tx = d.begin(t, 1)
	if err := tx.WriteRange(ctx, 1, []byte{3}); err != nil {
		t.Fatal(err)
	}
	if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
		t.Fatalf("commit = %v, %v", settled.Kind(), err)
	}
	if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, []byte{2, 3}) {
		t.Fatalf("result = %v, %v", got, err)
	}
}

func TestPublicationRetryProtectsUnknownEntries(t *testing.T) {
	ctx := t.Context()
	d := displaceDownload(t)
	guarded := d.part
	tx := d.begin(t, 0)
	if _, err := tx.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(guarded, nil, 0600); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, 1)
	start, err := d.session.BeginFile(ctx, d.file)
	if err != nil {
		t.Fatal(err)
	}
	settlement, _ := start.ImmediateSettlement()
	if _, reason, ok := settlement.ItemBlock(); !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
		t.Fatal("adopted a foreign empty file")
	}
	if err := os.Rename(guarded, filepath.Join(d.root, "foreign.bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.final, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, 1)
	start, err = d.session.BeginFile(ctx, d.file)
	settlement, _ = start.ImmediateSettlement()
	if err != nil || settlement.Kind() != transfer.FileCollision {
		t.Fatalf("destination collision = %v, %v", settlement.Kind(), err)
	}
	if got, err := os.ReadFile(d.final); err != nil || string(got) != "keep" {
		t.Fatalf("destination = %q, %v", got, err)
	}
}

func TestPublicationRetryFileIDChange(t *testing.T) {
	replacement := func(t *testing.T, d *displacedDownload) transfer.MaterializationFile {
		t.Helper()
		return testMaterializationFile(t, d.session, d.session.intent, retrySeed+3, retryLeaf, 2, d.file.ParentMaterialization().Admission())
	}

	t.Run("old slot occupied", func(t *testing.T) {
		ctx := t.Context()
		d := displaceDownload(t)
		guarded := d.part
		// An interruption before the first write leaves a pending guard with no block reason.
		if _, err := d.begin(t, 0).Pause(ctx); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, 1)
		if err := os.WriteFile(guarded, []byte("other"), 0600); err != nil {
			t.Fatal(err)
		}
		d.file = replacement(t, d)
		tx := d.begin(t, 0)
		if err := tx.WriteRange(ctx, 0, []byte{1}); err != nil {
			t.Fatal(err)
		}
		if err := tx.(*fileTransaction).stage.Close(); err != nil {
			t.Fatal(err)
		}
		d.reopen(t, 2)
		d.file = replacement(t, d)
		tx = d.begin(t, 1)
		if err := tx.WriteRange(ctx, 1, []byte{2}); err != nil {
			t.Fatal(err)
		}
		if settled, err := tx.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
			t.Fatalf("commit = %v, %v", settled.Kind(), err)
		}
		if got, err := os.ReadFile(d.final); err != nil || !bytes.Equal(got, []byte{1, 2}) {
			t.Fatalf("result = %v, %v", got, err)
		}
		if got, err := os.ReadFile(guarded); err != nil || string(got) != "other" {
			t.Fatalf("old slot = %q, %v", got, err)
		}
	})

	t.Run("new slot occupied", func(t *testing.T) {
		d := displaceDownload(t)
		file := replacement(t, d)
		target := file.Target()
		name := partFileName(target.FileID(), target.Locator().Digest())
		part := filepath.Join(d.session.op.opDir.Path(), name)
		if err := os.WriteFile(part, []byte("other"), 0600); err != nil {
			t.Fatal(err)
		}
		start, err := d.session.BeginFile(t.Context(), file)
		settled, _ := start.ImmediateSettlement()
		if _, reason, ok := settled.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockOwnedObjectUnknown || settled.Target() != target {
			t.Fatalf("new slot = %v, %v, %v", settled.Kind(), reason, err)
		}
		d.reopen(t, 2)
		guard, ok := d.session.op.journal.lookupGuard(file.MaterializationRelativePath().String())
		if !ok || guard.FileID != target.FileID() || guard.PartName != name || guard.Reason != transfer.ItemBlockOwnedObjectUnknown {
			t.Fatalf("reopened guard = %+v", guard)
		}
		if got, err := os.ReadFile(part); err != nil || string(got) != "other" {
			t.Fatalf("new slot = %q, %v", got, err)
		}
	})

	t.Run("occupied destination after ambiguous publication", func(t *testing.T) {
		d := displaceDownload(t)
		guard, ok := d.session.op.journal.lookupGuard(d.file.MaterializationRelativePath().String())
		if !ok {
			t.Fatal("missing displaced stage guard")
		}
		guard.Reason = transfer.ItemBlockPublicationAmbiguous
		if err := d.session.op.journal.recordGuard(guard); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d.final, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		start, err := d.session.BeginFile(t.Context(), d.file)
		settled, _ := start.ImmediateSettlement()
		if _, reason, ok := settled.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockPublicationAmbiguous {
			t.Fatalf("original publication = %v, %v, %v", settled.Kind(), reason, err)
		}
		d.reopen(t, 2)
		file := replacement(t, d)
		start, err = d.session.BeginFile(t.Context(), file)
		settled, _ = start.ImmediateSettlement()
		if err != nil || settled.Kind() != transfer.FileCollision || settled.Target() != file.Target() {
			t.Fatalf("destination = %v, %v", settled.Kind(), err)
		}
		if got, err := os.ReadFile(d.final); err != nil || string(got) != "keep" {
			t.Fatalf("destination = %q, %v", got, err)
		}
	})
}

func TestPublicationRetryExclusiveFirstWrite(t *testing.T) {
	ctx := t.Context()
	d := displaceDownload(t)
	tx := d.begin(t, 0)
	if err := tx.WriteRange(ctx, 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Accept(ctx); err != nil {
		t.Fatal(err)
	}
	// The slot may be occupied after admission but before any bytes arrive.
	if err := os.WriteFile(d.part, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tx.WriteRange(ctx, 0, []byte{1}); err == nil {
		t.Fatal("wrote to a foreign part")
	}
	if settled, err := tx.Retire(ctx); err != nil || settled.Kind() != transfer.FileItemBlocked {
		t.Fatalf("retire = %v, %v", settled.Kind(), err)
	}
	d.reopen(t, 1)
	start, err := d.session.BeginFile(ctx, d.file)
	if settled, ok := start.ImmediateSettlement(); err != nil || !ok || settled.Kind() != transfer.FileItemBlocked {
		t.Fatalf("unprotected retry after retirement = %v, %v", settled.Kind(), err)
	}
	if got, err := os.ReadFile(d.part); err != nil || string(got) != "other" {
		t.Fatalf("foreign part after retirement = %q, %v", got, err)
	}
}

func TestPublicationRetryFailedFirstWrite(t *testing.T) {
	d := displaceDownload(t)
	tx := d.begin(t, 0).(*fileTransaction)
	// A negative offset fails deterministically after the exclusive create,
	// without requiring a full disk or platform-specific error injection.
	if _, err := tx.writeStageLocked([]byte{1}, -1); err == nil {
		t.Fatal("invalid write succeeded")
	}
	d.reopen(t, 1)
	d.begin(t, 0)
}

func TestPublicationRetryDisplacedBeforeRetirement(t *testing.T) {
	for _, entry := range []string{"missing", "file", "directory", "symlink"} {
		t.Run(entry, func(t *testing.T) {
			ctx := t.Context()
			d := displaceDownload(t)
			tx := d.begin(t, 0)
			if err := tx.WriteRange(ctx, 0, []byte{1}); err != nil {
				t.Fatal(err)
			}
			// A durable checkpoint would otherwise allow reuse or cleanup on restart.
			if _, err := tx.Checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
			moved := filepath.Join(d.root, "moved-again.bin")
			if err := os.Rename(d.part, moved); err != nil {
				t.Fatal(err)
			}
			switch entry {
			case "file":
				if err := os.WriteFile(d.part, []byte("replacement"), 0600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(d.part, 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				// Following this link would make even the identity check succeed.
				if err := os.Symlink(moved, d.part); err != nil {
					t.Skipf("symlink creation unavailable: %v", err)
				}
			}

			settled, err := tx.Retire(ctx)
			if _, reason, ok := settled.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
				t.Fatalf("retire = %v, %v, %v", settled.Kind(), reason, err)
			}
			if entry == "missing" {
				if err := os.WriteFile(d.part, []byte("replacement"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			d.reopen(t, 1)
			start, err := d.session.BeginFile(ctx, d.file)
			blocked, _ := start.ImmediateSettlement()
			if _, reason, ok := blocked.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
				t.Fatalf("reopen = %v, %v, %v", blocked.Kind(), reason, err)
			}
			if entry == "file" || entry == "missing" {
				if got, err := os.ReadFile(d.part); err != nil || string(got) != "replacement" {
					t.Fatalf("replacement = %q, %v", got, err)
				}
			}
			if got, err := os.ReadFile(moved); err != nil || !bytes.Equal(got, []byte{1}) {
				t.Fatalf("moved stage = %v, %v", got, err)
			}
		})
	}
}

func TestPublicationRetryEmptyFile(t *testing.T) {
	d := displaceDownload(t)
	d.reopen(t, 0)
	tx := d.begin(t, 0)
	if settled, err := tx.Commit(t.Context()); err != nil || settled.Kind() != transfer.FilePublished {
		t.Fatalf("empty commit = %v, %v", settled.Kind(), err)
	}
	if got, err := os.ReadFile(d.final); err != nil || len(got) != 0 {
		t.Fatalf("result = %q, %v", got, err)
	}
}

func TestPublicationRetryCheckpointsOnlyFirstWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		size uint64
	}{
		{"small", 2},
		{"large", SmallFileThreshold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := displaceDownload(t)
			d.reopen(t, tc.size)
			tx := d.begin(t, 0).(*fileTransaction)
			if err := tx.WriteRange(ctx, 1, []byte{2}); err != nil {
				t.Fatal(err)
			}
			if err := tx.WriteRange(ctx, 0, []byte{1}); err != nil {
				t.Fatal(err)
			}
			// Lose the writer before Accept or Pause can flush any more bytes.
			// Reopen must use the first range, not the uncheckpointed prefix.
			if err := tx.stage.Close(); err != nil {
				t.Fatal(err)
			}
			d.reopen(t, tc.size)
			start, err := d.session.BeginFile(ctx, d.file)
			if err != nil {
				t.Fatal(err)
			}
			_, verified, ok := start.Transaction()
			ranges := verified.Ranges().Ranges()
			if !ok || len(ranges) != 1 || ranges[0].Offset != 1 || ranges[0].End != 2 {
				t.Fatalf("reopened ranges = %v, want only [1,2)", ranges)
			}
		})
	}
}

func TestPublicationRetryAfterPublishFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{"empty", ""},
		{"small", "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			size := uint64(len(tc.data))
			d := displaceDownload(t)
			d.reopen(t, size)
			tx := d.begin(t, 0).(*fileTransaction)
			if size != 0 {
				if err := tx.WriteRange(ctx, 0, []byte(tc.data)); err != nil {
					t.Fatal(err)
				}
			}
			// Fail at the publish boundary without depending on OS lock timing.
			tx.physLeaf = ""
			if _, err := tx.Commit(ctx); err == nil {
				t.Fatal("expected publication to fail")
			}
			d.reopen(t, size)
			retry := d.begin(t, size)
			if settled, err := retry.Commit(ctx); err != nil || settled.Kind() != transfer.FilePublished {
				t.Fatalf("retry commit = %v, %v", settled.Kind(), err)
			}
			if got, err := os.ReadFile(d.final); err != nil || string(got) != tc.data {
				t.Fatalf("result = %q, %v", got, err)
			}
		})
	}
}

// An empty retry records its publishing intent instead of a first range.
func attemptFirstRetryRecord(t *testing.T, tx transfer.FileTransaction) error {
	t.Helper()
	if tx.Binding().ExactSize() == 0 {
		_, err := tx.Commit(t.Context())
		return err
	}
	return tx.WriteRange(t.Context(), 0, []byte{1})
}

func TestPublicationRetryAfterJournalSyncFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		size       uint64
		loseRecord bool
	}{
		{"first range retained", 1, false},
		{"empty publish retained", 0, false},
		{"first range lost", 1, true},
		{"empty publish lost", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := displaceDownload(t)
			d.reopen(t, tc.size)
			tx := d.begin(t, 0)
			j := d.session.op.journal
			prefix := j.offset
			injected := errors.New("sync failed after append")
			wrapper := &faultyJournalFile{
				base:     j.file,
				syncHook: func(journalFile) error { return injected },
			}
			j.file = wrapper
			err := attemptFirstRetryRecord(t, tx)
			j.file = wrapper.base
			if !errors.Is(err, injected) {
				t.Fatalf("first record = %v, want sync failure", err)
			}
			first := d.part
			if _, err := os.Stat(first); err != nil {
				t.Fatalf("lost stage after applied record: %v", err)
			}
			retained := tc.size
			if tc.loseRecord {
				// Model a restart that retained the synced file and only the
				// previous, durable journal prefix ending in a retry guard.
				if err := j.file.Truncate(prefix); err != nil {
					t.Fatal(err)
				}
				retained = 0
			}
			d.reopen(t, tc.size)
			retry := d.begin(t, retained)
			if (first == d.part) == tc.loseRecord {
				t.Fatalf("reopened stage %q, first %q, lost=%t", d.part, first, tc.loseRecord)
			}
			if retained < tc.size {
				if err := retry.WriteRange(t.Context(), 0, []byte{2}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := retry.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.loseRecord {
				want := bytes.Repeat([]byte{1}, int(tc.size))
				if got, err := os.ReadFile(first); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("unclaimed stage changed: %v, %v", got, err)
				}
			}
		})
	}
}

func TestPublicationRetryAfterFailedJournalRollback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		size       uint64
		sibling    bool
		complete   bool
		reuseBytes uint64
	}{
		{"torn first checkpoint", 1, false, false, 0},
		{"torn empty publish", 0, false, false, 0},
		{"complete first checkpoint", 1, false, true, 1},
		{"complete empty publish", 0, false, true, 0},
		{"other file owns the failed append", 1, true, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := displaceDownload(t)
			d.reopen(t, tc.size)
			tx := d.begin(t, 0)
			j := d.session.op.journal
			broken := failJournalRollback(t, j, tc.complete)
			if tc.sibling {
				file := testMaterializationFile(t, d.session, d.session.intent, retrySeed+3, "sibling.bin", 1, d.file.ParentMaterialization().Admission())
				start, err := d.session.BeginFile(ctx, file)
				if err != nil {
					t.Fatal(err)
				}
				other, _, ok := start.Transaction()
				if !ok {
					t.Fatal("expected sibling transaction")
				}
				if err := other.WriteRange(ctx, 0, []byte{2}); err != nil {
					t.Fatal(err)
				}
				if _, err := other.Pause(ctx); !errors.Is(err, errJournalTailDirty) {
					t.Fatalf("sibling pause = %v", err)
				}
			}
			err := attemptFirstRetryRecord(t, tx)
			if !errors.Is(err, errJournalTailDirty) || broken.writeCalls != 1 {
				t.Fatalf("retry = %v, writes = %d, want one failed append", err, broken.writeCalls)
			}
			if _, err := os.Stat(d.part); tc.complete && !tc.sibling && err != nil {
				t.Fatalf("lost stage for replayable record: %v", err)
			}
			d.reopen(t, tc.size)
			resumed := d.begin(t, tc.reuseBytes)
			if tc.reuseBytes < tc.size {
				if err := resumed.WriteRange(ctx, 0, []byte{1}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := resumed.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPublicationRetryNoSpaceWithBlockedCleanup(t *testing.T) {
	for _, size := range []uint64{0, 1} {
		d := displaceDownload(t)
		d.reopen(t, size)
		tx := d.begin(t, 0)
		j := d.session.op.journal
		var release func()
		j.appendHook = func(string) error {
			release = blockPartUnlinkForTest(t, filepath.Dir(d.part), filepath.Base(d.part))
			return simulatedNoSpaceError()
		}
		t.Cleanup(func() { j.appendHook = nil })
		err := attemptFirstRetryRecord(t, tx)
		if release == nil {
			t.Fatal("first record was never attempted")
		}
		release()
		if _, statErr := os.Stat(d.part); statErr != nil {
			t.Fatalf("expected blocked cleanup, got %v", statErr)
		}
		diag, ok := DiagnosticFor(err)
		code, output := diag.Fault.OutputCode()
		if !ok || diag.NativeErrorClass != NativeErrorNoSpace || !output ||
			code != transferfault.OutputNoSpace || diag.Fault.Scope() != transferfault.ScopeOutputPause {
			t.Fatalf("size %d: retry = %v, diagnostic = %+v, want volume-wide no space", size, err, diag)
		}
	}
}

func TestPublicationRetryFirstRecordFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    uint64
		replace bool
	}{
		{"first range", 1, false},
		{"empty publish", 0, false},
		{"displaced first range", 1, true},
		{"displaced empty publish", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := displaceDownload(t)
			d.reopen(t, tc.size)
			tx := d.begin(t, 0)
			injected := errors.New("retry journal unavailable")
			d.session.op.journal.appendHook = func(string) error {
				if tc.replace {
					if err := os.Rename(d.part, d.part+".moved"); err != nil {
						return err
					}
					if err := os.WriteFile(d.part, []byte("keep"), 0600); err != nil {
						return err
					}
				}
				return injected
			}
			err := attemptFirstRetryRecord(t, tx)
			d.session.op.journal.appendHook = nil
			if !errors.Is(err, injected) {
				t.Fatalf("retry error = %v, want journal failure", err)
			}
			d.reopen(t, tc.size)
			if !tc.replace {
				d.begin(t, 0)
				return
			}
			start, err := d.session.BeginFile(ctx, d.file)
			settled, _ := start.ImmediateSettlement()
			if _, reason, ok := settled.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
				t.Fatalf("replacement = %v, %v, %v", settled.Kind(), reason, err)
			}
			if got, err := os.ReadFile(d.part); err != nil || string(got) != "keep" {
				t.Fatalf("replacement = %q, %v", got, err)
			}
		})
	}
}

func TestPublicationRetryEmptyPreparationFailure(t *testing.T) {
	d := displaceDownload(t)
	d.reopen(t, 0)
	tx := d.begin(t, 0)
	injected := errors.New("cannot identify writer")
	d.auth.identifyFile = func(*os.File) (containerfs.NativeObjectID, error) { return "", injected }
	if _, err := tx.Commit(t.Context()); !errors.Is(err, injected) {
		t.Fatalf("commit error = %v, want identity failure", err)
	}
	d.reopen(t, 0)
	if settled, err := d.begin(t, 0).Commit(t.Context()); err != nil || settled.Kind() != transfer.FilePublished {
		t.Fatalf("empty retry = %v, %v", settled.Kind(), err)
	}
}

func TestPublicationRetryJournalFailure(t *testing.T) {
	d := displaceDownload(t)
	injected := errors.New("journal unavailable")
	d.session.op.journal.appendHook = func(string) error { return injected }
	_, err := d.session.BeginFile(t.Context(), d.file)
	d.session.op.journal.appendHook = nil
	if !errors.Is(err, injected) {
		t.Fatalf("retry error = %v", err)
	}
	if diag, ok := DiagnosticFor(err); !ok || diag.Stage != FailureDurability {
		t.Fatalf("missing durability diagnostic: %v", err)
	}
	if _, err = os.Stat(d.part); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("left an untracked stage: %v", err)
	}
	d.reopen(t, 1)
	d.begin(t, 0)
}
