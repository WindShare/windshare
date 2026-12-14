//go:build linux || darwin

package output

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/windshare/windshare/osfs/internal/linkresolve"
	"golang.org/x/sys/unix"
)

const nativeSpellingBatchSize = 128

// A destination named through a final symlink is accepted only when the kernel
// itself follows that link (respecting Linux fs.protected_symlinks). Every name
// inside the container stays strictly O_NOFOLLOW.
func resolveContainerTarget(
	path string,
	info os.FileInfo,
	follow func(string) (os.FileInfo, error),
) (string, os.FileInfo, error) {
	if info.Mode()&os.ModeSymlink == 0 {
		if !info.IsDir() {
			return "", nil, errors.Join(ErrUnsafeNamespace, ErrNotDirectory)
		}
		return path, info, nil
	}
	resolved, followed, err := linkresolve.ResolvePOSIXDirectory(path, linkresolve.POSIXOps{
		Follow: follow,
	})
	if err != nil {
		if errors.Is(err, linkresolve.ErrNotDirectory) {
			return "", nil, errors.Join(ErrUnsafeNamespace, ErrNotDirectory, err)
		}
		return "", nil, errors.Join(ErrUnsafeNamespace, err)
	}
	return resolved, followed, nil
}

func openDirHandle(path string) (*Dir, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, errors.Join(ErrUnsafeNamespace, err)
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return openedDir(os.NewFile(uintptr(fd), path))
}

func openVerifiedDirHandle(path string, expected os.FileInfo) (*Dir, error) {
	dir, err := openDirHandle(path)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(expected, dir.info) {
		return nil, errors.Join(ErrUnsafeNamespace, dir.Close())
	}
	return dir, nil
}

func openChildDir(parent *Dir, name string) (*Dir, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(int(parent.handle.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	runtime.KeepAlive(parent.handle)
	if err != nil {
		if isNativeNameRefusal(err) {
			return nil, errors.Join(ErrNameRejected, err)
		}
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, errors.Join(ErrUnsafeNamespace, err)
		}
		return nil, &os.PathError{Op: "openat", Path: filepath.Join(parent.path, name), Err: err}
	}
	dir, err := openedDir(os.NewFile(uintptr(fd), filepath.Join(parent.path, name)))
	if err != nil {
		return nil, err
	}
	if stat, ok := dir.info.Sys().(*syscall.Stat_t); ok {
		dir.fileNumber = stat.Ino
	}
	return dir, nil
}

func openChildFile(parent *Dir, name string, flags int, mode fs.FileMode) (*os.File, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	// Open existing entries non-blocking so a FIFO inside .windshare-tmp or the
	// destination cannot wedge openat(2) before fstat rejects non-regular files.
	// O_CREATE|O_EXCL can only create a fresh regular file, avoiding the extra
	// fcntl toggle on the per-file staging hot path.
	exclusiveCreate := flags&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL
	// Truncation during openat would destroy an existing identity before
	// fstat can confirm that the handle is safe to use for repair.
	openFlags := flags&^unix.O_TRUNC | unix.O_NOFOLLOW | unix.O_CLOEXEC
	clearNonblock := !exclusiveCreate && flags&unix.O_NONBLOCK == 0
	if clearNonblock {
		openFlags |= unix.O_NONBLOCK
	}
	fd, err := unix.Openat(int(parent.handle.Fd()), name, openFlags, uint32(mode))
	runtime.KeepAlive(parent.handle)
	childPath := filepath.Join(parent.path, name)
	if err != nil {
		if isNativeNameRefusal(err) {
			return nil, errors.Join(ErrNameRejected, err)
		}
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENXIO) {
			return nil, errors.Join(ErrUnsafeNamespace, err)
		}
		return nil, &os.PathError{Op: "openat", Path: childPath, Err: err}
	}
	if err := inspectOpenFile(fd, childPath); err != nil {
		return nil, errors.Join(err, unix.Close(fd))
	}
	if clearNonblock {
		// Restore blocking mode before os.NewFile so Go does not treat the
		// regular file as caller-configured non-blocking (which registers it in
		// Darwin's kqueue netpoller and can surface EAGAIN on network mounts).
		if nonblockErr := unix.SetNonblock(fd, false); nonblockErr != nil {
			return nil, errors.Join(&os.PathError{Op: "fcntl", Path: childPath, Err: nonblockErr}, unix.Close(fd))
		}
	}
	if flags&os.O_TRUNC != 0 {
		if err := unix.Ftruncate(fd, 0); err != nil {
			return nil, errors.Join(&os.PathError{Op: "ftruncate", Path: childPath, Err: err}, unix.Close(fd))
		}
	}
	return os.NewFile(uintptr(fd), childPath), nil
}

func inspectOpenFile(fd int, path string) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return ErrUnsafeNamespace
	}
	return nil
}

func openJournalHeaderFile(opDir *Dir) (*os.File, error) {
	return openChildFile(opDir, journalFileName, os.O_RDONLY, 0)
}

func reopenJournalFile(opDir *Dir) (*os.File, error) {
	return openChildFile(opDir, journalFileName, os.O_RDWR, privateFileMode)
}

func lstatChild(parent *Dir, name string) (EntryKind, uint64, error) {
	if err := validName(name); err != nil {
		return 0, 0, err
	}
	var st unix.Stat_t
	err := unix.Fstatat(int(parent.handle.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	runtime.KeepAlive(parent.handle)
	if errors.Is(err, unix.ENOENT) {
		return EntryAbsent, 0, nil
	}
	if err != nil {
		if isNativeNameRefusal(err) {
			return 0, 0, errors.Join(ErrNameRejected, err)
		}
		return 0, 0, &os.PathError{Op: "fstatat", Path: filepath.Join(parent.path, name), Err: err}
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		return EntryRegularFile, uint64(max(st.Size, 0)), nil
	case unix.S_IFDIR:
		return EntryDirectory, 0, nil
	default:
		return EntryOther, 0, nil
	}
}

func mkdirChild(parent *Dir, name string, mode fs.FileMode) error {
	if err := validName(name); err != nil {
		return err
	}
	err := unix.Mkdirat(int(parent.handle.Fd()), name, uint32(mode))
	runtime.KeepAlive(parent.handle)
	if err != nil {
		if isNativeNameRefusal(err) {
			return errors.Join(ErrNameRejected, err)
		}
		if errors.Is(err, unix.EEXIST) {
			return errors.Join(ErrNamespaceCollision, fs.ErrExist, err)
		}
		return &os.PathError{Op: "mkdirat", Path: filepath.Join(parent.path, name), Err: err}
	}
	return nil
}

func removeChild(parent *Dir, name string, isDir bool) error {
	if err := ValidComponent(name); err != nil {
		return err
	}
	flags := 0
	if isDir {
		flags = unix.AT_REMOVEDIR
	}
	err := unix.Unlinkat(int(parent.handle.Fd()), name, flags)
	runtime.KeepAlive(parent.handle)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "unlinkat", Path: filepath.Join(parent.path, name), Err: err}
	}
	return nil
}

func readDirNames(dir *Dir) ([]string, error) {
	fd, err := unix.Openat(int(dir.handle.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	runtime.KeepAlive(dir.handle)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: dir.path, Err: err}
	}
	f := os.NewFile(uintptr(fd), dir.path)
	defer f.Close()
	return f.Readdirnames(-1)
}

func syncDir(f *os.File) error {
	err := f.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		return nil
	}
	return err
}

func acquireDirLock(root *Dir) (*DirLock, error) {
	if root == nil || root.handle == nil {
		return nil, fs.ErrClosed
	}
	// Open a fresh file description pinned to root's directory inode so
	// concurrent callers in the same process also serialize under flock(2),
	// while never creating or unlinking a lock file inside .windshare-tmp.
	fd, err := unix.Openat(int(root.handle.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	runtime.KeepAlive(root.handle)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: root.path, Err: err}
	}
	f := os.NewFile(uintptr(fd), root.path)
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		runtime.KeepAlive(f)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &DirLock{
		release: func() error {
			unlockErr := unix.Flock(int(f.Fd()), unix.LOCK_UN)
			runtime.KeepAlive(f)
			return errors.Join(unlockErr, f.Close())
		},
	}, nil
}

func lockFile(f *os.File) (func() error, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	runtime.KeepAlive(f)
	if err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errors.Join(ErrNamespaceLockBusy, err)
		}
		return nil, err
	}
	return func() error {
		unlockErr := unix.Flock(int(f.Fd()), unix.LOCK_UN)
		runtime.KeepAlive(f)
		return unlockErr
	}, nil
}

func noReplaceError(err error) error {
	if errors.Is(err, unix.EEXIST) {
		return errors.Join(ErrNamespaceCollision, fs.ErrExist, err)
	}
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) {
		return errors.Join(ErrUnsupportedOutput, err)
	}
	return err
}

func replaceChild(dir *Dir, srcName, dstName string) error {
	if err := validName(srcName); err != nil {
		return err
	}
	if err := validName(dstName); err != nil {
		return err
	}
	fd := int(dir.handle.Fd())
	err := unix.Renameat(fd, srcName, fd, dstName)
	runtime.KeepAlive(dir.handle)
	return err
}

func (s *stagedFile) publishNoReplace(parent *Dir, name string) error {
	return s.publishWithRename(parent, name, renameNoReplace)
}

func (s *stagedFile) publishWithRename(parent *Dir, name string, rename func(int, string, int, string) error) error {
	var original unix.Stat_t
	if err := unix.Fstat(int(s.file.Fd()), &original); err != nil {
		return err
	}
	defer runtime.KeepAlive(s.file)
	if err := requireStageEntry(s.dir, s.name, &original); err != nil {
		return err
	}
	// renameat operates on names. Check both sides of the syscall while the
	// inode is pinned. A post-rename mismatch must never authorize unlinking
	// the destination or issuing a delivery receipt.
	err := rename(int(s.dir.handle.Fd()), s.name, int(parent.handle.Fd()), name)
	runtime.KeepAlive(s.dir.handle)
	runtime.KeepAlive(parent.handle)
	if errors.Is(err, unix.ENOENT) {
		return errors.Join(errStageDisplaced, err)
	}
	if err != nil {
		return err
	}
	if err := requireStageEntry(parent, name, &original); err != nil {
		return errors.Join(errPublicationUnverified, err)
	}
	return nil
}

func unlinkVerifiedFile(dir *Dir, name string, expected *os.File) error {
	var original unix.Stat_t
	if err := unix.Fstat(int(expected.Fd()), &original); err != nil {
		return err
	}
	defer runtime.KeepAlive(expected)
	if err := requireStageEntry(dir, name, &original); err != nil {
		return err
	}
	return removeChild(dir, name, false)
}

func requireStageEntry(dir *Dir, name string, original *unix.Stat_t) error {
	var entry unix.Stat_t
	err := unix.Fstatat(int(dir.handle.Fd()), name, &entry, unix.AT_SYMLINK_NOFOLLOW)
	runtime.KeepAlive(dir.handle)
	if errors.Is(err, unix.ENOENT) {
		return errStageDisplaced
	}
	if err != nil {
		return &os.PathError{Op: "fstatat", Path: filepath.Join(dir.path, name), Err: err}
	}
	if entry.Mode&unix.S_IFMT != unix.S_IFREG || entry.Dev != original.Dev || entry.Ino != original.Ino {
		return errStageDisplaced
	}
	return nil
}

func directoryEntryMatchesSpelling(parent *Dir, name string, observed unix.Stat_t) (exact bool, resultErr error) {
	fd, err := unix.Openat(int(parent.handle.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	runtime.KeepAlive(parent.handle)
	if err != nil {
		return false, err
	}
	handle := os.NewFile(uintptr(fd), parent.path)
	defer func() { resultErr = errors.Join(resultErr, handle.Close()) }()
	for {
		names, readErr := handle.Readdirnames(nativeSpellingBatchSize)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return false, readErr
		}
		for _, entryName := range names {
			if !exactEntrySpelling(name, entryName) {
				continue
			}
			// Anchor the identity check to the open directory fd instead of
			// DirEntry.Info(), which falls back to path-based os.Lstat.
			var candidate unix.Stat_t
			if statErr := unix.Fstatat(int(handle.Fd()), entryName, &candidate, unix.AT_SYMLINK_NOFOLLOW); statErr != nil {
				return false, &os.PathError{Op: "fstatat", Path: filepath.Join(parent.path, entryName), Err: statErr}
			}
			if candidate.Dev != observed.Dev || candidate.Ino != observed.Ino {
				return false, ErrUnsafeNamespace
			}
			return true, nil
		}
		if errors.Is(readErr, io.EOF) {
			return false, nil
		}
	}
}

func classifyPlatformError(err error) (NativeErrorClass, bool) {
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return NativeErrorAccessDenied, true
	case errors.Is(err, unix.ENOENT):
		return NativeErrorNotFound, true
	case errors.Is(err, unix.EBADF):
		return NativeErrorInvalidHandle, true
	case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOSYS):
		return NativeErrorUnsupported, true
	case errors.Is(err, unix.EIO), errors.Is(err, unix.ESTALE):
		return NativeErrorIO, true
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		return NativeErrorNoSpace, true
	default:
		return 0, false
	}
}

func classifyPlatformBindingError(err error, openingContainer bool) (DestinationBindingReason, bool) {
	switch {
	case openingContainer && errors.Is(err, unix.ENOTDIR):
		return DestinationBindingNotADirectory, true
	case errors.Is(err, unix.EROFS):
		return DestinationBindingReadOnly, true
	default:
		return 0, false
	}
}
