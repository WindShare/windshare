//go:build !unix && !windows

package relayconfig

import "syscall"

func classifyErrnoReason(syscall.Errno) FailureReason { return "" }
