//go:build windows

package containerfs

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/windshare/windshare/osfs/internal/linkresolve"
	"golang.org/x/sys/windows"
)

const (
	windowsDirLockPrefix        = `Local\windshare-output-dir-`
	windowsDirLockPathHashBytes = 16

	windowsTicksPerSecond           = int64(10_000_000)
	windowsNanosPerTick             = int64(100)
	windowsFiletimeEpochUnixSeconds = int64(-11_644_473_600) // 1601-01-01T00:00:00Z
	windowsFiletimeMaxUnixSeconds   = math.MaxInt64/windowsTicksPerSecond + windowsFiletimeEpochUnixSeconds
	windowsFiletimeMaxSubsecTicks   = math.MaxInt64 % windowsTicksPerSecond
)

// timeToWindowsFiletime converts t to a strictly positive signed FILETIME
// without using time.Time.UnixNano (which silently wraps outside 1678-2262).
// Zero is rejected because SetFileTime treats it as "leave unchanged", and
// values above math.MaxInt64 are rejected because NT treats negative file times
// as control sentinels or invalid parameters.
func timeToWindowsFiletime(t time.Time) (windows.Filetime, error) {
	sec := t.Unix()
	subsecTicks := int64(t.Nanosecond()) / windowsNanosPerTick
	if sec < windowsFiletimeEpochUnixSeconds || sec > windowsFiletimeMaxUnixSeconds {
		return windows.Filetime{}, windows.ERROR_INVALID_PARAMETER
	}
	if sec == windowsFiletimeMaxUnixSeconds && subsecTicks > windowsFiletimeMaxSubsecTicks {
		return windows.Filetime{}, windows.ERROR_INVALID_PARAMETER
	}
	ticks := (sec-windowsFiletimeEpochUnixSeconds)*windowsTicksPerSecond + subsecTicks
	if ticks <= 0 {
		return windows.Filetime{}, windows.ERROR_INVALID_PARAMETER
	}
	return windows.Filetime{
		LowDateTime:  uint32(ticks),
		HighDateTime: uint32(ticks >> 32),
	}, nil
}

func SetFileModifiedTime(handle *os.File, t time.Time) error {
	if handle == nil {
		return fs.ErrClosed
	}
	stamp, err := timeToWindowsFiletime(t)
	if err != nil {
		return err
	}
	err = windows.SetFileTime(windows.Handle(handle.Fd()), nil, nil, &stamp)
	runtime.KeepAlive(handle)
	return err
}

func SetDirModifiedTime(d *Dir, t time.Time) error {
	stamp, err := timeToWindowsFiletime(t)
	if err != nil {
		return err
	}
	h, err := ntCreateAt(d, "", windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, windowsSyncDirOpts)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.SetFileTime(h, nil, nil, &stamp)
}

func windowsDirLockName(root *Dir) (string, error) {
	id, err := windowsHandleIdentity(windows.Handle(root.handle.Fd()))
	runtime.KeepAlive(root.handle)
	if err != nil {
		return "", err
	}
	if id.valid {
		return fmt.Sprintf("%s%08x-%08x%08x", windowsDirLockPrefix, id.volumeSerial, id.fileIndexHigh, id.fileIndexLow), nil
	}
	// Fallback for virtual filesystems that report zero volume and file indices.
	finalPath, err := linkresolve.WindowsFinalPathByHandle(windows.Handle(root.handle.Fd()))
	runtime.KeepAlive(root.handle)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strings.ToUpper(finalPath)))
	return windowsDirLockPrefix + "p-" + hex.EncodeToString(sum[:windowsDirLockPathHashBytes]), nil
}

func AcquireDirLock(root *Dir) (*DirLock, error) {
	if root == nil || root.handle == nil {
		return nil, fs.ErrClosed
	}
	name, err := windowsDirLockName(root)
	if err != nil {
		return nil, err
	}
	encoded, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	// Windows cannot LockFileEx a directory handle; a kernel named mutex keyed
	// by container identity keeps .windshare-tmp free of lock files and is
	// automatically destroyed when the last handle closes. Pin the goroutine to
	// its OS thread because Windows mutexes have OS-thread ownership semantics.
	runtime.LockOSThread()
	handle, err := windows.CreateMutex(nil, false, encoded)
	if handle == 0 || (err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS)) {
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
		runtime.UnlockOSThread()
		return nil, err
	}
	waitStatus, err := windows.WaitForSingleObject(handle, windows.INFINITE)
	if err != nil {
		_ = windows.CloseHandle(handle)
		runtime.UnlockOSThread()
		return nil, err
	}
	// WAIT_ABANDONED means the previous owner crashed without releasing the
	// mutex; Windows still transfers ownership to this caller.
	if waitStatus != windows.WAIT_OBJECT_0 && waitStatus != windows.WAIT_ABANDONED {
		_ = windows.CloseHandle(handle)
		runtime.UnlockOSThread()
		return nil, fmt.Errorf("wait for directory lock: unexpected status 0x%x", waitStatus)
	}
	return &DirLock{
		release: func() error {
			releaseErr := windows.ReleaseMutex(handle)
			closeErr := windows.CloseHandle(handle)
			runtime.UnlockOSThread()
			return errors.Join(releaseErr, closeErr)
		},
	}, nil
}

func lockFile(f *os.File) (func() error, error) {
	overlap := new(windows.Overlapped)
	h := windows.Handle(f.Fd())
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	err := windows.LockFileEx(h, flags, 0, 1, 0, overlap)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return nil, errors.Join(ErrNamespaceLockBusy, err)
	}
	if err != nil {
		return nil, err
	}
	return func() error {
		unlockErr := windows.UnlockFileEx(h, 0, 1, 0, overlap)
		runtime.KeepAlive(f)
		return unlockErr
	}, nil
}

func classifyPlatformError(err error) (NativeErrorClass, bool) {
	switch {
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return NativeErrorAccessDenied, true
	case errors.Is(err, windows.ERROR_SHARING_VIOLATION), errors.Is(err, windows.ERROR_LOCK_VIOLATION):
		return NativeErrorSharingViolation, true
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND), errors.Is(err, windows.ERROR_PATH_NOT_FOUND):
		return NativeErrorNotFound, true
	case errors.Is(err, windows.ERROR_INVALID_HANDLE):
		return NativeErrorInvalidHandle, true
	case errors.Is(err, windows.ERROR_NOT_SUPPORTED), errors.Is(err, windows.ERROR_INVALID_FUNCTION),
		errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED):
		return NativeErrorUnsupported, true
	case errors.Is(err, windows.ERROR_IO_DEVICE), errors.Is(err, windows.ERROR_CRC):
		return NativeErrorIO, true
	case errors.Is(err, windows.ERROR_DISK_FULL), errors.Is(err, windows.ERROR_HANDLE_DISK_FULL),
		errors.Is(err, windows.ERROR_DISK_QUOTA_EXCEEDED):
		return NativeErrorNoSpace, true
	default:
		return 0, false
	}
}

// Do not match syscall.ENOTDIR on Windows: Go aliases it to
// ERROR_PATH_NOT_FOUND, which also reports genuinely missing paths/drives.
func isPlatformNotDirectoryError(err error) bool {
	return errors.Is(err, windows.ERROR_DIRECTORY)
}

func isPlatformReadOnlyFilesystemError(err error) bool {
	return errors.Is(err, windows.ERROR_WRITE_PROTECT)
}

func isPlatformInvalidPathError(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_NAME) || errors.Is(err, windows.ERROR_BAD_PATHNAME)
}
