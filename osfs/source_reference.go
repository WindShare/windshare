package osfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/windshare/windshare/core/catalog"
)

// RootSlot indexes the retained root authorities owned by one filesystem source.
type RootSlot uint16

const sourceReferenceHeaderBytes = 3
const sourceReferenceVersion = 1
const maxNativeSourcePathBytes = catalog.MaxSourceReferenceBytes - sourceReferenceHeaderBytes

var errNativeSourcePathTooLong = fmt.Errorf("%w: native source path too long", catalog.ErrInvalidPath)

type sourceLocation struct {
	slot  RootSlot
	path  string
	depth int
}

func (location sourceLocation) RootSlot() RootSlot   { return location.slot }
func (location sourceLocation) RelativePath() string { return location.path }

type scanParent struct {
	locator sourceLocation
	public  catalog.SourcePathExtent
}

// The native locator excludes the selected root and preserves its descendants'
// exact spelling. Compute the public extent once for all siblings in this scan.
func newScanParent(rootName string, locator sourceLocation) (scanParent, error) {
	path, err := catalog.MeasureSourcePath(rootName, locator.path)
	if err != nil {
		// Only previously admitted directories may be scanned.
		return scanParent{}, catalog.NewPermanentScanError(errors.Join(catalog.ErrDirectoryStale, err))
	}
	return scanParent{locator: locator, public: path}, nil
}

func (parent scanParent) child(name string) (catalog.SourceReference, catalog.SourceOmission, error) {
	if _, err := parent.public.Child(name); err != nil {
		omission := catalog.SourceOmission{Name: name}
		pathErr, _ := errors.AsType[*catalog.InvalidPathError](err)
		switch {
		case errors.Is(err, catalog.ErrInvalidName):
			omission.Reason, omission.Detail = catalog.SourceOmissionName, err.Error()
		case pathErr != nil && pathErr.Reason == catalog.InvalidPathTooDeep:
			omission.Reason = catalog.SourceOmissionPathTooDeep
		case pathErr != nil && pathErr.Reason == catalog.InvalidPathTooLong:
			omission.Reason = catalog.SourceOmissionPathTooLong
		default:
			return catalog.SourceReference{}, catalog.SourceOmission{}, catalog.NewPermanentScanError(err)
		}
		return catalog.SourceReference{}, omission, nil
	}
	ref, err := newChildSourceReference(parent.locator, name)
	if errors.Is(err, errNativeSourcePathTooLong) {
		// Decomposed native spelling can exceed the private locator budget
		// even when its normalized public path is well within the limit.
		return catalog.SourceReference{}, catalog.SourceOmission{Name: name, Reason: catalog.SourceOmissionNativePathTooLong}, nil
	}
	if err != nil {
		return catalog.SourceReference{}, catalog.SourceOmission{}, catalog.NewPermanentScanError(err)
	}
	return ref, catalog.SourceOmission{}, nil
}

// NewSourceReference preserves native spelling and bytes independently of public
// catalog names. Normalizing this locator could open a different source object.
func NewSourceReference(slot RootSlot, relativePath string) (catalog.SourceReference, error) {
	if uint64(slot) >= catalog.MaxSelectedRoots {
		return catalog.SourceReference{}, errors.New("osfs: source root slot exceeds selected-root limit")
	}
	if _, err := validateSourcePath(relativePath); err != nil {
		return catalog.SourceReference{}, err
	}
	return encodeSourceReference(slot, relativePath)
}

// The parsed parent already owns the native path invariant. Only the new native
// component needs validation; public path admission belongs to scanParent.
func newChildSourceReference(parent sourceLocation, name string) (catalog.SourceReference, error) {
	if err := validateNativeSourceName(name); err != nil {
		return catalog.SourceReference{}, err
	}
	size := len(name)
	if parent.path != "" {
		size += len(parent.path) + 1
	}
	if err := validateSourcePathBounds(size, parent.depth+1); err != nil {
		return catalog.SourceReference{}, err
	}
	if parent.path != "" {
		name = parent.path + "/" + name
	}
	return encodeSourceReference(parent.slot, name)
}

func encodeSourceReference(slot RootSlot, relativePath string) (catalog.SourceReference, error) {
	raw := make([]byte, sourceReferenceHeaderBytes+len(relativePath))
	raw[0] = sourceReferenceVersion
	binary.BigEndian.PutUint16(raw[1:sourceReferenceHeaderBytes], uint16(slot))
	copy(raw[sourceReferenceHeaderBytes:], relativePath)
	return catalog.NewSourceReference(raw)
}

func parseSourceReference(reference catalog.SourceReference) (sourceLocation, error) {
	raw := reference.Bytes()
	if len(raw) < sourceReferenceHeaderBytes || raw[0] != sourceReferenceVersion {
		return sourceLocation{}, errors.New("osfs: invalid filesystem source reference")
	}
	slot := RootSlot(binary.BigEndian.Uint16(raw[1:sourceReferenceHeaderBytes]))
	path := string(raw[sourceReferenceHeaderBytes:])
	if uint64(slot) >= catalog.MaxSelectedRoots {
		return sourceLocation{}, errors.New("osfs: source root slot exceeds selected-root limit")
	}
	depth, err := validateSourcePath(path)
	if err != nil {
		return sourceLocation{}, err
	}
	return sourceLocation{slot: slot, path: path, depth: depth}, nil
}

func validateSourcePath(path string) (int, error) {
	if path == "" {
		return 0, nil
	}
	depth := strings.Count(path, "/") + 1
	if err := validateSourcePathBounds(len(path), depth); err != nil {
		return 0, err
	}
	index := 0
	for component := range strings.SplitSeq(path, "/") {
		if err := validateNativeSourceName(component); err != nil {
			return 0, fmt.Errorf("component %d: %w", index, err)
		}
		index++
	}
	return depth, nil
}

func validateSourcePathBounds(size, depth int) error {
	if size > maxNativeSourcePathBytes {
		return fmt.Errorf("%w: %d bytes; limit is %d", errNativeSourcePathTooLong, size, maxNativeSourcePathBytes)
	}
	if depth > catalog.MaxPathDepth {
		return fmt.Errorf("%w: got %d components", catalog.ErrPathTooDeep, depth)
	}
	return nil
}

func validateNativeSourceName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("%w: native source name must be a single relative component", catalog.ErrInvalidPath)
	}
	// Backslash and colon are ordinary Unix bytes, but invoke separators or
	// alternate streams on Windows. Private locators follow their owning host.
	if os.PathSeparator == '\\' && strings.ContainsAny(name, "\\:") {
		return fmt.Errorf("%w: native source name contains Windows path syntax", catalog.ErrInvalidPath)
	}
	return nil
}
