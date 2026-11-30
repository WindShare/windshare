//go:build windows

package relayconfig

import "syscall"

const (
	winErrWriteProtect        syscall.Errno = 19   // ERROR_WRITE_PROTECT
	winErrNotReady            syscall.Errno = 21   // ERROR_NOT_READY
	winErrSharingViolation    syscall.Errno = 32   // ERROR_SHARING_VIOLATION
	winErrLockViolation       syscall.Errno = 33   // ERROR_LOCK_VIOLATION
	winErrHandleDiskFull      syscall.Errno = 39   // ERROR_HANDLE_DISK_FULL
	winErrBadNetpath          syscall.Errno = 53   // ERROR_BAD_NETPATH
	winErrNetnameDeleted      syscall.Errno = 64   // ERROR_NETNAME_DELETED
	winErrDiskFull            syscall.Errno = 112  // ERROR_DISK_FULL
	winErrInvalidName         syscall.Errno = 123  // ERROR_INVALID_NAME
	winErrFilenameExced       syscall.Errno = 206  // ERROR_FILENAME_EXCED_RANGE
	winErrCantResolveFilename syscall.Errno = 1921 // ERROR_CANT_RESOLVE_FILENAME
)

func classifyErrnoReason(errno syscall.Errno) FailureReason {
	switch errno {
	case winErrDiskFull, winErrHandleDiskFull:
		return ReasonDiskFull
	case winErrWriteProtect:
		return ReasonReadOnlyFilesystem
	case winErrSharingViolation, winErrLockViolation:
		return ReasonFileInUse
	case winErrInvalidName, winErrFilenameExced:
		return ReasonInvalidPath
	case winErrCantResolveFilename:
		return ReasonSymlinkLoop
	case winErrNotReady, winErrBadNetpath, winErrNetnameDeleted:
		return ReasonStorageUnavailable
	default:
		return ""
	}
}
