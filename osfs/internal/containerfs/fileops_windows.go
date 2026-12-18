//go:build windows

package containerfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// windowsFileRenameInformationEx is NT FILE_INFORMATION_CLASS value 65
// (Windows 10 RS1+). golang.org/x/sys/windows defines FileRenameInformation
// (10) and FileRenameInfoEx (22, for SetFileInformationByHandle) but omits
// the NtSetInformationFile class constant.
const windowsFileRenameInformationEx uint32 = 65

type renameInformation struct {
	Flags  uint32
	Root   windows.Handle
	Length uint32
	Name   [1]uint16
}

type fileDispositionInfoEx struct{ Flags uint32 }
type fileDispositionInfo struct{ DeleteFile byte }

type fileBasicInfo struct {
	CreationTime, LastAccessTime, LastWriteTime, ChangedTime int64
	FileAttributes, _                                        uint32
}

func isUnsupportedFileInfoExStatus(nt windows.NTStatus) bool {
	return nt == windows.STATUS_INVALID_INFO_CLASS ||
		nt == windows.STATUS_INVALID_PARAMETER ||
		nt == windows.STATUS_NOT_SUPPORTED ||
		nt == windows.STATUS_INVALID_DEVICE_REQUEST
}

// removeEmptyDir deletes path only when the opened no-follow handle is an
// actual non-reparse empty directory, preserving >MAX_PATH support via
// windowsCreateFilePath while never removing regular files, symlinks, or
// junctions that replaced a freshly created directory.
func removeEmptyDir(path string) error {
	h, err := windowsOpenExisting(
		path,
		windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
	)
	if err != nil {
		return err
	}
	if _, err := verifyOpenHandle(h, true); err != nil {
		return err
	}
	setErr := deleteOpenEmptyDirHandle(h)
	return errors.Join(setErr, windows.CloseHandle(h))
}

// deleteOpenEmptyDirHandle prefers NTFS POSIX delete semantics so a scanner
// holding FILE_SHARE_DELETE on a freshly created child directory does not leave
// a delete-pending entry blocking rollback of its newly created parent, falling
// back to legacy FileDispositionInfo on filesystems without Ex support.
func deleteOpenEmptyDirHandle(h windows.Handle) error {
	var iosb windows.IO_STATUS_BLOCK
	ex := fileDispositionInfoEx{
		Flags: windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS,
	}
	err := windows.NtSetInformationFile(h, &iosb, (*byte)(unsafe.Pointer(&ex)),
		uint32(unsafe.Sizeof(ex)), windows.FileDispositionInformationEx)
	if err == nil {
		return nil
	}
	if nt, ok := errors.AsType[windows.NTStatus](err); ok {
		if !isUnsupportedFileInfoExStatus(nt) {
			return nt.Errno()
		}
	} else {
		return err
	}
	disp := fileDispositionInfo{DeleteFile: 1}
	return windows.SetFileInformationByHandle(
		h,
		windows.FileDispositionInfo,
		(*byte)(unsafe.Pointer(&disp)),
		uint32(unsafe.Sizeof(disp)),
	)
}

func UnlinkVerifiedFile(dir *Dir, name string, expected *os.File) error {
	return withVerifiedWindowsEntry(dir, name, expected, deleteOpenHandle)
}

func deleteOpenHandle(h windows.Handle) error {
	var iosb windows.IO_STATUS_BLOCK
	ex := fileDispositionInfoEx{
		Flags: windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE,
	}
	err := windows.NtSetInformationFile(h, &iosb, (*byte)(unsafe.Pointer(&ex)),
		uint32(unsafe.Sizeof(ex)), windows.FileDispositionInformationEx)
	if err == nil {
		return nil
	}
	if nt, ok := errors.AsType[windows.NTStatus](err); ok {
		if isUnsupportedFileInfoExStatus(nt) {
			return deleteOpenHandleFallback(h)
		}
		return nt.Errno()
	}
	return err
}

func deleteOpenHandleFallback(h windows.Handle) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err == nil &&
		info.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		wh, err := ntCreateRelative(h, "", windows.FILE_WRITE_ATTRIBUTES|windows.SYNCHRONIZE, windows.FILE_OPEN, 0, windowsShareAll)
		if err != nil {
			return err
		}
		attrs := info.FileAttributes &^ windows.FILE_ATTRIBUTE_READONLY
		if attrs == 0 {
			attrs = windows.FILE_ATTRIBUTE_NORMAL
		}
		basic := fileBasicInfo{FileAttributes: attrs}
		setErr := windows.SetFileInformationByHandle(wh, windows.FileBasicInfo,
			(*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic)))
		_ = windows.CloseHandle(wh)
		if setErr != nil {
			return setErr
		}
	}
	disp := fileDispositionInfo{DeleteFile: 1}
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo,
		(*byte)(unsafe.Pointer(&disp)), uint32(unsafe.Sizeof(disp)))
}

func renameHandle(handle windows.Handle, parent *Dir, name string, replace bool) error {
	if parent == nil || parent.handle == nil {
		return fs.ErrClosed
	}
	encoded, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	encoded = encoded[:len(encoded)-1]
	var layout renameInformation
	buffer := make([]byte, int(unsafe.Offsetof(layout.Name))+2*len(encoded))
	value := (*renameInformation)(unsafe.Pointer(&buffer[0]))
	value.Root = windows.Handle(parent.handle.Fd())
	value.Length = uint32(2 * len(encoded))
	copy(unsafe.Slice(&value.Name[0], len(encoded)), encoded)

	err = applyRenameInformation(replace, func(flags, class uint32) error {
		value.Flags = flags
		var status windows.IO_STATUS_BLOCK
		return windows.NtSetInformationFile(handle, &status, &buffer[0], uint32(len(buffer)), class)
	})
	runtime.KeepAlive(parent.handle)
	if nt, ok := errors.AsType[windows.NTStatus](err); ok {
		err = nt.Errno()
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return errors.Join(ErrNamespaceCollision, fs.ErrExist, err)
	}
	if !replace {
		return noReplaceError(err)
	}
	return err
}

// applyRenameInformation uses NTFS POSIX overwrite semantics when replace is
// requested so concurrent FILE_SHARE_DELETE readers do not block atomic file
// replacement, while falling back to legacy FileRenameInformation on
// filesystems without FileRenameInformationEx. No-replace publication keeps
// legacy FileRenameInformation directly.
func applyRenameInformation(replace bool, setInfo func(flags, class uint32) error) error {
	if !replace {
		return setInfo(0, windows.FileRenameInformation)
	}
	const posixReplaceFlags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	err := setInfo(posixReplaceFlags, windowsFileRenameInformationEx)
	if err == nil {
		return nil
	}
	if nt, ok := errors.AsType[windows.NTStatus](err); ok && isUnsupportedFileInfoExStatus(nt) {
		return setInfo(windows.FILE_RENAME_REPLACE_IF_EXISTS, windows.FileRenameInformation)
	}
	return err
}

func noReplaceError(err error) error {
	if errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED) {
		return errors.Join(ErrUnsupportedOutput, err)
	}
	return err
}

// Windows antivirus and search-indexer minifilters routinely hold handles on
// freshly written files for 10-200ms, causing rename handle opens or
// NtSetInformationFile calls to return ACCESS_DENIED or SHARING_VIOLATION.
var windowsRenameBackoff = [...]time.Duration{
	5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond,
	40 * time.Millisecond, 80 * time.Millisecond, 160 * time.Millisecond,
}

func retryWindowsRename(attempt func() error, wait func(time.Duration)) error {
	return retryAdmittedRename(allowPublication, attempt, wait)
}

func retryAdmittedRename(gate PublicationGate, attempt func() error, wait func(time.Duration)) error {
	for i := 0; ; i++ {
		// A task rejection may itself wrap a sharing or access error. Only
		// failures from an admitted native rename warrant another attempt.
		var retry bool
		err := gate(func() error {
			err := attempt()
			retry = isTransientWindowsRenameError(err)
			return err
		})
		if !retry || i >= len(windowsRenameBackoff) {
			return err
		}
		wait(windowsRenameBackoff[i])
	}
}

func isTransientWindowsRenameError(err error) bool {
	if err == nil || errors.Is(err, ErrUnsafeNamespace) {
		return false
	}
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

func ReplaceChild(dir *Dir, srcName, dstName string) error {
	if err := validName(srcName); err != nil {
		return err
	}
	if err := validName(dstName); err != nil {
		return err
	}
	return retryWindowsRename(func() error {
		h, err := ntCreateAt(dir, srcName, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
			windows.FILE_OPEN, windowsSyncFileOpts)
		if err != nil {
			return wrapAtError("openat", dir, srcName, err, false)
		}
		if _, err := verifyOpenHandle(h, false); err != nil {
			return err
		}
		defer windows.CloseHandle(h)
		return renameHandle(h, dir, dstName, true)
	}, time.Sleep)
}

func (s *StagedFile) publishNoReplace(parent *Dir, name string, gate PublicationGate) error {
	return s.publishWithBackoff(parent, name, gate, time.Sleep)
}

func (s *StagedFile) publishWithBackoff(parent *Dir, name string, gate PublicationGate, wait func(time.Duration)) error {
	return retryAdmittedRename(gate, func() error {
		return withVerifiedWindowsEntry(s.dir, s.name, s.file, func(h windows.Handle) error {
			return renameHandle(h, parent, name, false)
		})
	}, wait)
}

// A pause needs only identity evidence. A scanner denying DELETE access
// should not prevent a valid checkpoint from being retained.
func (s *StagedFile) VerifyEntry() error {
	h, err := ntCreateAt(s.dir, s.name, windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN, windowsSyncFileOpts)
	if err != nil {
		return stageEntryOpenError(s.dir, s.name, err)
	}
	defer windows.CloseHandle(h)
	return verifyStageHandle(s.file, h)
}

// Rename and deletion must never follow the writer to a new name. Deny
// concurrent moves from the identity check through the mutation, releasing
// the handle before any retry so the next attempt verifies the entry anew.
func withVerifiedWindowsEntry(dir *Dir, name string, expected *os.File, mutate func(windows.Handle) error) error {
	h, err := ntCreateAtShared(dir, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN, windowsSyncFileOpts, windowsShareAll&^windows.FILE_SHARE_DELETE)
	if err != nil {
		return stageEntryOpenError(dir, name, err)
	}
	defer windows.CloseHandle(h)
	if err := verifyStageHandle(expected, h); err != nil {
		return err
	}
	return mutate(h)
}

func stageEntryOpenError(dir *Dir, name string, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return errors.Join(ErrStageDisplaced, err)
	}
	return wrapAtError("openat", dir, name, err, false)
}

func verifyStageHandle(expected *os.File, h windows.Handle) error {
	defer runtime.KeepAlive(expected)
	candidate, err := inspectOpenHandle(h, false)
	if err != nil {
		if errors.Is(err, ErrUnsafeNamespace) {
			return errors.Join(ErrStageDisplaced, err)
		}
		return err
	}
	return requireSameWindowsFile(windows.Handle(expected.Fd()), h, candidate)
}

// FILE_ID_INFO includes the volume serial and all 128 bits of a ReFS ID.
// Live handle comparisons use the struct directly, journals store its digest.
type windowsFileID struct {
	volume uint64
	id     [16]byte
}

func (id windowsFileID) nativeID() NativeObjectID {
	return FormatNativeObjectID(fmt.Sprintf("windows:%x:%x", id.volume, id.id))
}

func readWindowsFileID(h windows.Handle) (windowsFileID, error) {
	var id windowsFileID
	err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id)))
	if err == nil && id.id == [16]byte{} {
		return id, ErrUnsupportedOutput
	}
	return id, err
}

func windowsFileIDUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_CALL_NOT_IMPLEMENTED)
}

func windowsVolumeType(h windows.Handle) (string, error) {
	var filesystem [32]uint16
	if err := windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, nil, &filesystem[0], uint32(len(filesystem))); err != nil {
		return "", err
	}
	return windows.UTF16ToString(filesystem[:]), nil
}

func stablePublicationFilesystem(filesystem string) bool {
	// Only local NTFS/ReFS volumes guarantee persistent, rename-stable 128-bit
	// file IDs across restarts; FAT/exFAT and network/virtual mounts do not.
	switch strings.ToUpper(filesystem) {
	case "NTFS", "REFS":
		return true
	default:
		return false
	}
}

func NativePublicationIdentity(file *os.File) (NativeObjectID, error) {
	defer runtime.KeepAlive(file)
	h := windows.Handle(file.Fd())
	filesystem, err := windowsVolumeType(h)
	if err != nil {
		return "", err
	}
	if !stablePublicationFilesystem(filesystem) {
		return "", nil
	}
	id, err := readWindowsFileID(h)
	if windowsFileIDUnsupported(err) || errors.Is(err, ErrUnsupportedOutput) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id.nativeID(), nil
}

func DirPersistentIdentity(dir *Dir) (DirIdentity, error) {
	// Only reserved roots need a persistent identity. Keep ordinary subdirectory
	// traversal free of extra metadata queries.
	defer runtime.KeepAlive(dir.handle)
	h := windows.Handle(dir.handle.Fd())
	id, err := readWindowsFileID(h)
	if err == nil {
		return DirIdentity{Kind: DirIdentityNativeID, NativeID: id.nativeID()}, nil
	}
	if !windowsFileIDUnsupported(err) && !errors.Is(err, ErrUnsupportedOutput) {
		return DirIdentity{}, err
	}
	filesystem, err := windowsVolumeType(h)
	if err != nil {
		return DirIdentity{}, err
	}
	return windowsFallbackDirIdentity(filesystem, dir.fileNumber), nil
}

func windowsFallbackDirIdentity(filesystem string, number uint64) DirIdentity {
	// A legacy index can alias a different directory on ReFS. If the provider
	// cannot supply a full directory ID, bind the reservation inside the root.
	if filesystem == "" || strings.EqualFold(filesystem, "ReFS") || number == 0 {
		return DirIdentity{Kind: DirIdentityVolatile}
	}
	return NumberedDirIdentity(number)
}

func requireSameWindowsFile(original, h windows.Handle, candidate windows.ByHandleFileInformation) error {
	expected, err := readWindowsFileID(original)
	if err == nil {
		current, err := readWindowsFileID(h)
		if err != nil {
			return err
		}
		if current != expected {
			return ErrStageDisplaced
		}
		return nil
	}
	if !windowsFileIDUnsupported(err) {
		return err
	}
	filesystem, err := windowsVolumeType(original)
	if err != nil {
		return err
	}
	if filesystem == "" || strings.EqualFold(filesystem, "ReFS") {
		return ErrUnsupportedOutput
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(original, &info); err != nil {
		return err
	}
	if info.FileIndexHigh == 0 && info.FileIndexLow == 0 {
		return ErrUnsupportedOutput
	}
	if info.VolumeSerialNumber != candidate.VolumeSerialNumber || info.FileIndexHigh != candidate.FileIndexHigh || info.FileIndexLow != candidate.FileIndexLow {
		return ErrStageDisplaced
	}
	return nil
}

// Short bounded retry absorbs brief sharing or delete-pending races (such as
// legacy non-NTFS fallback renames or AV scanners) without stalling callers
// holding DirLock on permanent ACL permission errors.
var windowsShortOpenBackoff = [...]time.Duration{
	2 * time.Millisecond, 5 * time.Millisecond, 10 * time.Millisecond,
	20 * time.Millisecond, 40 * time.Millisecond,
}

func OpenChildFileRetry(
	parent *Dir,
	name string,
	flags int,
	mode fs.FileMode,
	profile OpenRetryProfile,
) (*os.File, error) {
	var backoff []time.Duration
	switch profile {
	case OpenRetryShort:
		backoff = windowsShortOpenBackoff[:]
	case OpenRetryStandard:
		backoff = windowsRenameBackoff[:]
	default:
		return OpenChildFile(parent, name, flags, mode)
	}
	return retryWindowsFileOpen(backoff, func() (*os.File, error) {
		return OpenChildFile(parent, name, flags, mode)
	}, time.Sleep)
}

func retryWindowsFileOpen(
	backoff []time.Duration,
	attempt func() (*os.File, error),
	wait func(time.Duration),
) (*os.File, error) {
	f, err := attempt()
	if !isTransientWindowsFileOpenError(err) {
		return f, err
	}
	for _, delay := range backoff {
		wait(delay)
		f, err = attempt()
		if !isTransientWindowsFileOpenError(err) {
			return f, err
		}
	}
	return nil, err
}

func isTransientWindowsFileOpenError(err error) bool {
	if err == nil || errors.Is(err, ErrUnsafeNamespace) {
		return false
	}
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_DELETE_PENDING)
}
