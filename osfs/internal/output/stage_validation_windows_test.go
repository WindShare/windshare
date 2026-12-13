package output

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/fault"
	"golang.org/x/sys/windows"
)

func TestWindowsVerifiedUnlinkRejectsConcurrentDeleteAccess(t *testing.T) {
	dir, err := openDirHandle(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const name = "stage.part"
	writer, err := openChildFile(dir, name, os.O_CREATE|os.O_EXCL|os.O_RDWR, privateFileMode)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	// An existing DELETE handle could rename the entry after verification.
	// It shares all access, so only the unlinker's sharing mode can prevent this.
	other, err := ntCreateAt(dir, name, windows.DELETE|windows.SYNCHRONIZE, windows.FILE_OPEN, windowsSyncFileOpts)
	if err != nil {
		t.Fatal(err)
	}
	err = unlinkVerifiedFile(dir, name, writer)
	if closeErr := windows.CloseHandle(other); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, errStageDisplaced) {
		t.Fatalf("unlink with concurrent delete access = %v", err)
	}
	if err := unlinkVerifiedFile(dir, name, writer); err != nil {
		t.Fatalf("unlink after release = %v", err)
	}
}

func TestResumeAfterStageReadLock(t *testing.T) {
	const seed byte = 0x41
	for _, phase := range []string{"partial", "publishing"} {
		t.Run(phase, func(t *testing.T) {
			var (
				root, partPath, finalPath string
				sel                       transfer.SelectionSpec
				intent                    transfer.ReceiveIntent
				payload                   []byte
				remaining                 []content.Range
			)
			if phase == "publishing" {
				root, sel, intent, payload, partPath, finalPath = setupPendingPublication(t, seed)
			} else {
				const size, prefix = 32 << 10, 16 << 10
				payload = makePatternPayload(size, seed)
				root, sel, intent, partPath, finalPath = setupPausedPartialFile(t, seed, "partial.bin", size, []struct {
					offset uint64
					data   []byte
				}{{0, payload[:prefix]}}, true)
				remaining = []content.Range{{Offset: prefix, End: size}}
			}

			target := testID16[catalog.FileID](seed + 2)
			sibling := testID16[catalog.FileID](seed + 5)
			source := newResumeCollisionSpySource(t, intent, []spySourceFile{
				{id: target, rev: testID16[content.FileRevision](seed + 3), name: filepath.Base(finalPath), payload: payload},
				{id: sibling, rev: testID16[content.FileRevision](seed + 6), name: "sibling.bin", payload: []byte("sibling")},
			})
			run := func() transfer.JobResult {
				return runReopenedTransferJob(t, t.Context(), root, sel, intent.OperationID(), source)
			}

			blocked := runWithStageReadLock(t, partPath, run)
			if blocked.Outcome != transfer.DirectTreeOutcomePartial || len(blocked.Files) != 1 ||
				blocked.Files[0].FileID != target || blocked.Progress.FileOutcomes.DownloadedFiles != 1 {
				t.Fatalf("expected only locked file to fail: outcome=%v files=%+v counts=%+v", blocked.Outcome, blocked.Files, blocked.Progress.FileOutcomes)
			}
			failure := blocked.Files[0]
			if code, _ := failure.Fault.OutputCode(); code != fault.OutputStateIO || failure.Fault.Scope() != fault.ScopeFileLocal ||
				!errors.Is(failure.Cause, windows.ERROR_LOCK_VIOLATION) {
				t.Fatalf("unexpected lock failure: %+v", failure)
			}
			if got := source.requestedRanges(target); len(got) != 0 {
				t.Fatalf("requested ranges before verification: %v", got)
			}

			source.resetRequests()
			retried := run()
			if retried.Outcome != transfer.DirectTreeOutcomeSuccess || retried.Progress.FileOutcomes.PreviouslyPublishedFiles != 1 {
				t.Fatalf("retry outcome=%v files=%+v counts=%+v", retried.Outcome, retried.Files, retried.Progress.FileOutcomes)
			}
			if got := source.requestedRanges(target); !slices.Equal(got, remaining) {
				t.Fatalf("retry requested %v, want %v", got, remaining)
			}
			if got, err := os.ReadFile(finalPath); err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("published content mismatch: err=%v len=%d", err, len(got))
			}
		})
	}
}

// Keep delete sharing enabled so only the fingerprint read fails. A handle
// that also prevents deletion would hide accidental stage retirement.
func runWithStageReadLock(t *testing.T, path string, run func() transfer.JobResult) transfer.JobResult {
	t.Helper()
	dir, err := openDirHandle(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	f, err := openChildFile(dir, filepath.Base(path), os.O_RDWR, publicFileMode)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	unlock, err := lockFile(f)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	return run()
}
