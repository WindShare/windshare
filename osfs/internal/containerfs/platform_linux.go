//go:build linux

package containerfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/windshare/windshare/osfs/internal/pathfailure"
	"golang.org/x/sys/unix"
)

const (
	procFileDescriptorDirectory = "/proc/self/fd"
	publicationStatxMask        = unix.STATX_INO | unix.STATX_BTIME
	// OpenZFS on Linux magic; omitted from golang.org/x/sys/unix.
	linuxZFSSuperMagic uint32 = 0x2fc12fc1
)

func stablePublicationFilesystem(fsType uint32) bool {
	// Allowlist local filesystems with rename-stable inodes so FUSE mounts
	// (such as exfat-fuse/ntfs-3g) and network shares never emit volatile IDs.
	switch fsType {
	case unix.EXT4_SUPER_MAGIC,
		unix.XFS_SUPER_MAGIC,
		unix.BTRFS_SUPER_MAGIC,
		unix.F2FS_SUPER_MAGIC,
		unix.BCACHEFS_SUPER_MAGIC,
		unix.TMPFS_MAGIC,
		unix.OVERLAYFS_SUPER_MAGIC,
		linuxZFSSuperMagic:
		return true
	default:
		return false
	}
}

func NativePublicationIdentity(file *os.File) (NativeObjectID, error) {
	defer runtime.KeepAlive(file)
	fd := int(file.Fd())
	var volume unix.Statfs_t
	if err := unix.Fstatfs(fd, &volume); err != nil {
		return "", os.NewSyscallError("fstatfs", err)
	}
	if !stablePublicationFilesystem(uint32(volume.Type)) {
		return "", nil
	}
	// Device numbers may change across mounts. Birth time distinguishes a
	// recycled inode without treating a chmod, rename, or later write as a swap.
	var st unix.Statx_t
	err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, publicationStatxMask, &st)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		return "", nil
	}
	if err != nil {
		return "", os.NewSyscallError("statx", err)
	}
	return linuxPublicationIdentity(volume.Fsid, &st), nil
}

func linuxPublicationIdentity(fsid unix.Fsid, st *unix.Statx_t) NativeObjectID {
	// statx may succeed with only a subset of the requested fields. Without
	// birth time an unrelated file can inherit the same inode after deletion.
	if st.Mask&publicationStatxMask != publicationStatxMask || st.Ino == 0 {
		return ""
	}
	return FormatNativeObjectID(fmt.Sprintf("linux:%x:%x:%x:%x", fsid.Val, st.Ino, st.Btime.Sec, st.Btime.Nsec))
}

func volatileFileNumbers(volume *unix.Statfs_t) bool {
	switch volume.Type {
	case unix.MSDOS_SUPER_MAGIC, unix.EXFAT_SUPER_MAGIC:
		return true
	}
	return false
}

func DirPersistentIdentity(dir *Dir) (DirIdentity, error) {
	// Query only a reserved result root. FAT drivers assign inode numbers
	// dynamically, even when the directory on disk has never changed.
	var stat unix.Statfs_t
	err := unix.Fstatfs(int(dir.handle.Fd()), &stat)
	runtime.KeepAlive(dir.handle)
	if err != nil {
		return DirIdentity{}, os.NewSyscallError("fstatfs", err)
	}
	if volatileFileNumbers(&stat) {
		return DirIdentity{Kind: DirIdentityVolatile}, nil
	}
	return NumberedDirIdentity(dir.fileNumber), nil
}

func SetDirModifiedTime(d *Dir, t time.Time) error {
	if d == nil || d.handle == nil {
		return fs.ErrClosed
	}
	mtime, err := unix.TimeToTimespec(t)
	if err != nil {
		return err
	}
	times := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, mtime}
	err = unix.UtimesNanoAt(int(d.handle.Fd()), ".", times, 0)
	runtime.KeepAlive(d.handle)
	return err
}

func SetFileModifiedTime(handle *os.File, t time.Time) error {
	if handle == nil {
		return fs.ErrClosed
	}
	mtime, err := unix.TimeToTimespec(t)
	if err != nil {
		return err
	}
	// AT_EMPTY_PATH binds the update to the open file descriptor without
	// depending on procfs, working reliably inside chroot fixtures.
	times := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, mtime}
	err = unix.UtimesNanoAt(int(handle.Fd()), "", times, unix.AT_EMPTY_PATH)
	runtime.KeepAlive(handle)
	return err
}

func renameNoReplace(from int, old string, to int, name string) error {
	return noReplaceError(unix.Renameat2(from, old, to, name, unix.RENAME_NOREPLACE))
}

func EntryMatchesSpelling(parent *Dir, name string) (exact bool, resultErr error) {
	parentFD, err := dirFD(parent)
	if err != nil {
		return false, err
	}
	fd, err := unix.Openat(parentFD, name, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	runtime.KeepAlive(parent.handle)
	if err != nil {
		return false, err
	}
	handle := os.NewFile(uintptr(fd), name)
	defer func() { _ = handle.Close() }()
	path, err := os.Readlink(filepath.Join(procFileDescriptorDirectory, strconv.Itoa(fd)))
	if err == nil {
		return exactEntrySpelling(name, filepath.Base(path)), nil
	}
	var observed unix.Stat_t
	if statErr := unix.Fstat(fd, &observed); statErr != nil {
		return false, statErr
	}
	return directoryEntryMatchesSpelling(parent, name, observed)
}

func exactEntrySpelling(requested, actual string) bool { return requested == actual }
func validateNativeName(string) error                  { return nil }
func isNativeNameRefusal(err error) bool               { return pathfailure.IsTooLong(err) }
