//go:build windows

package statefile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func denyCurrentUserAccess(t *testing.T, paths ...string) func() {
	t.Helper()
	user, err := windows.GetCurrentThreadEffectiveToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	denySD, err := windows.SecurityDescriptorFromString("D:P(D;;GA;;;" + sid + ")")
	if err != nil {
		t.Fatal(err)
	}
	denyACL, _, err := denySD.DACL()
	if err != nil {
		t.Fatal(err)
	}
	allowSD, err := windows.SecurityDescriptorFromString("D:P(A;OICI;GA;;;" + sid + ")")
	if err != nil {
		t.Fatal(err)
	}
	allowACL, _, err := allowSD.DACL()
	if err != nil {
		t.Fatal(err)
	}
	// Deny children before parents so earlier SetNamedSecurityInfo calls do not
	// block setting DACLs on nested entries; restore parents before children.
	var denied []string
	var once sync.Once
	restore := func() {
		once.Do(func() {
			for _, path := range slices.Backward(denied) {
				_ = windows.SetNamedSecurityInfo(
					path,
					windows.SE_FILE_OBJECT,
					windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
					nil, nil, allowACL, nil,
				)
			}
		})
	}
	t.Cleanup(restore)
	for _, path := range slices.Backward(paths) {
		if err := windows.SetNamedSecurityInfo(
			path,
			windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			nil, nil, denyACL, nil,
		); err != nil {
			t.Fatal(err)
		}
		denied = append(denied, path)
	}
	return restore
}

func TestReadDoesNotEscalateToLockOnWindowsCommitStatError(t *testing.T) {
	t.Run("inaccessible settings and commit attributes error to settings path without lock", func(t *testing.T) {
		lockedDir := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(lockedDir, "config.json")
		if err := Write(t.Context(), path, []byte("settings")); err != nil {
			t.Fatal(err)
		}
		stateDir := StateDirectory(path)
		commitPath := filepath.Join(stateDir, commitName)
		if err := Write(t.Context(), commitPath, []byte("[]")); err != nil {
			t.Fatal(err)
		}
		// Windows bypass-traverse privilege still resolves missing names through
		// an inaccessible parent directory, so deny the existing entries too.
		restore := denyCurrentUserAccess(t, lockedDir, path, stateDir, commitPath)

		err := Read(t.Context(), path, func(*Transaction) error {
			t.Fatal("callback ran on inaccessible settings and commit paths")
			return nil
		})
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Read() err = %v, want permission denied", err)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Path != path {
			t.Fatalf("Read() path error = %#v, want Path=%q", pathErr, path)
		}
		restore()
		if _, statErr := os.Stat(path + ".lock"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("failed read created lock file: %v", statErr)
		}
	})

	t.Run("inaccessible commit neither creates lock nor blocks on held lock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := Write(t.Context(), path, []byte("settings")); err != nil {
			t.Fatal(err)
		}
		stateDir := StateDirectory(path)
		commitPath := filepath.Join(stateDir, commitName)
		if err := Write(t.Context(), commitPath, []byte("[]")); err != nil {
			t.Fatal(err)
		}
		denyCurrentUserAccess(t, stateDir, commitPath)

		err := Read(t.Context(), path, func(*Transaction) error {
			t.Fatal("callback ran on inaccessible commit log")
			return nil
		})
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Read() err = %v, want permission denied", err)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Path != commitPath {
			t.Fatalf("Read() path error = %#v, want Path=%q", pathErr, commitPath)
		}
		if _, statErr := os.Stat(path + ".lock"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("read-only error path created lock file: %v", statErr)
		}

		locked := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- WithLock(t.Context(), path, func() error {
				close(locked)
				<-release
				return nil
			})
		}()
		<-locked
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		err = Read(ctx, path, func(*Transaction) error {
			t.Fatal("callback ran while lock held and commit log unreadable")
			return nil
		})
		close(release)
		if lockErr := <-done; lockErr != nil {
			t.Fatal(lockErr)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("contended Read() err = %v, want permission denied (not lock timeout)", err)
		}
	})

	t.Run("invalid Windows filename attributes error to settings path without lock", func(t *testing.T) {
		badPath := filepath.Join(t.TempDir(), "bad|config.json")
		err := Read(t.Context(), badPath, func(*Transaction) error {
			t.Fatal("callback ran for invalid Windows filename")
			return nil
		})
		if !errors.Is(err, windows.ERROR_INVALID_NAME) {
			t.Fatalf("Read() err = %v, want ERROR_INVALID_NAME", err)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Path != badPath {
			t.Fatalf("Read() path error = %#v, want Path=%q", pathErr, badPath)
		}
	})
}
