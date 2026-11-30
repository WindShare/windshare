//go:build unix

package relayconfig

import "syscall"

func classifyErrnoReason(errno syscall.Errno) FailureReason {
	switch errno {
	case syscall.ENOSPC, syscall.EDQUOT:
		return ReasonDiskFull
	case syscall.EROFS:
		return ReasonReadOnlyFilesystem
	case syscall.EBUSY, syscall.ETXTBSY:
		return ReasonFileInUse
	case syscall.EINVAL, syscall.ENAMETOOLONG:
		return ReasonInvalidPath
	case syscall.ELOOP:
		return ReasonSymlinkLoop
	case syscall.EIO, syscall.ESTALE, syscall.ENODEV, syscall.ENXIO:
		return ReasonStorageUnavailable
	default:
		return ""
	}
}
