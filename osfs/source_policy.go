package osfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

var errSourceCloudPlaceholder = errors.New("osfs: source item is not fully available on this device")

const (
	// macOS <sys/stat.h> SF_DATALESS marks APFS / FileProvider evicted cloud placeholders.
	darwinSFDataless       uint32 = 0x40000000
	darwinICloudStubSuffix        = ".icloud"
)

// The name is only a filter. An unreadable attribute must not turn an I/O
// failure into a claim that the user needs to download the file.
func classifyDarwinSource(
	kind sourceEntryKind, name string, flags uint32,
	probe func() (darwinCloudMetadata, error),
) (sourceEntryKind, sourceEntryAudit, error) {
	if kind == sourceEntrySymbolicLink {
		return kind, sourceEntryAudit{}, nil
	}
	metadata := darwinCloudMetadata{flags: flags}
	if kind == sourceEntryRegularFile && !isDarwinDatalessFlags(flags) && isDarwinICloudStubName(name) {
		var err error
		metadata, err = probe()
		if err != nil {
			return 0, sourceEntryAudit{}, err
		}
	}
	// The same file may have become dataless during the metadata lookup.
	if isDarwinDatalessFlags(metadata.flags) {
		return sourceEntryCloudPlaceholder, sourceEntryAudit{bsdFlags: metadata.flags}, nil
	}
	if metadata.hasItemName {
		return sourceEntryCloudPlaceholder, sourceEntryAudit{icloudStub: true}, nil
	}
	return kind, sourceEntryAudit{}, nil
}

type darwinCloudMetadata struct {
	flags       uint32
	hasItemName bool
}

func isDarwinICloudStubName(name string) bool {
	return len(name) > len(darwinICloudStubSuffix)+1 &&
		strings.HasPrefix(name, ".") &&
		strings.HasSuffix(name, darwinICloudStubSuffix)
}

func isDarwinDatalessFlags(flags uint32) bool {
	return flags&darwinSFDataless != 0
}

// openedSourceHandle captures the classified kind, audit metadata, object
// identity, size, and modification time from one already-open handle so callers
// do not repeat redundant stat/handle syscalls.
type openedSourceHandle struct {
	identity sourceObjectIdentity
	kind     sourceEntryKind
	audit    sourceEntryAudit
	size     uint64
	modified catalog.ModifiedTime
}

type sourceEntryKind uint8

const (
	sourceEntryDirectory sourceEntryKind = iota + 1
	sourceEntryRegularFile
	sourceEntrySymbolicLink
	sourceEntryReparsePoint
	sourceEntryCloudPlaceholder
	sourceEntrySpecialFile
)

// sourceEntryAudit carries platform metadata for structured diagnostic logs on
// cloud entries and rejected reparse points. Ordinary local files keep the zero value.
// Windows uses attributes/reparseTag/placeholderState; Darwin uses bsdFlags
// (Stat_t.Flags) for APFS/FileProvider dataless placeholders and icloudStub for
// legacy iCloud Drive (.name.icloud) stub files.
type sourceEntryAudit struct {
	attributes       uint32
	reparseTag       uint32
	placeholderState uint32
	bsdFlags         uint32
	hydratedCloud    bool
	hasCloudState    bool
	icloudStub       bool
}

func (a sourceEntryAudit) hasWindowsAudit() bool {
	return a.hydratedCloud || a.reparseTag != 0 || a.attributes != 0 || a.hasCloudState
}

func (a sourceEntryAudit) present() bool {
	return a.hasWindowsAudit() || a.bsdFlags != 0 || a.icloudStub
}

func omissionForEntryKind(kind sourceEntryKind) catalog.SourceOmissionReason {
	switch kind {
	case sourceEntryDirectory, sourceEntryRegularFile:
		return catalog.SourceOmissionNone
	case sourceEntrySymbolicLink:
		return catalog.SourceOmissionSymbolicLink
	case sourceEntryReparsePoint:
		return catalog.SourceOmissionReparsePoint
	case sourceEntryCloudPlaceholder:
		return catalog.SourceOmissionCloudPlaceholder
	default:
		return catalog.SourceOmissionSpecialFile
	}
}

type selectedLinkDisposition uint8

const (
	selectedLinkResolved selectedLinkDisposition = iota + 1
	selectedLinkRejected
)

// selectedLinkResolution records the explicit outcome of resolving a caller-
// selected top-level symbolic link or Windows directory junction once through
// the kernel before pinning its canonical target with os.Root.
type selectedLinkResolution struct {
	disposition selectedLinkDisposition
	openPath    string
	identity    sourceObjectIdentity
	kind        sourceEntryKind
	audit       sourceEntryAudit
}

// readDirectoryEntries wraps handle.ReadDir and translates Go's leaked
// internal/poll.ErrFileClosing on Unix/Darwin closed handles into fs.ErrClosed.
// Unlike Read/Stat/Close, Go's os/dir_unix.go and os/dir_darwin.go construct
// PathError directly without File.wrapErr, leaving closed-handle ReadDir errors
// unmatched by fs.ErrClosed (which would otherwise default to TransientIO).
func readDirectoryEntries(handle *os.File, count int) ([]fs.DirEntry, error) {
	entries, err := handle.ReadDir(count)
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, fs.ErrClosed) || handle == nil {
		return entries, err
	}
	// Probe only on the error path: File.Stat passes through File.wrapErr,
	// turning poll.ErrFileClosing into fs.ErrClosed inside fd.incref without
	// issuing a syscall when the descriptor is already closed on Unix/Darwin.
	if _, statErr := handle.Stat(); errors.Is(statErr, fs.ErrClosed) {
		return entries, &fs.PathError{Op: "readdirent", Path: handle.Name(), Err: fs.ErrClosed}
	}
	return entries, err
}

// classifyDirectoryScanError classifies directory-level scan failures using
// positive evidence: only proven missing, type-change, stale-handle, or
// mid-share cloud placeholder dehydration errors become catalog.ErrDirectoryStale;
// only fs.ErrPermission becomes permanent permission denial; and only explicit
// unsupported-stability or structural OS errors become permanent
// FailureKindPermanentIO. Unclassified OS/driver errors default to retryable
// FailureKindTransientIO because CatalogStore replays non-retryable failures to
// all receivers for the share lifetime, so an unlisted FUSE, removable-drive, or
// network-mount glitch must not permanently poison a directory.
func classifyDirectoryScanError(err error) error {
	if classified, known := classifyKnownDirectoryScanError(err); known {
		return classified
	}
	return catalog.NewTransientScanError(err, 0)
}

type directorySegmentInspector func(*os.Root, string) (sourceEntryKind, error)

// Only Darwin needs to check each ancestor before a successful lookup.
// Other platforms keep their direct root-relative operations.
func sourceDirectoryChecks() directorySegmentInspector {
	if runtime.GOOS == "darwin" {
		return inspectRootSegmentKind
	}
	return nil
}

func (inspect directorySegmentInspector) open(authority *os.Root, path string) (*os.Root, error) {
	if inspect == nil {
		return authority.OpenRoot(path)
	}
	return walkLocalDirectory(authority, path, inspect, (*os.Root).OpenRoot)
}

// Source references already have validated, slash-separated native components.
// Borrow the authority for direct lookups, including selected single files.
func (inspect directorySegmentInspector) fileParent(authority *os.Root, relative string) (*os.Root, string, error) {
	if inspect != nil {
		if split := strings.LastIndexByte(relative, '/'); split >= 0 {
			parent, err := inspect.open(authority, relative[:split])
			return parent, relative[split+1:], err
		}
	}
	return authority, relative, nil
}

// Go's os.Root.OpenRoot reports some genuine replacements with unexported
// errors (e.g. a regular file or escaping symlink). Only positive evidence of
// drift may turn an unknown open failure into a permanent catalog failure.
func classifyDirectoryOpenError(authority *os.Root, path string, err error) error {
	return classifyDirectoryOpenErrorWith(authority, path, err, inspectRootSegmentKind)
}

func classifyDirectoryOpenErrorWith(
	authority *os.Root, path string, err error, inspect directorySegmentInspector,
) error {
	if classified, known := classifyKnownDirectoryScanError(err); known {
		return classified
	}
	if path != "." && filepath.IsLocal(path) {
		_, probeErr := walkLocalDirectory(authority, path, inspect, nil)
		if isStaleDirectoryScanError(probeErr) {
			return catalog.NewPermanentScanError(errors.Join(catalog.ErrDirectoryStale, err))
		}
	}
	return catalog.NewTransientScanError(err, 0)
}

func classifyKnownDirectoryScanError(err error) (error, bool) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err, true
	case errors.Is(err, fs.ErrPermission):
		return catalog.NewPermanentScanError(err), true
	case isStaleDirectoryScanError(err):
		if errors.Is(err, errSourceCloudPlaceholder) {
			// Directories reaching ScanDirectory were already hydrated at
			// publication; mid-share dehydration is source drift, matching
			// file-level ErrRevisionStale. Replace rather than join so
			// SelectedFileSource.classifySourceError also reports SourceFailureStale.
			return catalog.NewPermanentScanError(catalog.ErrDirectoryStale), true
		}
		if errors.Is(err, catalog.ErrDirectoryStale) {
			return catalog.NewPermanentScanError(err), true
		}
		return catalog.NewPermanentScanError(errors.Join(catalog.ErrDirectoryStale, err)), true
	case isPermanentDirectoryScanError(err):
		return catalog.NewPermanentScanError(err), true
	default:
		return nil, false
	}
}

func isStaleDirectoryScanError(err error) bool {
	if errors.Is(err, catalog.ErrDirectoryStale) || errors.Is(err, errSourceCloudPlaceholder) {
		return true
	}
	return isPlatformStaleDirectoryScanError(err)
}

func isPermanentDirectoryScanError(err error) bool {
	if errors.Is(err, content.ErrUnsupportedStability) ||
		errors.Is(err, fs.ErrClosed) ||
		errors.Is(err, fs.ErrInvalid) {
		return true
	}
	return isPlatformPermanentDirectoryScanError(err)
}

func matchesAnyError(err error, targets []error) bool {
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// A lookup through a dataless ancestor can materialize it even for Lstat (Apple
// TN3150). Check one component at a time from the last pinned directory. The
// failure probe stops at the leaf so it never retries a failed open.
func walkLocalDirectory(
	authority *os.Root, path string, inspect directorySegmentInspector,
	openLeaf func(*os.Root, string) (*os.Root, error),
) (*os.Root, error) {
	if authority == nil || inspect == nil {
		return nil, fs.ErrInvalid
	}
	path = filepath.ToSlash(path)
	current := authority
	defer func() {
		if current != authority {
			_ = current.Close()
		}
	}()
	for {
		name, rest, more := strings.Cut(path, "/")
		if name == "" || name == ".." || (name == "." && (current != authority || more)) {
			return nil, fs.ErrInvalid
		}
		kind, err := inspect(current, name)
		if err != nil {
			return nil, err
		}
		if kind == sourceEntryCloudPlaceholder {
			return nil, errSourceCloudPlaceholder
		}
		if kind != sourceEntryDirectory {
			return nil, catalog.ErrDirectoryStale
		}
		if !more {
			if openLeaf == nil {
				return nil, nil
			}
			return openLeaf(current, name)
		}
		next, err := current.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		if current != authority {
			_ = current.Close()
		}
		current, path = next, rest
	}
}
