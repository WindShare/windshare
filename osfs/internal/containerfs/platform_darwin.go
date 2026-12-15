//go:build darwin

package containerfs

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/windshare/windshare/osfs/internal/pathfailure"
	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

const darwinPathBufferBytes = 1024

func stablePublicationFilesystem(fsType string) bool {
	// Allowlist local filesystems with persistent, rename-stable file numbers
	// so network mounts, FAT/exFAT, and FUSE volumes never emit volatile IDs.
	switch fsType {
	case "apfs", "hfs":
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
	if !stablePublicationFilesystem(unix.ByteSliceToString(volume.Fstypename[:])) {
		return "", nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", os.NewSyscallError("fstat", err)
	}
	if st.Ino == 0 {
		return "", nil
	}
	// On macOS setting an older modification date may also move birth time.
	return FormatNativeObjectID(fmt.Sprintf("darwin:%x:%x", st.Ino, st.Gen)), nil
}

func DirPersistentIdentity(dir *Dir) (DirIdentity, error) {
	return NumberedDirIdentity(dir.fileNumber), nil
}

func renameNoReplace(from int, old string, to int, name string) error {
	return noReplaceError(unix.RenameatxNp(from, old, to, name, unix.RENAME_EXCL))
}

func EntryMatchesSpelling(parent *Dir, name string) (exact bool, resultErr error) {
	parentFD, err := dirFD(parent)
	if err != nil {
		return false, err
	}
	fd, err := unix.Openat(parentFD, name, unix.O_EVTONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	runtime.KeepAlive(parent.handle)
	if err != nil {
		return false, err
	}
	handle := os.NewFile(uintptr(fd), name)
	defer func() { _ = handle.Close() }()
	var observed unix.Stat_t
	if err := unix.Fstat(fd, &observed); err != nil {
		return false, err
	}
	if observed.Mode&unix.S_IFMT == unix.S_IFREG && observed.Nlink > 1 {
		return directoryEntryMatchesSpelling(parent, name, observed)
	}
	var buffer [darwinPathBufferBytes]byte
	var pinned runtime.Pinner
	pinned.Pin(&buffer[0])
	defer pinned.Unpin()
	_, err = unix.FcntlInt(uintptr(fd), unix.F_GETPATH, int(uintptr(unsafe.Pointer(&buffer[0]))))
	if err != nil {
		return false, err
	}
	return exactEntrySpelling(name, filepath.Base(unix.ByteSliceToString(buffer[:]))), nil
}

func exactEntrySpelling(requested, actual string) bool {
	return requested == norm.NFC.String(actual)
}

func validateNativeName(string) error    { return nil }
func isNativeNameRefusal(err error) bool { return pathfailure.IsTooLong(err) }
