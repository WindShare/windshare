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
// positive evidence: only proven missing, type-change, or stale-handle errors
// become catalog.ErrDirectoryStale; only fs.ErrPermission becomes permanent
// permission denial; and only explicit policy or structural OS errors become
// permanent FailureKindPermanentIO. Unclassified OS/driver errors default to
// retryable FailureKindTransientIO because CatalogStore replays non-retryable
// failures to all receivers for the share lifetime, so an unlisted FUSE,
// removable-drive, or network-mount glitch must not permanently poison a
// directory.
func classifyDirectoryScanError(err error) error {
	if classified, known := classifyKnownDirectoryScanError(err); known {
		return classified
	}
	return catalog.NewTransientScanError(err, 0)
}

// classifyDirectoryOpenError classifies selected.authority.OpenRoot(path)
// failures. Go's os.Root.OpenRoot reports some genuine replacements with
// unexported errors (such as "not a directory" when a directory becomes a
// regular file, or errPathEscapes when replaced by a link pointing outside the
// root), so unclassified failures probe path segments without following links
// or recalling cloud placeholders before falling back to TransientIO.
func classifyDirectoryOpenError(authority *os.Root, path string, err error) error {
	if classified, known := classifyKnownDirectoryScanError(err); known {
		return classified
	}
	switch probeDirectoryOpenFailure(authority, path) {
	case directoryOpenProbeDrifted:
		return catalog.NewPermanentScanError(errors.Join(catalog.ErrDirectoryStale, err))
	case directoryOpenProbeCloudPlaceholder:
		return catalog.NewPermanentScanError(errors.Join(errSourceCloudPlaceholder, err))
	default:
		return catalog.NewTransientScanError(err, 0)
	}
}

func classifyKnownDirectoryScanError(err error) (error, bool) {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err, true
	case errors.Is(err, fs.ErrPermission):
		return catalog.NewPermanentScanError(err), true
	case isStaleDirectoryScanError(err):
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
	if errors.Is(err, catalog.ErrDirectoryStale) {
		return true
	}
	return isPlatformStaleDirectoryScanError(err)
}

func isPermanentDirectoryScanError(err error) bool {
	if errors.Is(err, errSourceCloudPlaceholder) ||
		errors.Is(err, content.ErrUnsupportedStability) ||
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

type directoryOpenProbeResult uint8

const (
	directoryOpenProbeInconclusive directoryOpenProbeResult = iota
	directoryOpenProbeDrifted
	directoryOpenProbeCloudPlaceholder
)

func probeDirectoryOpenFailure(authority *os.Root, path string) directoryOpenProbeResult {
	if authority == nil || path == "" || path == "." || !filepath.IsLocal(path) {
		return directoryOpenProbeInconclusive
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
			return directoryOpenProbeInconclusive
		}
		kind, err := inspectRootSegmentKind(current, segment)
		if err != nil {
			if isStaleDirectoryScanError(err) {
				return directoryOpenProbeDrifted
			}
			return directoryOpenProbeInconclusive
		}
		switch kind {
		case sourceEntryDirectory:
			if index == len(segments)-1 {
				return directoryOpenProbeInconclusive
			}
			next, openErr := current.OpenRoot(segment)
			if openErr != nil {
				if isStaleDirectoryScanError(openErr) {
					return directoryOpenProbeDrifted
				}
				return directoryOpenProbeInconclusive
			}
			if current != authority {
				_ = current.Close()
			}
			current = next
		case sourceEntryCloudPlaceholder:
			// A dehydrated cloud placeholder is a permanent policy refusal, not directory drift.
			return directoryOpenProbeCloudPlaceholder
		default:
			return directoryOpenProbeDrifted
		}
	}
	return directoryOpenProbeInconclusive
}
