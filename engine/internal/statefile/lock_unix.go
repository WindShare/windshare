//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || solaris

package statefile

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

func tryConfigurationLock(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	if err != nil {
		return false, &fs.PathError{Op: "lock", Path: file.Name(), Err: err}
	}
	return true, nil
}

func releaseConfigurationLock(file *os.File) {
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
}
