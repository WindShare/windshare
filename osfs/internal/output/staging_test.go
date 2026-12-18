//go:build windows || linux || darwin

package output

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
)

func TestPauseProtectsReplacedSlotAcrossReadmission(t *testing.T) {
	for _, tc := range []struct {
		name              string
		write, checkpoint bool
	}{
		{"before first write", false, false},
		{"before first checkpoint", true, false},
		{"after checkpoint", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := newPublicationIdentityDownload(t, 1, nil, diagnostics.Sink{})
			tx := d.begin(t, 0)
			if tc.write {
				if err := tx.WriteRange(ctx, 0, []byte("x")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.checkpoint {
				if _, err := tx.Checkpoint(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(d.part, filepath.Join(d.root, "moved")); err != nil {
				t.Fatal(err)
			}
			// Even an exact copy has no right to the original writer's checkpoint.
			if err := os.WriteFile(d.part, []byte("x"), privateFileMode); err != nil {
				t.Fatal(err)
			}
			settled, err := tx.Pause(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tc.write && settled.Kind() != transfer.FileItemBlocked {
				t.Fatalf("pause credited displaced bytes: %v", settled.Kind())
			}
			checkBlocked := func() {
				t.Helper()
				start, err := d.session.BeginFile(ctx, d.file)
				blocked, _ := start.ImmediateSettlement()
				if _, reason, ok := blocked.ItemBlock(); err != nil || !ok || reason != transfer.ItemBlockOwnedObjectUnknown {
					t.Fatalf("reopened replacement = %v, %v, %v", blocked.Kind(), reason, err)
				}
				if data, err := os.ReadFile(d.part); err != nil || string(data) != "x" {
					t.Fatalf("replacement = %q, %v", data, err)
				}
			}
			checkBlocked()
			d.reopen(t, 1)
			checkBlocked()
			if err := os.Rename(d.part, filepath.Join(d.root, "protected")); err != nil {
				t.Fatal(err)
			}
			d.reopen(t, 1)
			retry := d.begin(t, 0)
			if err := retry.WriteRange(ctx, 0, []byte("y")); err != nil {
				t.Fatal(err)
			}
			if _, err := retry.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetryKeepsGuardUntilFirstWrite(t *testing.T) {
	ctx := t.Context()
	d := displaceDownload(t)
	guarded := d.part
	tx := d.begin(t, 0)
	if err := os.WriteFile(guarded, []byte("foreign"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := tx.WriteRange(ctx, 0, []byte("x")); !errors.Is(err, errStageDisplaced) {
		t.Fatalf("retry after protected slot reappeared = %v", err)
	}
	if _, err := os.Stat(d.part); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("retry created an unnecessary stage: %v", err)
	}
	if settled, err := tx.Retire(ctx); err != nil || settled.Kind() != transfer.FileItemBlocked {
		t.Fatalf("retire = %v, %v", settled.Kind(), err)
	}
	d.reopen(t, 1)
	start, err := d.session.BeginFile(ctx, d.file)
	settled, _ := start.ImmediateSettlement()
	if err != nil || settled.Kind() != transfer.FileItemBlocked {
		t.Fatalf("lost original guard: %v, %v", settled.Kind(), err)
	}
	if data, err := os.ReadFile(guarded); err != nil || string(data) != "foreign" {
		t.Fatalf("protected entry = %q, %v", data, err)
	}
}

func TestUnjournaledStageIsNeverAdoptedOrUnlinkedOnFreshStart(t *testing.T) {
	d := newPublicationIdentityDownload(t, 1, nil, diagnostics.Sink{})
	stale := d.part
	if err := os.WriteFile(stale, []byte("stale"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	tx := d.begin(t, 0)
	if err := tx.WriteRange(t.Context(), 0, []byte("x")); err != nil {
		t.Fatal(err)
	}
	d.reopen(t, 1)
	if _, err := d.begin(t, 1).Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(stale); err != nil || string(data) != "stale" {
		t.Fatalf("old slot = %q, %v", data, err)
	}
}

func TestFailedJournalRollbackStopsSiblingPublication(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		code  transferfault.OutputCode
	}{
		{"no space", simulatedNoSpaceError(), transferfault.OutputNoSpace},
		{"write error", errors.New("write failed"), transferfault.OutputStateIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := displaceDownload(t)
			retry := d.begin(t, 0)
			s := d.session
			const name = "sibling.bin"
			sibling := testMaterializationFile(t, s, s.intent, retrySeed+3, name, 1, d.file.ParentMaterialization().Admission())
			start, err := s.BeginFile(ctx, sibling)
			if err != nil {
				t.Fatal(err)
			}
			tx, _, ok := start.Transaction()
			if !ok {
				t.Fatal("expected sibling writer")
			}
			if err := tx.WriteRange(ctx, 0, []byte("x")); err != nil {
				t.Fatal(err)
			}
			denied := syscall.EACCES
			if runtime.GOOS == "windows" {
				const errorAccessDenied syscall.Errno = 5
				denied = errorAccessDenied
			}
			j := s.op.journal
			wrapper := &faultyJournalFile{
				base:         j.file,
				writeAtHook:  func(journalFile, []byte, int64) (int, error) { return 0, tc.cause },
				truncateHook: func(journalFile, int64) error { return denied },
			}
			j.file = wrapper
			assertPaused := func(err error) {
				t.Helper()
				diag, ok := DiagnosticFor(err)
				code, output := diag.Fault.OutputCode()
				if !ok || !output || code != tc.code || diag.Fault.Scope() != transferfault.ScopeOutputPause ||
					!errors.Is(err, errJournalTailDirty) || !errors.Is(err, tc.cause) || !errors.Is(err, denied) {
					t.Fatalf("journal failure = %v, %+v", err, diag)
				}
				if code == transferfault.OutputNoSpace && diag.NativeErrorClass != NativeErrorNoSpace {
					t.Fatalf("lost disk-full cause: %+v", diag)
				}
			}
			stream, err := diagnostics.NewStream(8, nil)
			if err != nil {
				t.Fatal(err)
			}
			d.auth.diagnostics = stream.Sink()
			assertPaused(retry.WriteRange(ctx, 0, []byte("a")))
			assertPaused(tx.WriteRange(ctx, 0, []byte("z")))
			if data, err := os.ReadFile(filepath.Join(s.op.opDir.Path(), tx.(*fileTransaction).stage.Name())); err != nil || string(data) != "x" {
				t.Fatalf("write after seal: %q, %v", data, err)
			}
			select {
			case rec := <-stream.Records():
				if rec.Payload().Get("journal_rollback_error_class").Text() != NativeErrorAccessDenied.String() {
					t.Fatalf("missing rollback failure evidence: %v", rec)
				}
			default:
				t.Fatal("missing retry failure trace")
			}
			if _, err := retry.Pause(ctx); err != nil {
				t.Fatal(err)
			}
			_, err = s.BeginFile(ctx, d.file)
			assertPaused(err)
			_, err = tx.Commit(ctx)
			assertPaused(err)
			if _, err := os.Stat(filepath.Join(s.op.resultDir.Path(), name)); !errors.Is(err, fs.ErrNotExist) || wrapper.writeCalls != 1 {
				t.Fatalf("sibling publish = %v, writes = %d", err, wrapper.writeCalls)
			}
			d.reopen(t, 1)
			d.begin(t, 0)
		})
	}
}
