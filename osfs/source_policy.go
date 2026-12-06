package osfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
)

var errSourceCloudPlaceholder = errors.New("osfs: source item is not fully available on this device")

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
type sourceEntryAudit struct {
	attributes       uint32
	reparseTag       uint32
	placeholderState uint32
	hydratedCloud    bool
	hasCloudState    bool
}

func (a sourceEntryAudit) present() bool {
	return a.hydratedCloud || a.reparseTag != 0 || a.attributes != 0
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

// classifyDirectoryScanError classifies directory-level scan failures using
// positive evidence: only explicit missing, type-change, or stale-handle errors
// become catalog.ErrDirectoryStale (which persists a terminal source-changed
// state on receivers). Unknown OS or filesystem errors fail permanently as
// unavailable (FailureKindPermanentIO) instead of falsely asserting source drift.
func classifyDirectoryScanError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, fs.ErrPermission):
		return catalog.NewPermanentScanError(err)
	case isStaleDirectoryScanError(err):
		if errors.Is(err, catalog.ErrDirectoryStale) {
			return catalog.NewPermanentScanError(err)
		}
		return catalog.NewPermanentScanError(errors.Join(catalog.ErrDirectoryStale, err))
	case errors.Is(err, errSourceCloudPlaceholder), errors.Is(err, content.ErrUnsupportedStability):
		return catalog.NewPermanentScanError(err)
	case isTransientDirectoryScanError(err):
		return catalog.NewTransientScanError(err, 0)
	default:
		return catalog.NewPermanentScanError(err)
	}
}

// classifyDirectoryOpenError classifies selected.authority.OpenRoot(path)
// failures. Go's os.Root.OpenRoot reports some genuine replacements with
// unexported errors (such as "not a directory" on Unix when a directory becomes
// a regular file, or errPathEscapes when replaced by a link pointing outside
// the root), so unclassified failures probe path segments without following
// links or recalling cloud placeholders before falling back to PermanentIO.
func classifyDirectoryOpenError(authority *os.Root, path string, err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, fs.ErrPermission),
		isStaleDirectoryScanError(err),
		errors.Is(err, errSourceCloudPlaceholder),
		errors.Is(err, content.ErrUnsupportedStability),
		isTransientDirectoryScanError(err):
		return classifyDirectoryScanError(err)
	}
	if probeDirectoryPathDrift(authority, path) {
		return catalog.NewPermanentScanError(errors.Join(catalog.ErrDirectoryStale, err))
	}
	return catalog.NewPermanentScanError(err)
}

func isStaleDirectoryScanError(err error) bool {
	if errors.Is(err, catalog.ErrDirectoryStale) {
		return true
	}
	// On Windows, Go's syscall.Errno.Is maps ERROR_BAD_NETPATH to fs.ErrNotExist
	// even though transient SMB reachability drops do not prove directory drift.
	if isTransientDirectoryScanError(err) {
		return false
	}
	return errors.Is(err, fs.ErrNotExist) || isPlatformStaleDirectoryScanError(err)
}

func matchesAnyError(err error, targets []error) bool {
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func probeDirectoryPathDrift(authority *os.Root, path string) bool {
	if authority == nil || path == "" || path == "." || !filepath.IsLocal(path) {
		return false
	}
	segments := strings.Split(filepath.ToSlash(path), "/")
	current := authority
	defer func() {
		if current != authority && current != nil {
			_ = current.Close()
		}
	}()
	for index, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		kind, err := inspectRootSegmentKind(current, segment)
		if err != nil {
			return isStaleDirectoryScanError(err)
		}
		switch kind {
		case sourceEntryDirectory:
			if index == len(segments)-1 {
				return false
			}
			next, openErr := current.OpenRoot(segment)
			if openErr != nil {
				return isStaleDirectoryScanError(openErr)
			}
			if current != authority {
				_ = current.Close()
			}
			current = next
		case sourceEntryCloudPlaceholder:
			// A dehydrated cloud placeholder is a policy failure, not directory drift.
			return false
		default:
			return true
		}
	}
	return false
}
