//go:build windows

package containerfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestRetryWindowsRenameBoundedBackoffPolicy(t *testing.T) {
	openSharing := &os.PathError{Op: "open", Path: "stage", Err: windows.ERROR_SHARING_VIOLATION}
	accessDenied := windows.ERROR_ACCESS_DENIED
	exist := errors.Join(ErrNamespaceCollision, fs.ErrExist, windows.ERROR_ALREADY_EXISTS)
	unsafeDenied := errors.Join(ErrUnsafeNamespace, windows.ERROR_ACCESS_DENIED)
	unsupported := noReplaceError(windows.ERROR_NOT_SUPPORTED)
	allWaits := windowsRenameBackoff[:]

	for _, tc := range []struct {
		name      string
		results   []error
		wantErr   error
		wantWaits []time.Duration
	}{
		{name: "immediate success", results: []error{nil}},
		{name: "recovers after open sharing violation", results: []error{openSharing, nil}, wantWaits: allWaits[:1]},
		{name: "recovers after access denied", results: []error{accessDenied, nil}, wantWaits: allWaits[:1]},
		{
			name:      "recovers on final attempt",
			results:   []error{openSharing, accessDenied, openSharing, accessDenied, openSharing, accessDenied, nil},
			wantWaits: allWaits,
		},
		{
			name:      "exhausts retries",
			results:   []error{accessDenied, accessDenied, accessDenied, accessDenied, accessDenied, accessDenied, openSharing},
			wantErr:   openSharing,
			wantWaits: allWaits,
		},
		{name: "collision does not retry", results: []error{exist}, wantErr: exist},
		{name: "unsupported rename does not retry", results: []error{unsupported}, wantErr: unsupported},
		{name: "unsafe namespace does not retry", results: []error{unsafeDenied}, wantErr: unsafeDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			var waited []time.Duration
			err := retryWindowsRename(func() error {
				result := tc.results[attempts]
				attempts++
				return result
			}, func(delay time.Duration) {
				waited = append(waited, delay)
			})
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("retryWindowsRename = %v, want %v", err, tc.wantErr)
			}
			if attempts != len(tc.results) || !slices.Equal(waited, tc.wantWaits) {
				t.Fatalf("attempts=%d waits=%v, want %d and %v", attempts, waited, len(tc.results), tc.wantWaits)
			}
		})
	}
}

func TestWindowsChildOpsStayAnchoredAfterParentMovedAndReplaced(t *testing.T) {
	base := t.TempDir()
	origPath := filepath.Join(base, "target")
	movedPath := filepath.Join(base, "moved")
	if err := os.Mkdir(origPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origPath, "existing.txt"), []byte("orig"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origPath, "keep.txt"), []byte("stay"), 0o600); err != nil {
		t.Fatal(err)
	}

	dir, err := OpenExistingContainer(origPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	// Move the open directory and replace its original path with another directory.
	if err := os.Rename(origPath, movedPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(origPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origPath, "decoy.txt"), []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(origPath, "existing.txt"), []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	replacementBefore, err := os.Stat(origPath)
	if err != nil {
		t.Fatal(err)
	}

	if kind, _, err := LstatChild(dir, "decoy.txt"); err != nil || kind != EntryAbsent {
		t.Fatalf("LstatChild saw replacement decoy: kind=%v err=%v", kind, err)
	}
	if kind, size, err := LstatChild(dir, "existing.txt"); err != nil || kind != EntryRegularFile || size != 4 {
		t.Fatalf("LstatChild(existing.txt) = (%v, %d, %v), want (regular, 4, nil)", kind, size, err)
	}
	for pass := range 2 {
		names, err := ReadDirNames(dir)
		if err != nil {
			t.Fatalf("ReadDirNames pass %d: %v", pass, err)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"existing.txt", "keep.txt"}) {
			t.Fatalf("ReadDirNames pass %d = %v, want [existing.txt keep.txt]", pass, names)
		}
	}
	if exact, err := EntryMatchesSpelling(dir, "existing.txt"); err != nil || !exact {
		t.Fatalf("EntryMatchesSpelling exact = (%t, %v)", exact, err)
	}
	if exact, err := EntryMatchesSpelling(dir, "EXISTING.TXT"); err != nil || exact {
		t.Fatalf("EntryMatchesSpelling case alias = (%t, %v)", exact, err)
	}

	if err := MkdirChild(dir, "sub", publicDirMode); err != nil {
		t.Fatalf("MkdirChild(sub): %v", err)
	}
	sub, err := OpenChildDir(dir, "sub")
	if err != nil {
		t.Fatalf("OpenChildDir(sub): %v", err)
	}
	defer sub.Close()

	nested, err := OpenChildFile(sub, "nested.txt", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatalf("OpenChildFile(nested.txt): %v", err)
	}
	if _, err := nested.Write([]byte("nested-data")); err != nil {
		_ = nested.Close()
		t.Fatal(err)
	}
	if err := nested.Close(); err != nil {
		t.Fatal(err)
	}

	original, err := OpenChildFile(dir, "existing.txt", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	stage := NewStagedFile(dir, "existing.txt", original)
	if err := errors.Join(stage.Publish(sub, "published.txt"), stage.Close()); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := RemoveChild(dir, "keep.txt", false); err != nil {
		t.Fatalf("RemoveChild(keep.txt): %v", err)
	}

	targetTime := time.Unix(1_700_000_000, 123_456_700)
	if err := SetDirModifiedTime(dir, targetTime); err != nil {
		t.Fatalf("SetDirModifiedTime: %v", err)
	}

	// Verify all mutations landed in the original moved directory.
	if got, err := os.ReadFile(filepath.Join(movedPath, "sub", "nested.txt")); err != nil || string(got) != "nested-data" {
		t.Fatalf("moved nested.txt = (%q, %v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(movedPath, "sub", "published.txt")); err != nil || string(got) != "orig" {
		t.Fatalf("moved published.txt = (%q, %v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(movedPath, "keep.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("moved keep.txt survived RemoveChild: %v", err)
	}
	movedStat, err := os.Stat(movedPath)
	if err != nil || !movedStat.ModTime().Equal(targetTime) {
		t.Fatalf("moved mtime = (%v, %v), want %v", movedStat.ModTime(), err, targetTime)
	}

	// Verify the replacement directory at origPath stayed completely untouched.
	if _, err := os.Stat(filepath.Join(origPath, "sub")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replacement directory received sub: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(origPath, "existing.txt")); err != nil || string(got) != "replacement" {
		t.Fatalf("replacement existing.txt changed = (%q, %v)", got, err)
	}
	replacementAfter, err := os.Stat(origPath)
	if err != nil || !replacementAfter.ModTime().Equal(replacementBefore.ModTime()) {
		t.Fatalf("replacement mtime changed: before=%v after=%v err=%v", replacementBefore.ModTime(), replacementAfter.ModTime(), err)
	}
}

func TestWindowsHandleSafetyAndDeleteFallback(t *testing.T) {
	base := t.TempDir()
	root, err := OpenExistingContainer(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// 1. Colon names are rejected before NtCreateFile can create an NTFS alternate data stream.
	if err := validateNativeName("12:30.log"); !errors.Is(err, ErrNameRejected) {
		t.Fatalf("validateNativeName(12:30.log) = %v, want ErrNameRejected", err)
	}

	// 2. O_CREATE|O_TRUNC never truncates or follows a reparse point.
	target := filepath.Join(base, "jtarget")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	createWindowsJunction(t, filepath.Join(base, "jlink"), target)
	if f, err := OpenChildFile(root, "jlink", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644); !errors.Is(err, ErrUnsafeNamespace) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("OpenChildFile(O_TRUNC) on junction = %v, want ErrUnsafeNamespace", err)
	}

	// 3. Legacy FileDispositionInfo fallback clears read-only attribute and deletes file.
	ro, err := OpenChildFile(root, "readonly.txt", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	roPath := filepath.Join(base, "readonly.txt")
	if err := os.Chmod(roPath, 0o444); err != nil {
		t.Fatal(err)
	}
	h, err := ntCreateAt(root, "readonly.txt", windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE)
	if err != nil {
		t.Fatal(err)
	}
	fbErr := deleteOpenHandleFallback(h)
	closeErr := windows.CloseHandle(h)
	if fbErr != nil || closeErr != nil {
		t.Fatalf("deleteOpenHandleFallback = (%v, close=%v)", fbErr, closeErr)
	}
	if _, err := os.Stat(roPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("readonly.txt survived fallback delete: %v", err)
	}

	// 4. Nil Dir fails closed without panicking.
	if _, err := OpenChildDir(nil, "a"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("OpenChildDir(nil) = %v, want fs.ErrClosed", err)
	}
	if _, err := ReadDirNames(nil); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("ReadDirNames(nil) = %v, want fs.ErrClosed", err)
	}

	// 5. STATUS_DISK_QUOTA_EXCEEDED translates to NativeErrorNoSpace.
	quotaErr := ntStatusToError(windows.STATUS_DISK_QUOTA_EXCEEDED, windowsSyncFileOpts)
	if class, ok := ClassifyNativeError(quotaErr); !ok || class != NativeErrorNoSpace {
		t.Fatalf("ClassifyNativeError(STATUS_DISK_QUOTA_EXCEEDED) = (%v, %t), want NativeErrorNoSpace", class, ok)
	}
}

func TestWindowsApplyRenameInformationPolicy(t *testing.T) {
	type call struct {
		flags uint32
		class uint32
	}
	const posixReplace = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS

	t.Run("no-replace uses legacy FileRenameInformation directly", func(t *testing.T) {
		var calls []call
		err := applyRenameInformation(false, func(flags, class uint32) error {
			calls = append(calls, call{flags: flags, class: class})
			return nil
		})
		if err != nil {
			t.Fatalf("applyRenameInformation(false) = %v", err)
		}
		want := []call{{flags: 0, class: windows.FileRenameInformation}}
		if !slices.Equal(calls, want) {
			t.Fatalf("calls = %+v, want %+v", calls, want)
		}
	})

	t.Run("replace uses POSIX FileRenameInformationEx when supported", func(t *testing.T) {
		var calls []call
		err := applyRenameInformation(true, func(flags, class uint32) error {
			calls = append(calls, call{flags: flags, class: class})
			return nil
		})
		if err != nil {
			t.Fatalf("applyRenameInformation(true) = %v", err)
		}
		want := []call{{flags: posixReplace, class: windowsFileRenameInformationEx}}
		if !slices.Equal(calls, want) {
			t.Fatalf("calls = %+v, want %+v", calls, want)
		}
	})

	for _, status := range []windows.NTStatus{
		windows.STATUS_INVALID_INFO_CLASS,
		windows.STATUS_INVALID_PARAMETER,
		windows.STATUS_NOT_SUPPORTED,
		windows.STATUS_INVALID_DEVICE_REQUEST,
	} {
		t.Run("replace falls back on "+status.Error(), func(t *testing.T) {
			var calls []call
			err := applyRenameInformation(true, func(flags, class uint32) error {
				calls = append(calls, call{flags: flags, class: class})
				if class == windowsFileRenameInformationEx {
					return status
				}
				return nil
			})
			if err != nil {
				t.Fatalf("fallback returned %v, want nil", err)
			}
			want := []call{
				{flags: posixReplace, class: windowsFileRenameInformationEx},
				{flags: windows.FILE_RENAME_REPLACE_IF_EXISTS, class: windows.FileRenameInformation},
			}
			if !slices.Equal(calls, want) {
				t.Fatalf("calls = %+v, want %+v", calls, want)
			}
		})
	}

	t.Run("replace does not fall back on sharing or access denial", func(t *testing.T) {
		for _, status := range []windows.NTStatus{windows.STATUS_ACCESS_DENIED, windows.STATUS_SHARING_VIOLATION} {
			var calls []call
			err := applyRenameInformation(true, func(flags, class uint32) error {
				calls = append(calls, call{flags: flags, class: class})
				return status
			})
			if !errors.Is(err, status) {
				t.Fatalf("err = %v, want %v", err, status)
			}
			want := []call{{flags: posixReplace, class: windowsFileRenameInformationEx}}
			if !slices.Equal(calls, want) {
				t.Fatalf("calls = %+v, want %+v", calls, want)
			}
		}
	})
}

func TestWindowsRenameReplaceSucceedsWithOpenShareDeleteReader(t *testing.T) {
	base := t.TempDir()
	dir, err := OpenExistingContainer(base)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	if err := os.WriteFile(filepath.Join(base, "state.log"), []byte("old-header\n"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "state.log.compact"), []byte("new-header\n"), privateFileMode); err != nil {
		t.Fatal(err)
	}

	// Open state.log with FILE_SHARE_DELETE and keep the handle open while
	// replacing it via a single renameHandle call.
	reader, err := OpenChildFile(dir, "state.log", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	srcHandle, err := ntCreateAt(dir, "state.log.compact", windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN, windowsSyncFileOpts)
	if err != nil {
		t.Fatal(err)
	}
	renameErr := renameHandle(srcHandle, dir, "state.log", true)
	closeErr := windows.CloseHandle(srcHandle)
	if renameErr != nil || closeErr != nil {
		t.Fatalf("renameHandle with open FILE_SHARE_DELETE reader = (%v, close=%v)", renameErr, closeErr)
	}

	// The pre-existing open reader keeps reading the replaced stream while new
	// opens immediately see the compacted file.
	oldData, err := io.ReadAll(reader)
	if err != nil || string(oldData) != "old-header\n" {
		t.Fatalf("existing reader observed (%q, %v), want old-header", oldData, err)
	}
	newData, err := os.ReadFile(filepath.Join(base, "state.log"))
	if err != nil || string(newData) != "new-header\n" {
		t.Fatalf("new open observed (%q, %v), want new-header", newData, err)
	}
}

func TestWindowsRetryFileOpenBoundedPolicy(t *testing.T) {
	sharingErr := &os.PathError{Op: "openat", Path: "sample.log", Err: windows.ERROR_SHARING_VIOLATION}
	deletePendingErr := &os.PathError{Op: "openat", Path: "sample.log", Err: ntStatusToError(windows.STATUS_DELETE_PENDING, windowsSyncFileOpts)}
	permDeniedErr := &os.PathError{Op: "openat", Path: "sample.log", Err: windows.ERROR_ACCESS_DENIED}
	unsafeErr := errors.Join(ErrUnsafeNamespace, windows.ERROR_SHARING_VIOLATION)
	notExistErr := &os.PathError{Op: "openat", Path: "sample.log", Err: windows.ERROR_FILE_NOT_FOUND}

	if !errors.Is(deletePendingErr, windows.ERROR_DELETE_PENDING) || !errors.Is(deletePendingErr, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("ntStatusToError(STATUS_DELETE_PENDING) = %v, want both ERROR_DELETE_PENDING and ERROR_ACCESS_DENIED", deletePendingErr)
	}

	for _, schedule := range []struct {
		name    string
		backoff []time.Duration
	}{
		{name: "short", backoff: windowsShortOpenBackoff[:]},
		{name: "standard", backoff: windowsRenameBackoff[:]},
	} {
		t.Run(schedule.name, func(t *testing.T) {
			finalAttemptResults := make([]error, len(schedule.backoff)+1)
			exhaustedResults := make([]error, len(schedule.backoff)+1)
			for i := range schedule.backoff {
				if i%2 == 0 {
					finalAttemptResults[i] = sharingErr
					exhaustedResults[i] = sharingErr
				} else {
					finalAttemptResults[i] = deletePendingErr
					exhaustedResults[i] = deletePendingErr
				}
			}
			exhaustedResults[len(schedule.backoff)] = sharingErr

			for _, tc := range []struct {
				name      string
				results   []error
				wantErr   error
				wantWaits []time.Duration
			}{
				{name: "immediate success", results: []error{nil}},
				{name: "recovers after sharing violation", results: []error{sharingErr, nil}, wantWaits: schedule.backoff[:1]},
				{name: "recovers after delete pending", results: []error{deletePendingErr, nil}, wantWaits: schedule.backoff[:1]},
				{name: "recovers on final attempt", results: finalAttemptResults, wantWaits: schedule.backoff},
				{name: "exhausts bounded retries", results: exhaustedResults, wantErr: sharingErr, wantWaits: schedule.backoff},
				{name: "permanent access denied does not retry", results: []error{permDeniedErr}, wantErr: permDeniedErr},
				{name: "not exist does not retry", results: []error{notExistErr}, wantErr: notExistErr},
				{name: "unsafe namespace does not retry", results: []error{unsafeErr}, wantErr: unsafeErr},
			} {
				t.Run(tc.name, func(t *testing.T) {
					attempts := 0
					var waited []time.Duration
					_, err := retryWindowsFileOpen(schedule.backoff, func() (*os.File, error) {
						res := tc.results[attempts]
						attempts++
						return nil, res
					}, func(delay time.Duration) {
						waited = append(waited, delay)
					})
					if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
						t.Fatalf("retryWindowsFileOpen = %v, want %v", err, tc.wantErr)
					}
					if attempts != len(tc.results) || !slices.Equal(waited, tc.wantWaits) {
						t.Fatalf("attempts=%d waits=%v, want %d and %v", attempts, waited, len(tc.results), tc.wantWaits)
					}
				})
			}
		})
	}

	t.Run("reopen recovers after write-blocking scanner handle releases", func(t *testing.T) {
		base := t.TempDir()
		samplePath := filepath.Join(base, "sample.log")
		if err := os.WriteFile(samplePath, []byte("header\n"), privateFileMode); err != nil {
			t.Fatal(err)
		}
		dir, err := OpenExistingContainer(base)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()

		// Omit FILE_SHARE_WRITE (keeping FILE_SHARE_DELETE) to mirror an AV/indexer
		// handle that lets rename succeed while blocking the immediate O_RDWR reopen.
		encoded, err := windows.UTF16PtrFromString(samplePath)
		if err != nil {
			t.Fatal(err)
		}
		scanner, err := windows.CreateFile(
			encoded,
			windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL,
			0,
		)
		if err != nil {
			t.Fatal(err)
		}
		released := false
		releaseScanner := func() {
			if !released {
				released = true
				_ = windows.CloseHandle(scanner)
			}
		}
		t.Cleanup(releaseScanner)

		var waited []time.Duration
		reopened, err := retryWindowsFileOpen(windowsRenameBackoff[:], func() (*os.File, error) {
			return OpenChildFile(dir, "sample.log", os.O_RDWR, privateFileMode)
		}, func(delay time.Duration) {
			waited = append(waited, delay)
			releaseScanner()
		})
		if err != nil {
			t.Fatalf("retryWindowsFileOpen(O_RDWR) = %v, want nil after scanner release", err)
		}
		defer reopened.Close()
		if !slices.Equal(waited, windowsRenameBackoff[:1]) {
			t.Fatalf("waited = %v, want %v", waited, windowsRenameBackoff[:1])
		}
	})
}

func TestWindowsHandleQueryFailureDoesNotProveUnsafeEntry(t *testing.T) {
	if kind, err := windowsEntryKind(0, windows.FILE_ATTRIBUTE_NORMAL); !errors.Is(err, windows.ERROR_INVALID_HANDLE) || kind == EntryOther {
		t.Fatalf("query invalid handle = %v, %v", kind, err)
	}
	if _, err := verifyOpenHandle(0, false); !errors.Is(err, windows.ERROR_INVALID_HANDLE) || errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("verify invalid handle = %v", err)
	}
}

func TestWindowsPublicationRechecksIdentityAfterSharingViolation(t *testing.T) {
	path := t.TempDir()
	dir, err := OpenExistingContainer(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const name = "stage.part"
	original, err := OpenChildFile(dir, name, os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	stage := NewStagedFile(dir, name, original)
	part := filepath.Join(path, name)
	p, err := windows.UTF16PtrFromString(part)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if reader != windows.InvalidHandle {
			windows.CloseHandle(reader)
		}
	}()
	retried := false
	err = stage.publishWithBackoff(dir, "final", allowPublication, func(time.Duration) {
		if retried {
			t.Fatal("unexpected retry after stage replacement")
		}
		retried = true
		if err := windows.CloseHandle(reader); err != nil {
			t.Fatal(err)
		}
		reader = windows.InvalidHandle
		if err := os.Rename(part, part+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(part, []byte("replacement"), privateFileMode); err != nil {
			t.Fatal(err)
		}
	})
	if !retried || !errors.Is(err, ErrStageDisplaced) {
		t.Fatalf("retried=%v err=%v", retried, err)
	}
	if _, err := os.Stat(filepath.Join(path, "final")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected publication: %v", err)
	}
}

func TestWindowsVerifiedUnlinkRejectsConcurrentDeleteAccess(t *testing.T) {
	dir, err := openDirHandle(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const name = "stage.part"
	writer, err := OpenChildFile(dir, name, os.O_CREATE|os.O_EXCL|os.O_RDWR, privateFileMode)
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
	err = UnlinkVerifiedFile(dir, name, writer)
	if closeErr := windows.CloseHandle(other); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, ErrStageDisplaced) {
		t.Fatalf("unlink with concurrent delete access = %v", err)
	}
	if err := UnlinkVerifiedFile(dir, name, writer); err != nil {
		t.Fatalf("unlink after release = %v", err)
	}
}

func TestStablePublicationFilesystemAllowlist(t *testing.T) {
	for _, fsName := range []string{"NTFS", "ntfs", "ReFS", "REFS"} {
		if !stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be allowlisted", fsName)
		}
	}
	for _, fsName := range []string{"", "FAT32", "exFAT", "FAT", "SMB", "WebDAV", "WinFsp"} {
		if stablePublicationFilesystem(fsName) {
			t.Fatalf("expected %q to be rejected", fsName)
		}
	}
}

func TestWindowsFallbackDirIdentityRejectsAmbiguousLegacyIndex(t *testing.T) {
	for _, fsName := range []string{"ReFS", "rEfS", ""} {
		if id := windowsFallbackDirIdentity(fsName, 42); id.Kind != DirIdentityVolatile {
			t.Fatalf("trusted legacy index on %q: %+v", fsName, id)
		}
	}
	if id := windowsFallbackDirIdentity("NTFS", 0); id.Kind != DirIdentityVolatile {
		t.Fatalf("trusted empty legacy index: %+v", id)
	}
	if id := windowsFallbackDirIdentity("NTFS", 42); id != NumberedDirIdentity(42) {
		t.Fatalf("lost NTFS legacy identity: %+v", id)
	}
}

func TestWindowsRemoveEmptyChildDirRefusesJunctionAndReadOnly(t *testing.T) {
	base := t.TempDir()
	root, err := OpenExistingContainer(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	target := t.TempDir()
	junction := filepath.Join(base, "dir-junction")
	createWindowsJunction(t, junction, target)
	if err := RemoveEmptyChildDir(root, "dir-junction"); !errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("RemoveEmptyChildDir(junction) = %v, want ErrUnsafeNamespace", err)
	}
	if _, err := os.Lstat(junction); err != nil {
		t.Fatalf("junction lost: %v", err)
	}

	readonlyDir := filepath.Join(base, "readonly")
	if err := os.Mkdir(readonlyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	utf16Path, err := windows.UTF16PtrFromString(readonlyDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetFileAttributes(utf16Path, windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_READONLY); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = windows.SetFileAttributes(utf16Path, windows.FILE_ATTRIBUTE_DIRECTORY)
	})
	if err := RemoveEmptyChildDir(root, "readonly"); err == nil {
		t.Fatal("RemoveEmptyChildDir deleted a read-only directory")
	}
	if _, err := os.Lstat(readonlyDir); err != nil {
		t.Fatalf("read-only directory lost: %v", err)
	}
}

func TestRenameRechecksTaskAfterBackoff(t *testing.T) {
	sealed := errors.Join(errors.New("rollback failed"), windows.ERROR_ACCESS_DENIED)
	var stopped, inside bool
	var attempts, waits int
	err := retryAdmittedRename(func(attempt func() error) error {
		if stopped {
			return sealed
		}
		inside = true
		defer func() { inside = false }()
		return attempt()
	}, func() error {
		attempts++
		return windows.ERROR_SHARING_VIOLATION
	}, func(time.Duration) {
		if inside {
			t.Fatal("attempt held open during backoff")
		}
		waits++
		stopped = true
	})
	if !errors.Is(err, sealed) || attempts != 1 || waits != 1 {
		t.Fatalf("attempts=%d waits=%d error=%v", attempts, waits, err)
	}
}
