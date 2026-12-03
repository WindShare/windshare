//go:build unix

package statefile

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

func TestOpenRegularUnixFIFOSymlinkAndBlockingMode(t *testing.T) {
	t.Run("settings FIFO and symlink to FIFO fail fast with ErrNotRegularFile", func(t *testing.T) {
		dir := t.TempDir()
		fifoPath := filepath.Join(dir, "config.json")
		if err := unix.Mkfifo(fifoPath, privateFileMode); err != nil {
			t.Fatal(err)
		}
		linkToFIFO := filepath.Join(dir, "link-config.json")
		if err := os.Symlink(fifoPath, linkToFIFO); err != nil {
			t.Fatal(err)
		}

		for _, target := range []string{fifoPath, linkToFIFO} {
			_, err := ReadSettings(t.Context(), target)
			if !errors.Is(err, ErrNotRegularFile) {
				t.Fatalf("ReadSettings(%q) err = %v, want ErrNotRegularFile", target, err)
			}
			pathErr, ok := errors.AsType[*fs.PathError](err)
			if !ok || pathErr.Path != target {
				t.Fatalf("ReadSettings(%q) path error = %#v, want Path=%q", target, pathErr, target)
			}
		}
	})

	t.Run("commit FIFO fails fast with ErrCorruptCommit and releases lock", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := Write(t.Context(), path, []byte("original")); err != nil {
			t.Fatal(err)
		}
		stateDir := StateDirectory(path)
		if err := os.MkdirAll(stateDir, privateDirectoryMode); err != nil {
			t.Fatal(err)
		}
		commitPath := filepath.Join(stateDir, commitName)
		if err := unix.Mkfifo(commitPath, privateFileMode); err != nil {
			t.Fatal(err)
		}

		_, err := ReadSettings(t.Context(), path)
		if !errors.Is(err, ErrCorruptCommit) {
			t.Fatalf("ReadSettings() on FIFO commit err = %v, want ErrCorruptCommit", err)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Path != commitPath {
			t.Fatalf("ReadSettings() path error = %#v, want Path=%q", pathErr, commitPath)
		}

		err = Transact(t.Context(), path, func(*Transaction) error {
			t.Fatal("callback ran on FIFO commit log")
			return nil
		})
		if !errors.Is(err, ErrCorruptCommit) {
			t.Fatalf("Transact() on FIFO commit err = %v, want ErrCorruptCommit", err)
		}

		// Confirm WithLock was cleanly released after FIFO commit rejection.
		lockCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := WithLock(lockCtx, path, func() error { return nil }); err != nil {
			t.Fatalf("WithLock after FIFO commit failure = %v, want nil", err)
		}
	})

	t.Run("sidecar record FIFO fails fast with ErrNotRegularFile", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := Write(t.Context(), path, []byte("original")); err != nil {
			t.Fatal(err)
		}
		setupDir := filepath.Join(StateDirectory(path), "setup")
		if err := os.MkdirAll(setupDir, privateDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(StateDirectory(path), CommunityEligibility), privateFileMode); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(filepath.Join(setupDir, "op.json"), privateFileMode); err != nil {
			t.Fatal(err)
		}

		err := Read(t.Context(), path, func(tx *Transaction) error {
			for _, name := range []string{CommunityEligibility, "setup/op.json"} {
				if _, readErr := tx.Read(name); !errors.Is(readErr, ErrNotRegularFile) {
					t.Fatalf("tx.Read(%q) err = %v, want ErrNotRegularFile", name, readErr)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("symlink to regular settings stays readable and restores blocking mode", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.json")
		if err := os.WriteFile(target, []byte("from-symlink"), privateFileMode); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "config.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		data, err := ReadSettings(t.Context(), link)
		if err != nil || string(data) != "from-symlink" {
			t.Fatalf("ReadSettings(symlink) = (%q, %v), want from-symlink", data, err)
		}

		file, err := OpenRegular(link)
		if err != nil {
			t.Fatalf("OpenRegular(symlink) err = %v", err)
		}
		defer file.Close()
		gotFlags, fcntlErr := unix.FcntlInt(file.Fd(), unix.F_GETFL, 0)
		runtime.KeepAlive(file)
		if fcntlErr != nil {
			t.Fatalf("F_GETFL err = %v", fcntlErr)
		}
		if gotFlags&unix.O_NONBLOCK != 0 {
			t.Fatalf("OpenRegular left O_NONBLOCK set (flags=0x%x)", gotFlags)
		}
		readBack, err := io.ReadAll(file)
		if err != nil || string(readBack) != "from-symlink" {
			t.Fatalf("ReadAll(OpenRegular) = (%q, %v), want from-symlink", readBack, err)
		}
	})
}

func TestOpenRegularUnixRetriesEINTRAndFailsClosed(t *testing.T) {
	t.Run("retries EINTR on open and fstat", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte("retried"), privateFileMode); err != nil {
			t.Fatal(err)
		}
		openCalls, fstatCalls := 0, 0
		ops := defaultUnixRegularOpenOps
		ops.open = func(p string, flags int, mode uint32) (int, error) {
			openCalls++
			if openCalls == 1 {
				return -1, unix.EINTR
			}
			return unix.Open(p, flags, mode)
		}
		ops.fstat = func(fd int, st *unix.Stat_t) error {
			fstatCalls++
			if fstatCalls == 1 {
				return unix.EINTR
			}
			return unix.Fstat(fd, st)
		}

		file, err := openRegularUnix(path, ops)
		if err != nil {
			t.Fatalf("openRegularUnix() err = %v, want nil", err)
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || string(data) != "retried" {
			t.Fatalf("ReadAll() = (%q, %v), want retried", data, err)
		}
		if openCalls != 2 || fstatCalls != 2 {
			t.Fatalf("openCalls=%d fstatCalls=%d, want 2 and 2", openCalls, fstatCalls)
		}
	})

	t.Run("fstat error closes fd and returns PathError", func(t *testing.T) {
		closedFD := -1
		ops := unixRegularOpenOps{
			open: func(string, int, uint32) (int, error) { return 42, nil },
			fstat: func(int, *unix.Stat_t) error {
				return unix.EIO
			},
			setNonblock: func(int, bool) error {
				t.Fatal("setNonblock called after fstat failure")
				return nil
			},
			closeFD: func(fd int) error {
				closedFD = fd
				return nil
			},
		}

		file, err := openRegularUnix("/tmp/commit.json", ops)
		if file != nil {
			t.Fatal("expected nil file on fstat failure")
		}
		if closedFD != 42 {
			t.Fatalf("closedFD = %d, want 42", closedFD)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Op != "stat" || pathErr.Path != "/tmp/commit.json" || !errors.Is(err, unix.EIO) {
			t.Fatalf("err = %#v, want stat PathError wrapping EIO", err)
		}
	})

	t.Run("setNonblock error closes fd and returns PathError", func(t *testing.T) {
		closedFD := -1
		ops := unixRegularOpenOps{
			open: func(string, int, uint32) (int, error) { return 43, nil },
			fstat: func(_ int, st *unix.Stat_t) error {
				st.Mode = unix.S_IFREG | 0o600
				return nil
			},
			setNonblock: func(int, bool) error { return unix.EINVAL },
			closeFD: func(fd int) error {
				closedFD = fd
				return nil
			},
		}

		file, err := openRegularUnix("/tmp/config.json", ops)
		if file != nil {
			t.Fatal("expected nil file on fcntl failure")
		}
		if closedFD != 43 {
			t.Fatalf("closedFD = %d, want 43", closedFD)
		}
		pathErr, ok := errors.AsType[*fs.PathError](err)
		if !ok || pathErr.Op != "fcntl" || pathErr.Path != "/tmp/config.json" || !errors.Is(err, unix.EINVAL) {
			t.Fatalf("err = %#v, want fcntl PathError wrapping EINVAL", err)
		}
	})
}
