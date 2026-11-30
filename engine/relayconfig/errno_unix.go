//go:build unix

package relayconfig

import "syscall"

func classifyErrnoReason(errno syscall.Errno) FailureReason {
	switch errno {
	case syscall.ENOSPC:
		return ReasonDiskFull
	case syscall.EROFS:
		return ReasonReadOnlyFilesystem
	case syscall.EINVAL, syscall.ENAMETOOLONG:
		return ReasonInvalidPath
	default:
		return ""
	}
}
