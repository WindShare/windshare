//go:build windows || linux || darwin

package containerfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNativeErrorVocabularyAndClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		class NativeErrorClass
		want  string
	}{
		{NativeErrorAccessDenied, "access_denied"},
		{NativeErrorSharingViolation, "sharing_violation"},
		{NativeErrorNotFound, "not_found"},
		{NativeErrorInvalidHandle, "invalid_handle"},
		{NativeErrorUnsupported, "unsupported"},
		{NativeErrorIO, "io"},
		{NativeErrorNoSpace, "no_space"},
		{NativeErrorUnknown, "unknown"},
	}
	for _, tc := range cases {
		if !tc.class.Valid() || tc.class.String() != tc.want {
			t.Fatalf("class %d = (valid=%t, str=%q), want (true, %q)", tc.class, tc.class.Valid(), tc.class.String(), tc.want)
		}
	}
	if NativeErrorClass(0).Valid() || NativeErrorClass(255).Valid() || NativeErrorClass(255).String() != "" {
		t.Fatal("invalid NativeErrorClass accepted")
	}
	if _, ok := ClassifyNativeError(nil); ok {
		t.Fatal("ClassifyNativeError(nil) matched")
	}
	if got, ok := ClassifyNativeError(fs.ErrPermission); !ok || got != NativeErrorAccessDenied {
		t.Fatalf("ClassifyNativeError(ErrPermission) = (%v, %t)", got, ok)
	}
	if got, ok := ClassifyNativeError(fs.ErrNotExist); !ok || got != NativeErrorNotFound {
		t.Fatalf("ClassifyNativeError(ErrNotExist) = (%v, %t)", got, ok)
	}
	if got, ok := ClassifyNativeError(ErrUnsupportedOutput); !ok || got != NativeErrorUnsupported {
		t.Fatalf("ClassifyNativeError(ErrUnsupportedOutput) = (%v, %t)", got, ok)
	}
	if _, ok := ClassifyNativeError(errors.New("unclassified")); ok {
		t.Fatal("ClassifyNativeError matched unknown sentinel")
	}
	if !IsInvalidPathError(ErrNameRejected) || IsInvalidPathError(fs.ErrNotExist) {
		t.Fatal("IsInvalidPathError mismatch")
	}
	if IsNotDirectoryError(fs.ErrNotExist) || IsReadOnlyFilesystemError(fs.ErrNotExist) {
		t.Fatal("IsNotDirectoryError/IsReadOnlyFilesystemError falsely matched ErrNotExist")
	}
}

func TestCapabilitiesAndNativeIdentityHelpers(t *testing.T) {
	t.Parallel()
	caps := NewCapabilities(true, "none")
	if !caps.SafePublish || caps.SafePublishReason != "none" {
		t.Fatalf("NewCapabilities(true, none) = (%t, %q)", caps.SafePublish, caps.SafePublishReason)
	}
	unsupported := NewCapabilities(false, "unsafe-publication")
	if unsupported.SafePublish || unsupported.SafePublishReason != "unsafe-publication" {
		t.Fatalf("NewCapabilities(false, ...) = (%t, %q)", unsupported.SafePublish, unsupported.SafePublishReason)
	}

	id := FormatNativeObjectID("object-1")
	if !id.Valid() {
		t.Fatalf("FormatNativeObjectID produced invalid ID: %q", id)
	}
	for _, bad := range []NativeObjectID{
		"",
		NativeObjectID("wrong-prefix:" + strings.Repeat("a", 64)),
		"native-v1:short",
		NativeObjectID("native-v1:" + strings.Repeat("z", 64)),
	} {
		if bad.Valid() {
			t.Fatalf("invalid NativeObjectID accepted: %q", bad)
		}
	}

	if zero := NumberedDirIdentity(0); zero.Kind != DirIdentityNone || zero.NativeID != "" {
		t.Fatalf("NumberedDirIdentity(0) = %+v", zero)
	}
	if num := NumberedDirIdentity(42); num.Kind != DirIdentityNativeID || !num.NativeID.Valid() {
		t.Fatalf("NumberedDirIdentity(42) = %+v", num)
	}

	for _, reserved := range []string{"CON", "con.txt", "NUL", "PRN", "AUX", "COM1", "LPT9.log"} {
		if !IsWindowsReservedDeviceName(reserved) {
			t.Fatalf("expected %q to be Windows reserved", reserved)
		}
	}
	for _, normal := range []string{"", "COM0", "LPT0", "CON1", "notes.txt", "console"} {
		if IsWindowsReservedDeviceName(normal) {
			t.Fatalf("expected %q not to be Windows reserved", normal)
		}
	}
}

func TestPrepareAndOpenContainerLifecycle(t *testing.T) {
	t.Parallel()
	base := t.TempDir()

	if _, _, err := PrepareContainer("", false); !errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("PrepareContainer(\"\") = %v, want ErrUnsafeNamespace", err)
	}
	if _, _, err := PrepareContainer(filepath.Join(base, "missing"), false); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("PrepareContainer(missing, false) = %v, want ErrNotExist", err)
	}

	filePath := filepath.Join(base, "plain.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := PrepareContainer(filePath, true); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("PrepareContainer(file) = %v, want ErrNotDirectory", err)
	}
	if _, _, err := PrepareContainer(filepath.Join(filePath, "child"), true); !errors.Is(err, ErrNotDirectory) && !IsNotDirectoryError(err) {
		t.Fatalf("PrepareContainer(file/child) = %v, want not-a-directory error", err)
	}

	// Existing directory binds immediately.
	dir, pending, err := PrepareContainer(base, true)
	if err != nil || pending != nil || dir == nil {
		t.Fatalf("PrepareContainer(existing) = (%v, %v, %v)", dir, pending, err)
	}
	if dir.Path() == "" {
		t.Fatal("Dir.Path() is empty")
	}
	if _, err := dir.ModTime(); err != nil {
		t.Fatalf("Dir.ModTime: %v", err)
	}
	_ = dir.FileNumber()
	if _, err := DirPersistentIdentity(dir); err != nil {
		t.Fatalf("DirPersistentIdentity: %v", err)
	}
	if err := dir.Close(); err != nil {
		t.Fatalf("Dir.Close: %v", err)
	}
	if err := dir.Close(); err != nil {
		t.Fatalf("second Dir.Close: %v", err)
	}

	// Missing directory with create=true returns DeferredTarget without creating it.
	deferredPath := filepath.Join(base, "deferred", "nested")
	dir, pending, err = PrepareContainer(deferredPath, true)
	if err != nil || dir != nil || pending == nil {
		t.Fatalf("PrepareContainer(deferred) = (%v, %v, %v)", dir, pending, err)
	}
	if pending.TargetPath() != deferredPath {
		t.Fatalf("TargetPath() = %q, want %q", pending.TargetPath(), deferredPath)
	}
	if probed, found, err := pending.ProbeExisting(); err != nil || found || probed != nil {
		t.Fatalf("ProbeExisting(absent) = (%v, %t, %v)", probed, found, err)
	}

	matDir, created, err := pending.Materialize()
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	if len(created) != 2 {
		t.Fatalf("created = %v, want 2 dirs", created)
	}
	if err := matDir.Close(); err != nil {
		t.Fatal(err)
	}
	probed, found, err := pending.ProbeExisting()
	if err != nil || !found || probed == nil {
		t.Fatalf("ProbeExisting(after materialize) = (%v, %t, %v)", probed, found, err)
	}
	if err := probed.Close(); err != nil {
		t.Fatal(err)
	}

	RemoveEmptyCreatedDirs(created)
	if _, err := os.Lstat(filepath.Join(base, "deferred")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RemoveEmptyCreatedDirs left directory: %v", err)
	}
}

func TestContainerChildOpsStagedFileProbeAndLocks(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root, err := OpenExistingContainer(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// ProbeDestination certifies a normal local temp dir and leaves no probe dir.
	caps, err := ProbeDestination(root)
	if err != nil || !caps.SafePublish || caps.SafePublishReason != "none" {
		t.Fatalf("ProbeDestination = (%+v, %v)", caps, err)
	}

	// Reject invalid child names.
	for _, bad := range []string{"", ".", "..", "a/b", "a\x00b"} {
		if err := MkdirChild(root, bad, publicDirMode); !errors.Is(err, ErrUnsafeNamespace) {
			t.Fatalf("MkdirChild(%q) = %v, want ErrUnsafeNamespace", bad, err)
		}
	}

	// Directory and file handle ops + ReadDirNames + journal replacement + SyncDir + timestamps.
	if err := MkdirChild(root, "sub", privateDirMode); err != nil {
		t.Fatal(err)
	}
	sub, err := OpenChildDir(root, "sub")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	kind, _, err := LstatChild(root, "sub")
	if err != nil || kind != EntryDirectory {
		t.Fatalf("LstatChild(sub) = (%v, %v)", kind, err)
	}
	kind, _, err = LstatChild(root, "absent")
	if err != nil || kind != EntryAbsent {
		t.Fatalf("LstatChild(absent) = (%v, %v)", kind, err)
	}

	f, err := OpenChildFileRetry(sub, "a.tmp", os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode, OpenRetryShort)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("hello")); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if _, err := NativePublicationIdentity(f); err != nil {
		_ = f.Close()
		t.Fatalf("NativePublicationIdentity: %v", err)
	}
	when := time.Date(2024, time.May, 1, 12, 0, 0, 0, time.UTC)
	if err := SetFileModifiedTime(f, when); err != nil {
		_ = f.Close()
		t.Fatalf("SetFileModifiedTime: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := SetDirModifiedTime(sub, when); err != nil {
		t.Fatalf("SetDirModifiedTime: %v", err)
	}
	from, err := OpenChildFile(sub, "a.tmp", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	to, err := OpenChildFile(sub, "b.txt", os.O_CREATE|os.O_EXCL|os.O_RDWR, privateFileMode)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := to.Stat()
	if err = errors.Join(err, to.Close()); err != nil {
		t.Fatal(err)
	}
	replacement := NewStagedFile(sub, "a.tmp", from)
	if err := errors.Join(replacement.Replace("b.txt", expected), replacement.Close()); err != nil {
		t.Fatal(err)
	}
	kind, size, err := LstatChild(sub, "b.txt")
	if err != nil || kind != EntryRegularFile || size != 5 {
		t.Fatalf("LstatChild(b.txt) = (%v, %d, %v)", kind, size, err)
	}
	names, err := ReadDirNames(sub)
	if err != nil || !slices.Equal(names, []string{"b.txt"}) {
		t.Fatalf("ReadDirNames = (%v, %v)", names, err)
	}
	if err := sub.Sync(); err != nil {
		t.Fatalf("Dir.Sync: %v", err)
	}
	if err := RemoveChild(sub, "b.txt", false); err != nil {
		t.Fatalf("RemoveChild(file): %v", err)
	}

	// StagedFile lifecycle: Exclusive create -> WriteAt -> Publish -> collision -> AbortCreation -> Retire.
	stage := NewStagedFile(sub, "dl.part", nil)
	if stage.Closed() || stage.Dir() != sub || stage.Name() != "dl.part" || stage.File() != nil {
		t.Fatal("unexpected initial StagedFile state")
	}
	if err := stage.WriteAt([]byte("payload"), 0); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("write without an admitted writer = %v", err)
	}
	if err := stage.EnsureWriter(privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := stage.WriteAt([]byte("payload"), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if stage.Closed() || stage.File() == nil {
		t.Fatal("StagedFile writer not open after WriteAt")
	}
	if err := stage.Publish(sub, "final.bin"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := stage.Close(); err != nil {
		t.Fatalf("Close after Publish: %v", err)
	}
	if !stage.Closed() {
		t.Fatal("StagedFile not closed after Close")
	}

	collide := NewStagedFile(sub, "dl2.part", nil)
	if err := collide.EnsureWriter(privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := collide.Publish(sub, "final.bin"); !errors.Is(err, ErrNamespaceCollision) && !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Publish over existing = %v, want collision", err)
	}
	if err := collide.Retire(); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if err := collide.Close(); err != nil {
		t.Fatal(err)
	}

	// An unopened slot grants no permission to remove a file.
	if err := os.WriteFile(filepath.Join(sub.Path(), "occupied.part"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	pendingStage := NewStagedFile(sub, "occupied.part", nil)
	if err := pendingStage.Retire(); !errors.Is(err, ErrStageDisplaced) {
		t.Fatalf("pending Retire on occupied = %v, want ErrStageDisplaced", err)
	}
	if err := pendingStage.AbortCreation(); err != nil {
		t.Fatalf("pending AbortCreation: %v", err)
	}

	abortStage := NewStagedFile(sub, "abort.part", nil)
	if err := abortStage.EnsureWriter(privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := abortStage.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if err := abortStage.AbortCreation(); err != nil {
		t.Fatalf("AbortCreation: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(sub.Path(), "abort.part")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("AbortCreation left file: %v", err)
	}

	// DirLock and FileLock contention.
	var nilDirLock *DirLock
	if err := nilDirLock.Close(); err != nil {
		t.Fatal(err)
	}
	var nilFileLock *FileLock
	if err := nilFileLock.Close(); err != nil {
		t.Fatal(err)
	}
	dirLock, err := AcquireDirLock(root)
	if err != nil {
		t.Fatalf("AcquireDirLock: %v", err)
	}
	if err := dirLock.Close(); err != nil {
		t.Fatalf("DirLock.Close: %v", err)
	}

	if _, err := AcquireLockFile(sub, "missing.lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("AcquireLockFile(existingOnly on missing) = %v, want ErrNotExist", err)
	}
	fileLock, err := CreateLockFile(sub, "task.lock", []byte("owner"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLockFile(sub, "task.lock"); !errors.Is(err, ErrNamespaceLockBusy) {
		t.Fatalf("contending AcquireLockFile = %v, want ErrNamespaceLockBusy", err)
	}
	if err := fileLock.Close(); err != nil {
		t.Fatalf("FileLock.Close: %v", err)
	}
	reLock, err := AcquireLockFile(sub, "task.lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := reLock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveEmptyChildDirOnlyRemovesEmptyRealDirectories(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root, err := OpenExistingContainer(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	emptyPath := filepath.Join(base, "empty")
	if err := os.Mkdir(emptyPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RemoveEmptyChildDir(root, "empty"); err != nil {
		t.Fatalf("RemoveEmptyChildDir(empty) = %v", err)
	}
	if _, err := os.Lstat(emptyPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("empty dir survived RemoveEmptyChildDir: %v", err)
	}

	nonEmpty := filepath.Join(base, "non-empty")
	if err := os.Mkdir(nonEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	fileInDir := filepath.Join(nonEmpty, "keep.txt")
	if err := os.WriteFile(fileInDir, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveEmptyChildDir(root, "non-empty"); err == nil {
		t.Fatal("RemoveEmptyChildDir removed non-empty directory")
	}
	if _, err := os.Lstat(fileInDir); err != nil {
		t.Fatalf("file inside non-empty dir lost: %v", err)
	}

	plain := filepath.Join(base, "plain.txt")
	if err := os.WriteFile(plain, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveEmptyChildDir(root, "plain.txt"); err == nil {
		t.Fatal("RemoveEmptyChildDir removed regular file")
	}
	if _, err := os.Lstat(plain); err != nil {
		t.Fatalf("regular file lost: %v", err)
	}

	outside := t.TempDir()
	link := filepath.Join(base, "dir-link")
	if err := os.Symlink(outside, link); err == nil {
		if err := RemoveEmptyChildDir(root, "dir-link"); err == nil {
			t.Fatal("RemoveEmptyChildDir removed symlink")
		}
		if _, err := os.Lstat(link); err != nil {
			t.Fatalf("symlink lost: %v", err)
		}
		if _, err := os.Stat(outside); err != nil {
			t.Fatalf("symlink target lost: %v", err)
		}
	}
}
