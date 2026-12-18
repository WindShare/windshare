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
	"github.com/windshare/windshare/osfs/internal/containerfs"
	"golang.org/x/sys/windows"
)

func TestResumeKeepsCheckpointAfterStageOpenFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want error
	}{
		{"read only", windows.ERROR_ACCESS_DENIED},
		{"in use", windows.ERROR_SHARING_VIOLATION},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := prepareRecoveryCheckpoint(t, "partial")
			var release func() error
			if tc.want == windows.ERROR_ACCESS_DENIED {
				if err := os.Chmod(d.part, 0o400); err != nil {
					t.Fatal(err)
				}
				release = func() error { return os.Chmod(d.part, privateFileMode) }
			} else {
				path, err := windows.UTF16PtrFromString(d.part)
				if err != nil {
					t.Fatal(err)
				}
				h, err := windows.CreateFile(path, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
				if err != nil {
					t.Fatal(err)
				}
				release = func() error { return windows.CloseHandle(h) }
			}

			_, err := d.session.BeginFile(t.Context(), d.file)
			if releaseErr := release(); releaseErr != nil {
				t.Fatal(releaseErr)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("stage open = %v, want %v", err, tc.want)
			}
			assertSavedRecoveryItem(t, d, RecoveryItemResumable, 1)
			d.reopen(t, recoveryFileSize)
			d.begin(t, 1)
		})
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
	dir, err := containerfs.OpenExistingContainer(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	lock, err := containerfs.AcquireLockFile(dir, filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	return run()
}
