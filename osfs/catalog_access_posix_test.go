//go:build !windows

package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/catalog"
)

func denyCatalogRead(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, info.Mode().Perm()); err != nil {
			t.Error(err)
		}
	})
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if probe, err := os.Open(path); err == nil {
		_ = probe.Close()
		t.Skip("current privileges bypass read permissions")
	} else if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read-denial fixture: %v", err)
	}
}

func TestClassifyPOSIXDirectoryScanErrors(t *testing.T) {
	for _, cause := range []error{syscall.ENOTDIR, syscall.ESTALE, syscall.ELOOP} {
		t.Run(fmt.Sprintf("stale/%v", cause), func(t *testing.T) {
			err := classifyDirectoryScanError(&fs.PathError{Op: "openat", Path: "sub", Err: cause})
			if !errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("cause %v = %v, want ErrDirectoryStale", cause, err)
			}
			failure := runDirectoryScanErrorThroughStore(t, err)
			if failure.Kind != catalog.FailureKindStale || failure.Transient {
				t.Fatalf("cause %v failure = %+v, want permanent FailureKindStale", cause, failure)
			}
		})
	}

	for _, cause := range []error{
		syscall.ETIMEDOUT,
		syscall.ECONNRESET,
		syscall.ECONNABORTED,
		syscall.ECONNREFUSED,
		syscall.EHOSTDOWN,
		syscall.EHOSTUNREACH,
		syscall.ENETDOWN,
		syscall.ENETRESET,
		syscall.ENETUNREACH,
		syscall.ENOTCONN,
		syscall.ENODEV,
		syscall.ENXIO,
		syscall.ENOLCK,
		syscall.EPIPE,
		syscall.EWOULDBLOCK,
	} {
		t.Run(fmt.Sprintf("transient/%v", cause), func(t *testing.T) {
			err := classifyDirectoryScanError(&fs.PathError{Op: "openat", Path: "sub", Err: cause})
			if errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("transient cause %v misclassified as stale: %v", cause, err)
			}
			failure := runDirectoryScanErrorThroughStore(t, err)
			if failure.Kind != catalog.FailureKindTransientIO || !failure.Transient {
				t.Fatalf("cause %v failure = %+v, want retryable FailureKindTransientIO", cause, failure)
			}
		})
	}

	for _, cause := range []error{
		syscall.ENAMETOOLONG,
		syscall.EINVAL,
		syscall.ENOTSUP,
		syscall.EOPNOTSUPP,
		syscall.ENOSYS,
		syscall.EBADF,
	} {
		t.Run(fmt.Sprintf("permanent_io/%v", cause), func(t *testing.T) {
			err := classifyDirectoryScanError(&fs.PathError{Op: "openat", Path: "sub", Err: cause})
			if errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("non-stale POSIX error %v misclassified as stale: %v", cause, err)
			}
			failure := runDirectoryScanErrorThroughStore(t, err)
			if failure.Kind != catalog.FailureKindPermanentIO || failure.Transient {
				t.Fatalf("cause %v failure = %+v, want permanent FailureKindPermanentIO", cause, failure)
			}
		})
	}
}

func TestScanDirectoryPOSIXSymlinkReplacementClassifiesAsStale(t *testing.T) {
	newFixture := func(t *testing.T) (string, string, *SelectedCatalogSource, catalog.NodeRecord) {
		t.Helper()
		base := t.TempDir()
		root := filepath.Join(base, "shared")
		outside := filepath.Join(base, "outside")
		if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(outside, "b"), 0o700); err != nil {
			t.Fatal(err)
		}
		source, err := NewSelectedCatalogSource(SelectedCatalogSourceConfig{
			Paths: []string{root}, SyntheticRoot: catalog.DirectoryID{1},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = source.Close() })
		aRecord := discoverChildDirectoryRecord(t, source, source.SelectedRoots()[0], "a")
		bRecord := discoverChildDirectoryRecord(t, source, aRecord, "b")
		return root, outside, source, bRecord
	}

	t.Run("leaf replaced by escaping symlink", func(t *testing.T) {
		root, outside, source, bRecord := newFixture(t)
		target := filepath.Join(root, "a", "b")
		if err := os.RemoveAll(target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, target); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("leaf escaping symlink err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("intermediate ancestor replaced by escaping symlink", func(t *testing.T) {
		root, outside, source, bRecord := newFixture(t)
		ancestor := filepath.Join(root, "a")
		if err := os.RemoveAll(ancestor); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, ancestor); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("ancestor escaping symlink err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("leaf replaced by symlink loop", func(t *testing.T) {
		root, _, source, bRecord := newFixture(t)
		target := filepath.Join(root, "a", "b")
		if err := os.RemoveAll(target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("b", target); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("symlink loop err = %v, want ErrDirectoryStale", err)
		}
	})
}

func TestReadDirectoryEntriesNormalizesClosedHandleToErrClosedOnPOSIX(t *testing.T) {
	root := t.TempDir()
	handle, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	_, readErr := readDirectoryEntries(handle, catalogEnumerationBatchSize)
	if !errors.Is(readErr, fs.ErrClosed) {
		t.Fatalf("readDirectoryEntries(closed) = %v, want fs.ErrClosed", readErr)
	}
	var pathErr *fs.PathError
	if !errors.As(readErr, &pathErr) || pathErr.Op != "readdirent" || pathErr.Path != handle.Name() {
		t.Fatalf("readDirectoryEntries(closed) path error = %#v, want Op=readdirent Path=%q", pathErr, handle.Name())
	}
}
