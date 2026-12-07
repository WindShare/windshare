//go:build unix

package osfs

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// probeDirectoryTraversal looks up "." through an opened directory. POSIX
// read permission without search permission lists names but cannot open or
// stat any entry, which is exactly what a later scan of the directory needs.
// fstatat needs no extra descriptor, so the probe cannot add EMFILE pressure.
func probeDirectoryTraversal(handle *os.File) error {
	conn, err := handle.SyscallConn()
	if err != nil {
		return err
	}
	var probeErr error
	if err := conn.Control(func(fd uintptr) {
		var stat unix.Stat_t
		for {
			probeErr = unix.Fstatat(int(fd), ".", &stat, unix.AT_SYMLINK_NOFOLLOW)
			if !errors.Is(probeErr, unix.EINTR) {
				return
			}
		}
	}); err != nil {
		return err
	}
	if probeErr != nil {
		return &fs.PathError{Op: "fstatat", Path: handle.Name(), Err: probeErr}
	}
	return nil
}
