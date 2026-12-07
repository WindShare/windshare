package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"golang.org/x/sys/windows"
)

func denyCatalogRead(t *testing.T, path string) {
	t.Helper()
	security, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if security == nil {
		t.Skip("filesystem does not support access control")
	}
	original, _, err := security.DACL()
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	var pinned runtime.Pinner
	pinned.Pin(user.User.Sid)
	defer pinned.Unpin()
	// FILE_READ_DATA also denotes FILE_LIST_DIRECTORY. Metadata remains readable,
	// so the fixture exercises child-open failure instead of hiding its name.
	denied, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.FILE_READ_DATA, AccessMode: windows.DENY_ACCESS,
		Inheritance: windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
		},
	}}, original)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, original, nil); err != nil {
			t.Error(err)
		}
	})
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, denied, nil); err != nil {
		t.Fatal(err)
	}
	if probe, err := os.Open(path); err == nil {
		_ = probe.Close()
		t.Fatal("read-denial ACL did not deny read access")
	} else if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read-denial fixture: %v", err)
	}
}

func TestClassifyWindowsDirectoryScanErrors(t *testing.T) {
	for _, cause := range []error{
		windows.ERROR_FILE_NOT_FOUND,
		windows.ERROR_PATH_NOT_FOUND,
		windows.ERROR_DIRECTORY,
		windows.ERROR_REPARSE,
		windows.ERROR_REPARSE_OBJECT,
		windows.ERROR_REPARSE_POINT_ENCOUNTERED,
		windows.ERROR_INVALID_REPARSE_DATA,
		windows.ERROR_REPARSE_TAG_INVALID,
		windows.ERROR_REPARSE_TAG_MISMATCH,
		windows.ERROR_CANT_RESOLVE_FILENAME,
		syscall.ELOOP,
	} {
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
		windows.ERROR_NOT_READY,
		windows.ERROR_SEM_TIMEOUT,
		windows.ERROR_UNEXP_NET_ERR,
		windows.ERROR_BAD_NETPATH,
		windows.ERROR_BAD_NET_NAME,
		windows.ERROR_NO_NETWORK,
		windows.ERROR_NETWORK_BUSY,
		windows.ERROR_DEV_NOT_EXIST,
		windows.ERROR_NETNAME_DELETED,
		windows.ERROR_REQ_NOT_ACCEP,
		windows.ERROR_BUSY,
		windows.ERROR_GEN_FAILURE,
		windows.ERROR_OPERATION_ABORTED,
		windows.ERROR_TIMEOUT,
		windows.ERROR_NO_SYSTEM_RESOURCES,
		windows.ERROR_RETRY,
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_WRONG_DISK,
		windows.ERROR_CANT_ACCESS_FILE,
		windows.ERROR_CLOUD_FILE_NETWORK_UNAVAILABLE,
		windows.ERROR_CLOUD_FILE_PROVIDER_NOT_RUNNING,
		windows.ERROR_CLOUD_FILE_REQUEST_TIMEOUT,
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
		windows.ERROR_FILENAME_EXCED_RANGE,
		windows.ERROR_INVALID_NAME,
		windows.ERROR_INVALID_HANDLE,
		windows.ERROR_INVALID_FUNCTION,
		windows.ERROR_NOT_SUPPORTED,
		windows.ERROR_CALL_NOT_IMPLEMENTED,
		windows.ERROR_INVALID_PARAMETER,
		syscall.ENAMETOOLONG,
	} {
		t.Run(fmt.Sprintf("permanent_io/%v", cause), func(t *testing.T) {
			err := classifyDirectoryScanError(&fs.PathError{Op: "openat", Path: "sub", Err: cause})
			if errors.Is(err, catalog.ErrDirectoryStale) {
				t.Fatalf("non-stale Windows error %v misclassified as stale: %v", cause, err)
			}
			failure := runDirectoryScanErrorThroughStore(t, err)
			if failure.Kind != catalog.FailureKindPermanentIO || failure.Transient {
				t.Fatalf("cause %v failure = %+v, want permanent FailureKindPermanentIO", cause, failure)
			}
		})
	}

	t.Run("joined bad netpath and file not found stays stale", func(t *testing.T) {
		err := classifyDirectoryScanError(errors.Join(windows.ERROR_BAD_NETPATH, windows.ERROR_FILE_NOT_FOUND))
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("joined error = %v, want ErrDirectoryStale", err)
		}
		failure := runDirectoryScanErrorThroughStore(t, err)
		if failure.Kind != catalog.FailureKindStale || failure.Transient {
			t.Fatalf("failure = %+v, want permanent FailureKindStale", failure)
		}
	})
}

func TestScanDirectoryWindowsJunctionReplacementClassifiesAsStale(t *testing.T) {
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

	t.Run("leaf replaced by escaping junction", func(t *testing.T) {
		root, outside, source, bRecord := newFixture(t)
		target := filepath.Join(root, "a", "b")
		if err := os.RemoveAll(target); err != nil {
			t.Fatal(err)
		}
		createTestWindowsJunction(t, target, outside)
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("leaf escaping junction err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("intermediate ancestor replaced by escaping junction", func(t *testing.T) {
		root, outside, source, bRecord := newFixture(t)
		ancestor := filepath.Join(root, "a")
		if err := os.RemoveAll(ancestor); err != nil {
			t.Fatal(err)
		}
		createTestWindowsJunction(t, ancestor, outside)
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("ancestor escaping junction err = %v, want ErrDirectoryStale", err)
		}
	})

	t.Run("leaf replaced by junction loop", func(t *testing.T) {
		root, _, source, bRecord := newFixture(t)
		target := filepath.Join(root, "a", "b")
		peer := filepath.Join(root, "a", "loop-peer")
		if err := os.RemoveAll(target); err != nil {
			t.Fatal(err)
		}
		createTestWindowsJunction(t, target, peer)
		createTestWindowsJunction(t, peer, target)
		_, err := source.ScanDirectory(t.Context(), catalog.ScanRequest{
			Directory: bRecord, Work: &countingScanWork{}, Children: &collectingScanChildren{},
		})
		if !errors.Is(err, catalog.ErrDirectoryStale) {
			t.Fatalf("junction loop err = %v, want ErrDirectoryStale", err)
		}
	})
}
