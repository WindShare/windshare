//go:build unix

package statefile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadDoesNotEscalateToLockOnCommitStatError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	t.Run("inaccessible parent directory attributes error to settings path without lock", func(t *testing.T) {
		lockedDir := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(lockedDir, "config.json")
		if err := Write(t.Context(), path, []byte("settings")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

		err := Read(t.Context(), path, func(*Transaction) error {
			t.Fatal("callback ran on inaccessible parent directory")
			return nil
		})
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Read() err = %v, want permission denied", err)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Path != path {
			t.Fatalf("Read() path error = %#v, want Path=%q", pathErr, path)
		}

		if err := os.Chmod(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Stat(path + ".lock"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("failed read created lock file: %v", statErr)
		}
	})

	t.Run("inaccessible state directory neither creates lock nor blocks on held lock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := Write(t.Context(), path, []byte("settings")); err != nil {
			t.Fatal(err)
		}
		stateDir := StateDirectory(path)
		if err := os.Mkdir(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(stateDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

		commitPath := filepath.Join(stateDir, commitName)
		err := Read(t.Context(), path, func(*Transaction) error {
			t.Fatal("callback ran on inaccessible state directory")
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

		// Even when a writer holds the lock, a stat error on commit.json must fail
		// immediately instead of escalating into WithLock and waiting for the lock.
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
			t.Fatal("callback ran while lock held and state dir unreadable")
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

	t.Run("symlink loop in read-only parent directory preserves ELOOP instead of lock EACCES", func(t *testing.T) {
		roDir := filepath.Join(t.TempDir(), "readonly")
		if err := os.Mkdir(roDir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(roDir, "config.json")
		if err := Write(t.Context(), path, []byte("settings")); err != nil {
			t.Fatal(err)
		}
		stateDir := StateDirectory(path)
		if err := os.Symlink(filepath.Base(stateDir), stateDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

		commitPath := filepath.Join(stateDir, commitName)
		err := Read(t.Context(), path, func(*Transaction) error {
			t.Fatal("callback ran on state symlink loop")
			return nil
		})
		if !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("Read() err = %v, want ELOOP (must not be masked by lock creation error)", err)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Path != commitPath {
			t.Fatalf("Read() path error = %#v, want Path=%q", pathErr, commitPath)
		}
	})
}
