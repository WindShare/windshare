//go:build windows

package containerfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"github.com/windshare/windshare/osfs/internal/linkresolve"
	"golang.org/x/sys/windows"
)

const (
	windowsMaxShortDirPath   = 248
	windowsMaxComponentUTF16 = 255
)

type fileAttributeTagInfo struct {
	FileAttributes, ReparseTag uint32
}

type windowsTargetReparsePolicy uint8

const (
	// Container roots reject every reparse point (including cloud placeholders)
	// to match openDirHandle / verifyOpenHandle.
	windowsTargetRejectAllReparse windowsTargetReparsePolicy = iota
	// Deferred ancestors reject only directory links (symlinks and junctions) so
	// non-link directory reparse points (such as OneDrive cloud placeholders)
	// stay allowed whether reached directly or through a junction/symlink.
	windowsTargetAllowNonLinkDirReparse
)

type windowsResolveOps struct {
	follow        func(string) (os.FileInfo, error)
	lstat         func(string) (os.FileInfo, error)
	sameFile      func(os.FileInfo, os.FileInfo) bool
	isLink        func(string, os.FileInfo) (bool, error)
	resolveHandle func(string, windowsTargetReparsePolicy) (string, error)
}

func defaultWindowsResolveOps(follow func(string) (os.FileInfo, error)) windowsResolveOps {
	return windowsResolveOps{
		follow:        follow,
		lstat:         os.Lstat,
		sameFile:      os.SameFile,
		isLink:        isWindowsContainerLink,
		resolveHandle: windowsResolvedDirectoryPath,
	}
}

// A caller-named container whose final component is a Windows directory symlink
// (mklink /D) or directory junction / mount point (mklink /J) is resolved once
// through the kernel, while other reparse points such as cloud placeholders
// stay rejected. Every entry inside the container stays no-follow.
func resolveContainerTarget(path string, info os.FileInfo, follow func(string) (os.FileInfo, error)) (string, os.FileInfo, error) {
	return resolveWindowsDirectoryTargetWith(path, info, windowsTargetRejectAllReparse, defaultWindowsResolveOps(follow))
}

func resolveAncestorTarget(path string, info os.FileInfo) (string, os.FileInfo, error) {
	return resolveWindowsDirectoryTargetWith(path, info, windowsTargetAllowNonLinkDirReparse, defaultWindowsResolveOps(os.Stat))
}

func resolveWindowsDirectoryTargetWith(
	path string,
	info os.FileInfo,
	policy windowsTargetReparsePolicy,
	ops windowsResolveOps,
) (string, os.FileInfo, error) {
	link, err := ops.isLink(path, info)
	if err != nil {
		return "", nil, errors.Join(ErrUnsafeNamespace, err)
	}
	if !link {
		if !info.IsDir() {
			return "", nil, errors.Join(ErrUnsafeNamespace, ErrNotDirectory)
		}
		if policy != windowsTargetAllowNonLinkDirReparse && isWindowsReparsePoint(info) {
			return "", nil, ErrUnsafeNamespace
		}
		return path, info, nil
	}
	followed, err := ops.follow(path)
	if err != nil {
		return "", nil, errors.Join(ErrUnsafeNamespace, err)
	}
	if !followed.IsDir() {
		return "", nil, errors.Join(ErrUnsafeNamespace, ErrNotDirectory)
	}
	resolved, err := ops.resolveHandle(path, policy)
	if err != nil {
		return "", nil, errors.Join(ErrUnsafeNamespace, err)
	}
	target, err := ops.lstat(resolved)
	if err != nil || !target.IsDir() || !ops.sameFile(followed, target) {
		return "", nil, errors.Join(ErrUnsafeNamespace, err)
	}
	switch policy {
	case windowsTargetRejectAllReparse:
		if isWindowsReparsePoint(target) {
			return "", nil, ErrUnsafeNamespace
		}
		return resolved, followed, nil
	case windowsTargetAllowNonLinkDirReparse:
		targetLink, err := ops.isLink(resolved, target)
		if err != nil || targetLink {
			return "", nil, errors.Join(ErrUnsafeNamespace, err)
		}
		return resolved, followed, nil
	default:
		return "", nil, ErrUnsafeNamespace
	}
}

// ancestorIdentity pins the preflighted directory's NTFS volume serial and
// file index eagerly at preflight time because Go's Windows os.Lstat defers
// populating file IDs until os.SameFile reopens the path. Virtual filesystems
// that return all-zero indices or reject identity queries leave valid false so
// verification degrades gracefully instead of falsely rejecting them.
type ancestorIdentity struct {
	volumeSerial, fileIndexHigh, fileIndexLow uint32
	valid                                     bool
}

// preflightAncestorTarget validates the nearest existing ancestor of a missing
// destination read-only: symlinks and junctions resolve once, while non-link
// directory reparse points (e.g. OneDrive cloud placeholders) stay permitted
// both directly and as link targets so creating a fresh subdirectory under them
// is not falsely rejected. Opening with FILE_ADD_SUBDIRECTORY verifies NTFS
// create-subfolder ACLs and read-only volume status without mutating the
// ancestor directory.
func preflightAncestorTarget(path string, info os.FileInfo) (string, ancestorIdentity, error) {
	// Win32 strips trailing dots/spaces when statting a final component, so
	// os.Lstat("...\exist ") resolves to "exist", yet creating children beneath
	// "...\exist \" fails later with ERROR_PATH_NOT_FOUND because intermediate
	// multi-dot/space segments are never stripped by Win32. Reject those invalid
	// intermediate aliases at preflight before dialing.
	if !linkresolve.HasWindowsExtendedOrDevicePrefix(path) &&
		filepath.Dir(path) != path &&
		(strings.HasSuffix(path, ".") || strings.HasSuffix(path, " ")) {
		return "", ancestorIdentity{}, errors.Join(ErrNameRejected, windows.ERROR_INVALID_NAME)
	}
	resolved, _, err := resolveAncestorTarget(path, info)
	if err != nil {
		return "", ancestorIdentity{}, err
	}
	h, err := windowsOpenExisting(resolved, windowsFileAddSubdirectory, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return "", ancestorIdentity{}, &os.PathError{Op: "open", Path: resolved, Err: err}
	}
	defer windows.CloseHandle(h)
	var fsFlags uint32
	if volErr := windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &fsFlags, nil, 0); volErr != nil {
		// Virtual or network filesystems may not implement volume attribute queries;
		// defer those to authoritative certification at materialization while
		// surfacing concrete volume I/O or write-protect failures immediately.
		if !isWindowsUnsupportedVolumeQuery(volErr) {
			return "", ancestorIdentity{}, &os.PathError{Op: "open", Path: resolved, Err: volErr}
		}
	} else if fsFlags&windows.FILE_READ_ONLY_VOLUME != 0 {
		return "", ancestorIdentity{}, &os.PathError{Op: "open", Path: resolved, Err: windows.ERROR_WRITE_PROTECT}
	}
	id, err := windowsHandleIdentity(h)
	if err != nil {
		return "", ancestorIdentity{}, &os.PathError{Op: "open", Path: resolved, Err: err}
	}
	return resolved, id, nil
}

func windowsHandleIdentity(h windows.Handle) (ancestorIdentity, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		if isWindowsUnsupportedVolumeQuery(err) {
			return ancestorIdentity{}, nil
		}
		return ancestorIdentity{}, err
	}
	if info.VolumeSerialNumber == 0 && info.FileIndexHigh == 0 && info.FileIndexLow == 0 {
		return ancestorIdentity{}, nil
	}
	return ancestorIdentity{
		volumeSerial:  info.VolumeSerialNumber,
		fileIndexHigh: info.FileIndexHigh,
		fileIndexLow:  info.FileIndexLow,
		valid:         true,
	}, nil
}

func verifyDeferredAncestorIdentity(path string, _ os.FileInfo, expected ancestorIdentity) error {
	if !expected.valid {
		return nil
	}
	h, err := windowsOpenExisting(path, 0, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		pathErr := &os.PathError{Op: "open", Path: path, Err: err}
		if errors.Is(err, fs.ErrNotExist) {
			return annotateNotExistAncestor(path, pathErr)
		}
		return pathErr
	}
	defer windows.CloseHandle(h)
	current, err := windowsHandleIdentity(h)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	if current != expected {
		return errors.Join(ErrUnsafeNamespace, ErrDestinationChanged)
	}
	return nil
}

func isWindowsUnsupportedVolumeQuery(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED) ||
		errors.Is(err, windows.ERROR_INVALID_PARAMETER)
}

// validateMissingContainerSegment rejects missing Windows -o segments that
// os.Lstat reports as fs.ErrNotExist (overlong UTF-16 names, NTFS ADS colons,
// DOS device names, dot/space-only segments) so preflight fails fast before
// connecting. Trailing dots/spaces after a non-empty stem stay allowed only on
// the leaf segment to match Win32 normalization; intermediate segments that
// survived filepath.Abs with trailing dots or spaces (e.g. "foo..", "foo ")
// cannot be traversed by Win32 CreateDirectory and are rejected up front.
func validateMissingContainerSegment(name string, isLeaf bool) error {
	if len(utf16.Encode([]rune(name))) > windowsMaxComponentUTF16 {
		return errors.Join(ErrNameRejected, windows.ERROR_FILENAME_EXCED_RANGE)
	}
	hasControl := strings.IndexFunc(name, func(r rune) bool { return r < 0x20 }) >= 0
	if name == "" || !filepath.IsLocal(name) || strings.ContainsAny(name, `<>:"|?*`) ||
		hasControl || strings.TrimRight(name, ". ") == "" || IsWindowsReservedDeviceName(name) {
		return errors.Join(ErrNameRejected, windows.ERROR_INVALID_NAME)
	}
	if !isLeaf && (strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ")) {
		return errors.Join(ErrNameRejected, windows.ERROR_INVALID_NAME)
	}
	return nil
}

// isDeferredLink rejects only symlinks and junctions during deferred ancestor
// and segment traversal so non-link directory reparse points (such as OneDrive
// cloud placeholders) stay consistent across preflight, probe, and
// materialization; the leaf container root itself is still strictly checked for
// all reparse points by openDirHandle / verifyOpenHandle.
func isDeferredLink(path string, info os.FileInfo) (bool, error) {
	return isWindowsContainerLink(path, info)
}

// classifyDeferredLeafOpenError refines an openDirHandle namespace rejection on
// a deferred leaf so concurrent replacement by a symlink/junction or regular
// file surfaces the same reason as earlier segment checks, without tagging
// non-link reparse directories (cloud placeholders) as changed.
func classifyDeferredLeafOpenError(path string, err error) error {
	if !errors.Is(err, ErrUnsafeNamespace) || errors.Is(err, ErrDestinationChanged) || errors.Is(err, ErrNotDirectory) {
		return err
	}
	info, statErr := os.Lstat(path)
	if statErr != nil {
		return err
	}
	if link, linkErr := isWindowsContainerLink(path, info); linkErr == nil && link {
		return errors.Join(err, ErrDestinationChanged)
	}
	if !info.IsDir() {
		return errors.Join(err, ErrNotDirectory)
	}
	return err
}

func isWindowsReparsePoint(info os.FileInfo) bool {
	if info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	native, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && native.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

func isWindowsLinkReparseTag(tag uint32) bool {
	return tag == windows.IO_REPARSE_TAG_SYMLINK || tag == windows.IO_REPARSE_TAG_MOUNT_POINT
}

func isWindowsContainerLink(path string, info os.FileInfo) (bool, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		return true, nil
	}
	if !isWindowsReparsePoint(info) {
		return false, nil
	}
	tag, err := windowsReparseTag(path)
	if err != nil {
		return false, err
	}
	return isWindowsLinkReparseTag(tag), nil
}

// windowsCreateFilePath mirrors Go's os.fixLongPath before raw windows.CreateFile
// calls so openDirHandle matches os.Lstat and os.Mkdir on standard Windows
// (LongPathsEnabled == 0): short paths (< 248 bytes) stay unmodified to preserve
// native Win32 normalization, while long paths are canonicalized via FullPath
// before prepending \\?\ or \\?\UNC\.
func windowsCreateFilePath(path string) (string, error) {
	if path == "" || linkresolve.HasWindowsExtendedOrDevicePrefix(path) {
		return path, nil
	}
	pathLen := len(path)
	if !filepath.IsAbs(path) {
		if wd, err := os.Getwd(); err == nil {
			pathLen += len(wd) + 1
		}
	}
	if pathLen < windowsMaxShortDirPath {
		return path, nil
	}
	full, err := windows.FullPath(path)
	if err != nil {
		return "", err
	}
	return linkresolve.AddWindowsExtendedPrefix(full), nil
}

func windowsOpenExisting(path string, access, flags uint32) (windows.Handle, error) {
	openPath, err := windowsCreateFilePath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	encoded, err := windows.UTF16PtrFromString(openPath)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(encoded, access, windowsShareAll, nil, windows.OPEN_EXISTING, flags, 0)
}

func windowsHandleReparseTag(handle windows.Handle) (uint32, error) {
	var tagInfo fileAttributeTagInfo
	err := windows.GetFileInformationByHandleEx(handle, windows.FileAttributeTagInfo,
		(*byte)(unsafe.Pointer(&tagInfo)), uint32(unsafe.Sizeof(tagInfo)))
	if err != nil {
		return 0, err
	}
	if tagInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return 0, nil
	}
	return tagInfo.ReparseTag, nil
}

func windowsReparseTag(path string) (uint32, error) {
	handle, err := windowsOpenExisting(path, 0, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(handle)
	return windowsHandleReparseTag(handle)
}

func validateWindowsResolvedHandleAttrs(
	fileAttrs uint32,
	reparseTag func() (uint32, error),
	policy windowsTargetReparsePolicy,
) error {
	if fileAttrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return ErrUnsafeNamespace
	}
	if fileAttrs&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return nil
	}
	if policy != windowsTargetAllowNonLinkDirReparse {
		return ErrUnsafeNamespace
	}
	tag, err := reparseTag()
	if err != nil {
		return errors.Join(ErrUnsafeNamespace, err)
	}
	if isWindowsLinkReparseTag(tag) {
		return ErrUnsafeNamespace
	}
	return nil
}

func windowsResolvedDirectoryPath(path string, policy windowsTargetReparsePolicy) (string, error) {
	handle, err := windowsOpenExisting(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return "", err
	}
	if err := validateWindowsResolvedHandleAttrs(info.FileAttributes, func() (uint32, error) {
		return windowsHandleReparseTag(handle)
	}, policy); err != nil {
		return "", err
	}
	return linkresolve.WindowsFinalPathByHandle(handle)
}

func openDirHandle(path string) (*Dir, error) {
	h, err := windowsOpenExisting(path, windowsDirReadAccess,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if _, err := verifyOpenHandle(h, true); err != nil {
		return nil, err
	}
	return openedDir(os.NewFile(uintptr(h), path))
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
