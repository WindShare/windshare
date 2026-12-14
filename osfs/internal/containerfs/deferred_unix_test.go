//go:build linux || darwin

package containerfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenChildFileRejectsNonRegularWithoutBlockingAndRestoresBlockingMode(t *testing.T) {
	dirPath := t.TempDir()
	root, err := OpenExistingContainer(dirPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := unix.Mkfifo(filepath.Join(dirPath, "pipe"), uint32(privateFileMode)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dirPath, "subdir"), privateDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, "target.txt"), []byte("ok"), privateFileMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target.txt", filepath.Join(dirPath, "link")); err != nil {
		t.Fatal(err)
	}

	nonRegularCases := []struct {
		name  string
		entry string
		flags int
	}{
		{name: "fifo rdonly", entry: "pipe", flags: os.O_RDONLY},
		{name: "fifo wronly", entry: "pipe", flags: os.O_WRONLY},
		{name: "fifo rdwr", entry: "pipe", flags: os.O_RDWR},
		{name: "fifo rdwr trunc", entry: "pipe", flags: os.O_RDWR | os.O_CREATE | os.O_TRUNC},
		{name: "dir rdonly", entry: "subdir", flags: os.O_RDONLY},
		{name: "dir rdwr", entry: "subdir", flags: os.O_RDWR},
		{name: "symlink rdonly", entry: "link", flags: os.O_RDONLY},
	}
	for _, tc := range nonRegularCases {
		t.Run(tc.name, func(t *testing.T) {
			f, openErr := OpenChildFile(root, tc.entry, tc.flags, privateFileMode)
			if f != nil {
				_ = f.Close()
			}
			if !errors.Is(openErr, ErrUnsafeNamespace) {
				t.Fatalf("OpenChildFile(%q, 0x%x) = %v, want ErrUnsafeNamespace", tc.entry, tc.flags, openErr)
			}
		})
	}

	regularCases := []struct {
		name         string
		entry        string
		flags        int
		wantNonblock bool
	}{
		{name: "exclusive create", entry: "fresh.part", flags: os.O_RDWR | os.O_CREATE | os.O_EXCL, wantNonblock: false},
		{name: "existing rdonly", entry: "target.txt", flags: os.O_RDONLY, wantNonblock: false},
		{name: "existing rdwr", entry: "target.txt", flags: os.O_RDWR, wantNonblock: false},
		{name: "caller nonblock preserved", entry: "target.txt", flags: os.O_RDONLY | unix.O_NONBLOCK, wantNonblock: true},
	}
	for _, tc := range regularCases {
		t.Run(tc.name, func(t *testing.T) {
			f, openErr := OpenChildFile(root, tc.entry, tc.flags, privateFileMode)
			if openErr != nil {
				t.Fatalf("OpenChildFile(%q, 0x%x) failed: %v", tc.entry, tc.flags, openErr)
			}
			defer f.Close()

			gotFlags, fcntlErr := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
			runtime.KeepAlive(f)
			if fcntlErr != nil {
				t.Fatalf("F_GETFL(%q): %v", tc.entry, fcntlErr)
			}
			gotNonblock := gotFlags&unix.O_NONBLOCK != 0
			if gotNonblock != tc.wantNonblock {
				t.Fatalf("O_NONBLOCK for %q = %v (flags=0x%x), want %v", tc.entry, gotNonblock, gotFlags, tc.wantNonblock)
			}
		})
	}
}

func TestUnixDeferredRollbackPreservesSymlinkReplacement(t *testing.T) {
	t.Parallel()

	replaceWithSymlink := func(t *testing.T, base, dirPath, target string) {
		t.Helper()
		displaced := filepath.Join(base, "displaced-"+filepath.Base(dirPath))
		if err := os.Rename(dirPath, displaced); err != nil {
			t.Fatalf("rename %q aside: %v", dirPath, err)
		}
		if err := os.Symlink(target, dirPath); err != nil {
			t.Fatalf("symlink %q -> %q: %v", dirPath, target, err)
		}
	}
	requireSymlinkAndTarget := func(t *testing.T, linkPath, target string) {
		t.Helper()
		info, err := os.Lstat(linkPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s: want symlink preserved, got info=%v err=%v", linkPath, info, err)
		}
		requireDirectory(t, target)
	}

	t.Run("subsequent segment mkdir failure", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		missingTarget := filepath.Join(base, "dangling-target")
		root := filepath.Join(base, "n", "a", "b")
		_, pending, err := PrepareContainer(root, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		mid := filepath.Join(base, "n", "a")
		leaf := filepath.Join(mid, "b")
		dir, _, matErr := pending.materializeWith(func(path string) (bool, error) {
			if path == leaf {
				replaceWithSymlink(t, base, mid, missingTarget)
			}
			return ensureDeferredSegmentDir(path)
		}, openDirHandle)
		if dir != nil {
			_ = dir.Close()
		}
		if matErr == nil {
			t.Fatal("expected subsequent segment mkdir to fail after intermediate symlink replacement")
		}
		info, statErr := os.Lstat(mid)
		if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s: want dangling symlink preserved, got info=%v err=%v", mid, info, statErr)
		}
		requireDirectory(t, filepath.Join(base, "n"))
	})

	t.Run("openDirHandle failure", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		target := filepath.Join(base, "external-empty")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "n", "a")
		_, pending, err := PrepareContainer(root, true)
		if err != nil || pending == nil {
			t.Fatalf("PrepareContainer = (%v, %v)", pending, err)
		}
		dir, _, matErr := pending.materializeWith(ensureDeferredSegmentDir, func(path string) (*Dir, error) {
			replaceWithSymlink(t, base, path, target)
			return openDirHandle(path)
		})
		if dir != nil {
			_ = dir.Close()
		}
		if matErr == nil || !errors.Is(matErr, ErrDestinationChanged) || IsNotDirectoryError(matErr) {
			t.Fatalf("materializeWith after leaf became symlink = %v, want ErrDestinationChanged without ENOTDIR", matErr)
		}
		requireSymlinkAndTarget(t, root, target)
		requireDirectory(t, filepath.Join(base, "n"))
	})
}

func TestUnixFileQueryFailureDoesNotProveUnsafeEntry(t *testing.T) {
	if err := inspectOpenFile(-1, "closed"); !errors.Is(err, unix.EBADF) || errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("inspect invalid descriptor = %v", err)
	}
}

func TestUnixPublicationChecksDestinationAfterRename(t *testing.T) {
	path := t.TempDir()
	dir, err := OpenExistingContainer(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const name = "stage.part"
	f, err := OpenChildFile(dir, name, os.O_RDWR|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stage := NewStagedFile(dir, name, f)
	final := filepath.Join(path, "final")
	err = stage.publishWithRename(dir, "final", func(from int, old string, to int, newName string) error {
		if err := renameNoReplace(from, old, to, newName); err != nil {
			return err
		}
		if err := os.Rename(final, final+".moved"); err != nil {
			return err
		}
		return os.WriteFile(final, []byte("replacement"), privateFileMode)
	})
	if !errors.Is(err, ErrPublicationUnverified) {
		t.Fatalf("post-rename identity mismatch: %v", err)
	}
	if data, err := os.ReadFile(final); err != nil || string(data) != "replacement" {
		t.Fatalf("replacement changed: %q, %v", data, err)
	}
}

func TestUnixPlatformErrorClassificationAndSymlinkRejection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want NativeErrorClass
	}{
		{unix.EACCES, NativeErrorAccessDenied},
		{unix.EPERM, NativeErrorAccessDenied},
		{unix.ENOENT, NativeErrorNotFound},
		{unix.EBADF, NativeErrorInvalidHandle},
		{unix.ENOSYS, NativeErrorUnsupported},
		{unix.EOPNOTSUPP, NativeErrorUnsupported},
		{unix.EIO, NativeErrorIO},
		{unix.ESTALE, NativeErrorIO},
		{unix.ENOSPC, NativeErrorNoSpace},
		{unix.EDQUOT, NativeErrorNoSpace},
	} {
		if got, ok := ClassifyNativeError(tc.err); !ok || got != tc.want {
			t.Fatalf("ClassifyNativeError(%v) = (%v, %t), want (%v, true)", tc.err, got, ok, tc.want)
		}
	}
	if !IsNotDirectoryError(unix.ENOTDIR) {
		t.Fatal("IsNotDirectoryError(ENOTDIR) = false")
	}
	if !IsReadOnlyFilesystemError(unix.EROFS) {
		t.Fatal("IsReadOnlyFilesystemError(EROFS) = false")
	}
	if !IsInvalidPathError(unix.ENAMETOOLONG) {
		t.Fatal("IsInvalidPathError(ENAMETOOLONG) = false")
	}

	base := t.TempDir()
	root, err := OpenExistingContainer(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	target := filepath.Join(base, "real.txt")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(base, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if kind, _, err := LstatChild(root, "link.txt"); err != nil || kind != EntryOther {
		t.Fatalf("LstatChild(symlink) = (%v, %v), want EntryOther", kind, err)
	}
	if _, err := OpenChildFile(root, "link.txt", os.O_RDONLY, 0); !errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("OpenChildFile(symlink) = %v, want ErrUnsafeNamespace", err)
	}
	if _, err := OpenChildDir(root, "link.txt"); !errors.Is(err, ErrUnsafeNamespace) {
		t.Fatalf("OpenChildDir(symlink) = %v, want ErrUnsafeNamespace", err)
	}
	realDir := filepath.Join(base, "realdir")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "linkdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	resolved, err := OpenExistingContainer(linkDir)
	if err != nil {
		t.Fatalf("OpenExistingContainer(symlink dir): %v", err)
	}
	_ = resolved.Close()
}
