//go:build unix

package statefile

import (
	"errors"
	"syscall"
)

func isNotDirError(err error) bool {
	return errors.Is(err, syscall.ENOTDIR)
}
