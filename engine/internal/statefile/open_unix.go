//go:build unix

package statefile

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

type unixRegularOpenOps struct {
	open        func(string, int, uint32) (int, error)
	fstat       func(int, *unix.Stat_t) error
	setNonblock func(int, bool) error
	closeFD     func(int) error
}

var defaultUnixRegularOpenOps = unixRegularOpenOps{
	open:        unix.Open,
	fstat:       unix.Fstat,
	setNonblock: unix.SetNonblock,
	closeFD:     unix.Close,
}

// OpenRegular opens an existing regular file for reading without blocking on
// Unix FIFOs or special devices before verifying its type. Symlinks are
// followed so read-only symlinked configurations (such as dotfiles managers or
// mounted config volumes) stay readable while the resolved target must be regular.
func OpenRegular(path string) (*os.File, error) {
	return openRegularUnix(path, defaultUnixRegularOpenOps)
}

func openRegularUnix(path string, ops unixRegularOpenOps) (*os.File, error) {
	var fd int
	var err error
	for {
		// O_NONBLOCK prevents open(2) from hanging indefinitely on a writerless
		// FIFO or blocking device node before fstat rejects non-regular files.
		// O_NOFOLLOW is deliberately omitted so symlinked config files remain readable.
		fd, err = ops.open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	for {
		err = ops.fstat(fd, &st)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = ops.closeFD(fd)
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = ops.closeFD(fd)
		return nil, &fs.PathError{Op: "read", Path: path, Err: ErrNotRegularFile}
	}
	// Restore blocking mode before os.NewFile so Go does not treat the regular
	// file as caller-configured non-blocking (which registers it in Darwin's
	// kqueue netpoller and can surface EAGAIN on network mounts).
	if err := ops.setNonblock(fd, false); err != nil {
		_ = ops.closeFD(fd)
		return nil, &fs.PathError{Op: "fcntl", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}
