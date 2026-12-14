//go:build !windows

package osfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/osfs/internal/linkresolve"
	"github.com/windshare/windshare/osfs/internal/pathfailure"
)

type sourceObjectIdentity struct {
	info fs.FileInfo
}

func (identity sourceObjectIdentity) sameObject(other sourceObjectIdentity) bool {
	if identity.info == nil || other.info == nil {
		return false
	}
	return identity.info.IsDir() == other.info.IsDir() && os.SameFile(identity.info, other.info)
}

type rootInspector struct{}

func newRootInspector([]*os.Root) (rootInspector, error) { return rootInspector{}, nil }
func (rootInspector) Close() error                       { return nil }

func (rootInspector) inspectRelativeRegularFile(
	root *os.Root,
	_ int,
	relative string,
) (sourceObjectIdentity, bool, error) {
	info, err := root.Lstat(relative)
	if err != nil {
		return sourceObjectIdentity{}, false, err
	}
	kind, _, err := inspectPOSIXPath(info, relative, root.OpenFile)
	return sourceObjectIdentity{info: info}, kind == sourceEntryRegularFile, err
}

type posixOpenFile func(string, int, fs.FileMode) (*os.File, error)

func posixEntryKind(mode fs.FileMode) sourceEntryKind {
	switch {
	case mode&fs.ModeSymlink != 0:
		return sourceEntrySymbolicLink
	case mode.IsDir():
		return sourceEntryDirectory
	case mode.IsRegular():
		return sourceEntryRegularFile
	default:
		return sourceEntrySpecialFile
	}
}

// openRootObjectNoRecall matches the Windows helper signature. POSIX has no
// per-open equivalent to Windows FILE_FLAG_OPEN_NO_RECALL, and os.Root.Open
// intentionally does not toggle Darwin's thread-scoped dataless I/O policy
// (setiopolicy_np / IOPOL_TYPE_VFS_MATERIALIZE_DATALESS_FILES). On Darwin,
// avoiding hydration of evicted cloud placeholders is therefore best-effort
// via pre-open checks (SF_DATALESS and legacy iCloud metadata):
// if an item dehydrates in the Lstat-to-open window under default macOS policy,
// root.Open may materialize it and clear SF_DATALESS before post-open fstat runs.
func openRootObjectNoRecall(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

func inspectSelectedRootKind(absolute string) (sourceObjectIdentity, sourceEntryKind, sourceEntryAudit, error) {
	before, err := os.Lstat(absolute)
	if err != nil {
		return sourceObjectIdentity{}, 0, sourceEntryAudit{}, err
	}
	kind, audit, err := inspectPOSIXPath(before, absolute, os.OpenFile)
	return sourceObjectIdentity{info: before}, kind, audit, err
}

func isSelectedRootLink(kind sourceEntryKind, _ sourceEntryAudit) bool {
	return kind == sourceEntrySymbolicLink
}

// resolveSelectedRootLink resolves an explicitly selected top-level symbolic
// link once through the kernel (honoring Linux fs.protected_symlinks) so the
// real regular file or directory can be pinned inside os.Root while keeping all
// descendants strictly no-follow.
func resolveSelectedRootLink(absolute string, _ sourceEntryAudit) (selectedLinkResolution, error) {
	return resolveSelectedRootLinkWith(absolute, linkresolve.POSIXOps{})
}

func resolveSelectedRootLinkWith(
	absolute string,
	ops linkresolve.POSIXOps,
) (selectedLinkResolution, error) {
	resolved, target, err := linkresolve.ResolvePOSIXTarget(absolute, ops)
	if err != nil {
		return selectedLinkResolution{}, classifyPOSIXLinkResolveError("resolve selected root link", absolute, err)
	}
	kind, audit, err := inspectPOSIXPath(target, resolved, os.OpenFile)
	if err != nil {
		return selectedLinkResolution{}, pathfailure.Filesystem("inspect selected link target", absolute, err)
	}
	if kind != sourceEntryDirectory && kind != sourceEntryRegularFile {
		return selectedLinkResolution{
			disposition: selectedLinkRejected,
			identity:    sourceObjectIdentity{info: target},
			kind:        kind,
			audit:       audit,
		}, nil
	}
	return selectedLinkResolution{
		disposition: selectedLinkResolved,
		openPath:    resolved,
		identity:    sourceObjectIdentity{info: target},
		kind:        kind,
		audit:       audit,
	}, nil
}

func classifyPOSIXLinkResolveError(operation, absolute string, err error) error {
	switch {
	case errors.Is(err, linkresolve.ErrSymlinkLoop):
		return fmt.Errorf("osfs: selected root %q is not a stable file or directory: %w", absolute, content.ErrUnsupportedStability)
	case errors.Is(err, linkresolve.ErrTargetMismatch):
		return fmt.Errorf("osfs: selected root %q changed during link resolution: %w", absolute, catalog.ErrDirectoryStale)
	default:
		return pathfailure.Filesystem(operation, absolute, err)
	}
}

func inspectRootChildKind(
	directory *os.Root,
	_ *os.File,
	entry fs.DirEntry,
) (sourceObjectIdentity, sourceEntryKind, sourceEntryAudit, error) {
	before, err := directory.Lstat(entry.Name())
	if err != nil {
		return sourceObjectIdentity{}, 0, sourceEntryAudit{}, err
	}
	kind, audit, err := inspectPOSIXPath(before, entry.Name(), directory.OpenFile)
	return sourceObjectIdentity{info: before}, kind, audit, err
}

func inspectOpenedSourceHandle(handle *os.File) (openedSourceHandle, error) {
	if handle == nil {
		return openedSourceHandle{}, os.ErrInvalid
	}
	info, err := handle.Stat()
	if err != nil {
		return openedSourceHandle{}, err
	}
	modified, err := catalogModifiedTime(info)
	if err != nil {
		return openedSourceHandle{}, err
	}
	kind, audit, err := inspectPOSIXHandle(info, handle)
	if err != nil {
		return openedSourceHandle{}, err
	}
	var size uint64
	if kind == sourceEntryRegularFile && info.Size() > 0 {
		size = uint64(info.Size())
	}
	return openedSourceHandle{
		identity: sourceObjectIdentity{info: info},
		kind:     kind,
		audit:    audit,
		size:     size,
		modified: modified,
	}, nil
}

func classifyRootRelativeOpenError(operation, relative string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return content.WithRevisionComparison(errors.Join(content.ErrRevisionStale, err), content.RevisionComparisonUnavailable)
	}
	return content.WithRevisionComparison(
		pathfailure.Filesystem(operation, relative, err), content.RevisionComparisonUnavailable,
	)
}

func isTransientRevisionOpenError(error) bool { return false }

var (
	posixStaleDirectoryScanErrors = []error{
		syscall.ENOTDIR,
		syscall.ESTALE,
		syscall.ELOOP,
	}
	posixPermanentDirectoryScanErrors = []error{
		syscall.ENAMETOOLONG,
		syscall.EINVAL,
		syscall.ENOTSUP,
		syscall.EOPNOTSUPP,
		syscall.ENOSYS,
		syscall.EBADF,
	}
)

func isPlatformStaleDirectoryScanError(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || matchesAnyError(err, posixStaleDirectoryScanErrors)
}

func isPlatformPermanentDirectoryScanError(err error) bool {
	return matchesAnyError(err, posixPermanentDirectoryScanErrors)
}

func inspectRootSegmentKind(current *os.Root, name string) (sourceEntryKind, error) {
	info, err := current.Lstat(name)
	if err != nil {
		return 0, err
	}
	kind, _, err := inspectPOSIXPath(info, name, current.OpenFile)
	return kind, err
}
