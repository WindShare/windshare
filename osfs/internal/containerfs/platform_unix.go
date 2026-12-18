//go:build linux || darwin

package containerfs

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

const (
	nativeSpellingBatchSize = 128
	unixMaxComponentBytes   = 255
)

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

type ancestorIdentity struct {
	info os.FileInfo
}

// preflightAncestorTarget validates the nearest existing ancestor of a missing
// destination read-only: symlinks resolve once via the kernel, and
// access(W_OK|X_OK) catches common unwritable directories and read-only mounts
// without creating probe files outside -o or requiring O_RDONLY on drop-box
// parents (e.g. mode 0311). Full capability certification runs once materialized
// and rolls back freshly created empty directories if certification fails.
func preflightAncestorTarget(path string, info os.FileInfo) (string, ancestorIdentity, error) {
	resolved, followed, err := resolveContainerTarget(path, info, os.Stat)
	if err != nil {
		return "", ancestorIdentity{}, err
	}
	if err := unix.Access(resolved, unix.W_OK|unix.X_OK); err != nil {
		return "", ancestorIdentity{}, &os.PathError{Op: "access", Path: resolved, Err: err}
	}
	return resolved, ancestorIdentity{info: followed}, nil
}

func verifyDeferredAncestorIdentity(_ string, current os.FileInfo, expected ancestorIdentity) error {
	if expected.info == nil || !os.SameFile(expected.info, current) {
		return errors.Join(ErrUnsafeNamespace, ErrDestinationChanged)
	}
	return nil
}

func validateMissingContainerSegment(name string, _ bool) error {
	if name == "" || len(name) > unixMaxComponentBytes {
		return errors.Join(ErrNameRejected, unix.ENAMETOOLONG)
	}
	return nil
}

func isDeferredLink(_ string, info os.FileInfo) (bool, error) {
	return info.Mode()&os.ModeSymlink != 0, nil
}

// classifyDeferredLeafOpenError refines an openDirHandle namespace rejection on
// a deferred leaf so symlink replacements surface ErrDestinationChanged cleanly.
// On Linux, open(O_DIRECTORY|O_NOFOLLOW) on a symlink returns ENOTDIR rather
// than ELOOP, so inspect Lstat and strip the misleading ENOTDIR when a symlink
// is present instead of reporting NotADirectory.
func classifyDeferredLeafOpenError(path string, err error) error {
	if !errors.Is(err, ErrUnsafeNamespace) || errors.Is(err, ErrDestinationChanged) {
		return err
	}
	if errors.Is(err, unix.ELOOP) {
		return errors.Join(err, ErrDestinationChanged)
	}
	if errors.Is(err, unix.ENOTDIR) {
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.Join(ErrUnsafeNamespace, ErrDestinationChanged)
		}
	}
	return err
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

func dirFD(dir *Dir) (int, error) {
	if dir == nil || dir.handle == nil {
		return -1, fs.ErrClosed
	}
	return int(dir.handle.Fd()), nil
}

func OpenChildDir(parent *Dir, name string) (*Dir, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	parentFD, err := dirFD(parent)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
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

func OpenChildFile(parent *Dir, name string, flags int, mode fs.FileMode) (*os.File, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	parentFD, err := dirFD(parent)
	if err != nil {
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
	fd, err := unix.Openat(parentFD, name, openFlags, uint32(mode))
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

func OpenChildFileRetry(parent *Dir, name string, flags int, mode fs.FileMode, _ OpenRetryProfile) (*os.File, error) {
	return OpenChildFile(parent, name, flags, mode)
}

func LstatChild(parent *Dir, name string) (EntryKind, uint64, error) {
	if err := validName(name); err != nil {
		return 0, 0, err
	}
	parentFD, err := dirFD(parent)
	if err != nil {
		return 0, 0, err
	}
	var st unix.Stat_t
	err = unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW)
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

func MkdirChild(parent *Dir, name string, mode fs.FileMode) error {
	if err := validName(name); err != nil {
		return err
	}
	parentFD, err := dirFD(parent)
	if err != nil {
		return err
	}
	err = unix.Mkdirat(parentFD, name, uint32(mode))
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

func removeEmptyDir(path string) error {
	// Use rmdir(2) directly instead of os.Remove so rollback never unlinks a
	// regular file or symlink that replaced a freshly created directory.
	for {
		err := unix.Rmdir(path)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func RemoveChild(parent *Dir, name string, isDir bool) error {
	if err := ValidComponent(name); err != nil {
		return err
	}
	parentFD, err := dirFD(parent)
	if err != nil {
		return err
	}
	flags := 0
	if isDir {
		flags = unix.AT_REMOVEDIR
	}
	err = unix.Unlinkat(parentFD, name, flags)
	runtime.KeepAlive(parent.handle)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "unlinkat", Path: filepath.Join(parent.path, name), Err: err}
	}
	return nil
}

// RemoveEmptyChildDir deletes an empty non-symlink child directory under parent.
// POSIX unlinkat(AT_REMOVEDIR) refuses regular files, symlinks, and non-empty
// directories.
func RemoveEmptyChildDir(parent *Dir, name string) error {
	return RemoveChild(parent, name, true)
}

func ReadDirNames(dir *Dir) ([]string, error) {
	parentFD, err := dirFD(dir)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(parentFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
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

func AcquireDirLock(root *Dir) (*DirLock, error) {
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

func (s *StagedFile) Replace(name string, expected fs.FileInfo) error {
	if err := validName(s.name); err != nil {
		return err
	}
	if err := s.verifyReplacement(name, expected); err != nil {
		return err
	}
	if err := s.VerifyEntry(); err != nil {
		return err
	}
	fd, err := dirFD(s.dir)
	if err != nil {
		return err
	}
	err = unix.Renameat(fd, s.name, fd, name)
	runtime.KeepAlive(s.dir.handle)
	return err
}

func (s *StagedFile) publishNoReplace(parent *Dir, name string, gate PublicationGate) error {
	return gate(func() error { return s.publishWithRename(parent, name, renameNoReplace) })
}

func (s *StagedFile) publishWithRename(parent *Dir, name string, rename func(int, string, int, string) error) error {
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
	srcFD, err := dirFD(s.dir)
	if err != nil {
		return err
	}
	dstFD, err := dirFD(parent)
	if err != nil {
		return err
	}
	err = rename(srcFD, s.name, dstFD, name)
	runtime.KeepAlive(s.dir.handle)
	runtime.KeepAlive(parent.handle)
	if errors.Is(err, unix.ENOENT) {
		return errors.Join(ErrStageDisplaced, err)
	}
	if err != nil {
		return err
	}
	if err := requireStageEntry(parent, name, &original); err != nil {
		return errors.Join(ErrPublicationUnverified, err)
	}
	return nil
}

func (s *StagedFile) VerifyEntry() error {
	return verifyStageEntry(s.dir, s.name, s.file)
}

func verifyStageEntry(dir *Dir, name string, expected *os.File) error {
	var original unix.Stat_t
	if err := unix.Fstat(int(expected.Fd()), &original); err != nil {
		return err
	}
	defer runtime.KeepAlive(expected)
	return requireStageEntry(dir, name, &original)
}

func UnlinkVerifiedFile(dir *Dir, name string, expected *os.File) error {
	defer runtime.KeepAlive(expected)
	if err := verifyStageEntry(dir, name, expected); err != nil {
		return err
	}
	return RemoveChild(dir, name, false)
}

func requireStageEntry(dir *Dir, name string, original *unix.Stat_t) error {
	fd, err := dirFD(dir)
	if err != nil {
		return err
	}
	var entry unix.Stat_t
	err = unix.Fstatat(fd, name, &entry, unix.AT_SYMLINK_NOFOLLOW)
	runtime.KeepAlive(dir.handle)
	if errors.Is(err, unix.ENOENT) {
		return ErrStageDisplaced
	}
	if err != nil {
		return &os.PathError{Op: "fstatat", Path: filepath.Join(dir.path, name), Err: err}
	}
	if entry.Mode&unix.S_IFMT != unix.S_IFREG || entry.Dev != original.Dev || entry.Ino != original.Ino {
		return ErrStageDisplaced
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

func isPlatformNotDirectoryError(err error) bool {
	return errors.Is(err, unix.ENOTDIR)
}

func isPlatformReadOnlyFilesystemError(err error) bool {
	return errors.Is(err, unix.EROFS)
}

func isPlatformInvalidPathError(error) bool {
	return false
}
