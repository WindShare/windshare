//go:build windows

package containerfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"github.com/windshare/windshare/osfs/internal/linkresolve"
	"github.com/windshare/windshare/osfs/internal/pathfailure"
	"golang.org/x/sys/windows"
)

const (
	windowsShareAll            = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	windowsFileAddSubdirectory = windows.FILE_APPEND_DATA // FILE_ADD_SUBDIRECTORY (0x0004) for directories
	windowsDirReadAccess       = windows.FILE_LIST_DIRECTORY | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	windowsSyncDirOpts         = windows.FILE_DIRECTORY_FILE | windows.FILE_SYNCHRONOUS_IO_NONALERT
	windowsSyncFileOpts        = windows.FILE_NON_DIRECTORY_FILE | windows.FILE_SYNCHRONOUS_IO_NONALERT
)

// ntCreateAt opens or creates a single component relative to an open directory
// handle so child operations stay anchored across directory renames and bypass
// intermediate path re-resolution and Win32 MAX_PATH limits.
func ntCreateAt(dir *Dir, name string, access, disposition, options uint32) (windows.Handle, error) {
	return ntCreateAtShared(dir, name, access, disposition, options, windowsShareAll)
}

func ntCreateAtShared(dir *Dir, name string, access, disposition, options, share uint32) (windows.Handle, error) {
	if dir == nil || dir.handle == nil {
		return windows.InvalidHandle, fs.ErrClosed
	}
	h, err := ntCreateRelative(windows.Handle(dir.handle.Fd()), name, access, disposition, options, share)
	runtime.KeepAlive(dir.handle)
	return h, err
}

func ntCreateRelative(root windows.Handle, name string, access, disposition, options, share uint32) (windows.Handle, error) {
	objName := &windows.NTUnicodeString{}
	if name != "" {
		var err error
		objName, err = windows.NewNTUnicodeString(name)
		if err != nil {
			return windows.InvalidHandle, err
		}
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: root,
		ObjectName:    objName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	var handle windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err := windows.NtCreateFile(&handle, access, &attrs, &iosb, nil, windows.FILE_ATTRIBUTE_NORMAL,
		share, disposition, options|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		return windows.InvalidHandle, ntStatusToError(err, options)
	}
	return handle, nil
}

func ntStatusToError(err error, options uint32) error {
	nt, ok := errors.AsType[windows.NTStatus](err)
	if !ok {
		return err
	}
	errno := nt.Errno()
	switch nt {
	case windows.STATUS_REPARSE_POINT_ENCOUNTERED:
		return errors.Join(ErrUnsafeNamespace, errno)
	case windows.STATUS_DELETE_PENDING:
		// RtlNtStatusToDosError maps STATUS_DELETE_PENDING to ERROR_ACCESS_DENIED;
		// preserve ERROR_DELETE_PENDING so transient open races stay distinguishable
		// from permanent ACL denials.
		return errors.Join(windows.ERROR_DELETE_PENDING, errno)
	case windows.STATUS_FILE_IS_A_DIRECTORY:
		if options&windows.FILE_NON_DIRECTORY_FILE != 0 {
			return errors.Join(ErrUnsafeNamespace, errno)
		}
	case windows.STATUS_NOT_A_DIRECTORY:
		if options&windows.FILE_DIRECTORY_FILE != 0 {
			return errors.Join(ErrUnsafeNamespace, errno)
		}
	}
	return errno
}

func verifyOpenHandle(h windows.Handle, wantDir bool) (windows.ByHandleFileInformation, error) {
	info, err := inspectOpenHandle(h, wantDir)
	if err != nil {
		return windows.ByHandleFileInformation{}, errors.Join(err, windows.CloseHandle(h))
	}
	return info, nil
}

// A failed metadata query cannot prove displacement. Publication and
// cleanup need an observed unsafe entry to justify blocking the file.
func inspectOpenHandle(h windows.Handle, wantDir bool) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return info, err
	}
	kind, err := windowsEntryKind(h, info.FileAttributes)
	if err != nil {
		return info, err
	}
	if (wantDir && kind != EntryDirectory) || (!wantDir && kind != EntryRegularFile) {
		return info, ErrUnsafeNamespace
	}
	return info, nil
}

func windowsEntryKind(h windows.Handle, attributes uint32) (EntryKind, error) {
	if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return EntryOther, nil
	}
	if attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return EntryDirectory, nil
	}
	fileType, err := windows.GetFileType(h)
	if err != nil {
		return 0, err
	}
	if fileType != windows.FILE_TYPE_DISK {
		return EntryOther, nil
	}
	return EntryRegularFile, nil
}

func wrapAtError(op string, parent *Dir, name string, err error, mapNameRefusal bool) error {
	if mapNameRefusal && isNativeNameRefusal(err) {
		return errors.Join(ErrNameRejected, err)
	}
	if errors.Is(err, ErrUnsafeNamespace) {
		return err
	}
	path := parent.Path()
	if name != "" {
		path = filepath.Join(path, name)
	}
	return &os.PathError{Op: op, Path: path, Err: err}
}

func ntFileAccessAndDisposition(flags int) (access, disposition uint32) {
	access = windows.FILE_GENERIC_READ | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	if flags&os.O_WRONLY != 0 {
		access = windows.FILE_GENERIC_WRITE | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	} else if flags&(os.O_RDWR|os.O_CREATE) != 0 {
		access |= windows.FILE_GENERIC_WRITE
	}
	if flags&os.O_APPEND != 0 {
		access |= windows.FILE_APPEND_DATA
		if flags&os.O_TRUNC == 0 {
			access &^= windows.FILE_WRITE_DATA
		}
	}

	// Never pass FILE_OVERWRITE/FILE_OVERWRITE_IF directly so an existing
	// reparse point cannot be clobbered before verifyOpenHandle rejects it.
	switch {
	case flags&os.O_CREATE != 0 && flags&os.O_EXCL != 0:
		disposition = windows.FILE_CREATE
	case flags&os.O_CREATE != 0:
		disposition = windows.FILE_OPEN_IF
	default:
		disposition = windows.FILE_OPEN
	}
	return access, disposition
}

func OpenChildDir(parent *Dir, name string) (*Dir, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	h, err := ntCreateAt(parent, name, windowsDirReadAccess, windows.FILE_OPEN, windowsSyncDirOpts)
	if err != nil {
		return nil, wrapAtError("openat", parent, name, err, true)
	}
	info, err := verifyOpenHandle(h, true)
	if err != nil {
		return nil, err
	}
	dir, err := openedDir(os.NewFile(uintptr(h), filepath.Join(parent.Path(), name)))
	if err != nil {
		return nil, err
	}
	dir.fileNumber = uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	return dir, nil
}

func OpenChildFile(parent *Dir, name string, flags int, _ fs.FileMode) (*os.File, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	access, disposition := ntFileAccessAndDisposition(flags)
	h, err := ntCreateAt(parent, name, access, disposition, windowsSyncFileOpts)
	if err != nil {
		return nil, wrapAtError("openat", parent, name, err, true)
	}
	if _, err := verifyOpenHandle(h, false); err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), filepath.Join(parent.Path(), name))
	if flags&os.O_TRUNC != 0 {
		if err := f.Truncate(0); err != nil {
			return nil, errors.Join(err, f.Close())
		}
	}
	return f, nil
}

func LstatChild(parent *Dir, name string) (EntryKind, uint64, error) {
	if err := validName(name); err != nil {
		return 0, 0, err
	}
	h, err := ntCreateAt(parent, name, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return EntryAbsent, 0, nil
	}
	if err != nil {
		return 0, 0, wrapAtError("fstatat", parent, name, err, true)
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, 0, err
	}
	kind, err := windowsEntryKind(h, info.FileAttributes)
	if err != nil || kind != EntryRegularFile {
		return kind, 0, err
	}
	return kind, uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow), nil
}

func MkdirChild(parent *Dir, name string, _ fs.FileMode) error {
	if err := validName(name); err != nil {
		return err
	}
	h, err := ntCreateAt(parent, name, windowsDirReadAccess, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE)
	if err != nil {
		if isNativeNameRefusal(err) {
			return errors.Join(ErrNameRejected, err)
		}
		if errors.Is(err, fs.ErrExist) {
			return errors.Join(ErrNamespaceCollision, err)
		}
		return wrapAtError("mkdirat", parent, name, err, false)
	}
	return windows.CloseHandle(h)
}

func RemoveChild(parent *Dir, name string, isDir bool) error {
	if err := ValidComponent(name); err != nil {
		return err
	}
	options := uint32(windows.FILE_NON_DIRECTORY_FILE)
	if isDir {
		options = windows.FILE_DIRECTORY_FILE
	}
	h, err := ntCreateAt(parent, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, options)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = ntCreateAt(parent, name, windows.DELETE|windows.SYNCHRONIZE, windows.FILE_OPEN, options)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return wrapAtError("unlinkat", parent, name, err, false)
	}
	defer windows.CloseHandle(h)
	if err := deleteOpenHandle(h); err != nil {
		return wrapAtError("unlinkat", parent, name, err, false)
	}
	return nil
}

// RemoveEmptyChildDir deletes an empty non-reparse child directory under parent.
// Unlike RemoveChild (used for private scratch teardown), it refuses regular
// files, symlinks/junctions, non-empty directories, and does not override the
// Windows read-only attribute.
func RemoveEmptyChildDir(parent *Dir, name string) error {
	if err := ValidComponent(name); err != nil {
		return err
	}
	h, err := ntCreateAt(parent, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return wrapAtError("unlinkat", parent, name, err, false)
	}
	if _, err := verifyOpenHandle(h, true); err != nil {
		return wrapAtError("unlinkat", parent, name, err, false)
	}
	setErr := deleteOpenEmptyDirHandle(h)
	closeErr := windows.CloseHandle(h)
	if err := errors.Join(setErr, closeErr); err != nil {
		return wrapAtError("unlinkat", parent, name, err, false)
	}
	return nil
}

func ReadDirNames(dir *Dir) ([]string, error) {
	h, err := ntCreateAt(dir, "", windowsDirReadAccess, windows.FILE_OPEN, windowsSyncDirOpts)
	if err != nil {
		return nil, wrapAtError("openat", dir, "", err, false)
	}
	f := os.NewFile(uintptr(h), dir.Path())
	defer f.Close()
	return f.Readdirnames(-1)
}

func validateNativeName(name string) error {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `<>:"|?*`) ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return ErrNameRejected
	}
	return nil
}

func isNativeNameRefusal(err error) bool {
	return pathfailure.IsTooLong(err) || errors.Is(err, windows.ERROR_INVALID_NAME)
}

func EntryMatchesSpelling(parent *Dir, name string) (exact bool, resultErr error) {
	if err := validName(name); err != nil {
		return false, err
	}
	handle, err := ntCreateAt(parent, name, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, 0)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, windows.CloseHandle(handle)) }()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return false, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false, ErrUnsafeNamespace
	}
	actual, err := linkresolve.WindowsFinalPathByHandle(handle)
	if err != nil {
		return false, err
	}
	return name == filepath.Base(actual), nil
}

// Windows does not promise a directory fsync barrier; flushed files and atomic
// rename bound interrupted updates.
func syncDir(*os.File) error { return nil }
