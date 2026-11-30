//go:build windows

package relayconfig

import "syscall"

const (
	winErrWriteProtect     syscall.Errno = 19  // ERROR_WRITE_PROTECT
	winErrSharingViolation syscall.Errno = 32  // ERROR_SHARING_VIOLATION
	winErrLockViolation    syscall.Errno = 33  // ERROR_LOCK_VIOLATION
	winErrDiskFull         syscall.Errno = 112 // ERROR_DISK_FULL
	winErrInvalidName      syscall.Errno = 123 // ERROR_INVALID_NAME
	winErrFilenameExced    syscall.Errno = 206 // ERROR_FILENAME_EXCED_RANGE
)

func classifyErrnoReason(errno syscall.Errno) FailureReason {
	switch errno {
	case winErrDiskFull:
		return ReasonDiskFull
	case winErrWriteProtect:
		return ReasonReadOnlyFilesystem
	case winErrSharingViolation, winErrLockViolation:
		return ReasonFileInUse
	case winErrInvalidName, winErrFilenameExced:
		return ReasonInvalidPath
	default:
		return ""
	}
}
