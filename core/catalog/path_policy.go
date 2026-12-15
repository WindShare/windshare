package catalog

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/windshare/windshare/core/internal/unicode15"
)

const (
	// This is a metadata budget, not a filesystem component limit. It leaves
	// room for UTF-16 native names and NFC expansion without unbounded records.
	MaxNameBytes = 4 << 10
	MaxPathBytes = 32 * 1024
	MaxPathDepth = 256
)

const PathPolicy = "windshare/path/v3-unicode-" + unicode15.Version

var (
	ErrInvalidName = errors.New("invalid catalog name")
	ErrInvalidPath = errors.New("invalid catalog path")
	ErrPathTooDeep = errors.New("catalog path exceeds maximum depth")
)

// InvalidNameReason classifies why CanonicalName rejected a component without
// carrying raw user text across diagnostic or IPC boundaries.
type InvalidNameReason uint8

const (
	InvalidNameInvalidUTF8 InvalidNameReason = iota + 1
	InvalidNameEmptyOrRelative
	InvalidNameTooLong
	InvalidNamePathSeparator
	InvalidNameControlOrFormat
)

func (reason InvalidNameReason) Valid() bool {
	return reason >= InvalidNameInvalidUTF8 && reason <= InvalidNameControlOrFormat
}

func (reason InvalidNameReason) String() string {
	switch reason {
	case InvalidNameInvalidUTF8:
		return "invalid_utf8"
	case InvalidNameEmptyOrRelative:
		return "empty_or_relative"
	case InvalidNameTooLong:
		return "too_long"
	case InvalidNamePathSeparator:
		return "path_separator"
	case InvalidNameControlOrFormat:
		return "control_or_format"
	default:
		return ""
	}
}

// InvalidNameError explains why CanonicalName rejected a candidate name while
// unwrapping to ErrInvalidName for sentinel callers.
type InvalidNameError struct {
	Reason       InvalidNameReason
	Character    rune
	HasCharacter bool
	ByteLength   int
}

func (err *InvalidNameError) Error() string {
	switch err.Reason {
	case InvalidNameInvalidUTF8:
		return fmt.Sprintf("%v: invalid UTF-8", ErrInvalidName)
	case InvalidNameEmptyOrRelative:
		return fmt.Sprintf("%v: empty or relative component", ErrInvalidName)
	case InvalidNameTooLong:
		return fmt.Sprintf("%v: NFC name is %d UTF-8 bytes; limit is %d", ErrInvalidName, err.ByteLength, MaxNameBytes)
	case InvalidNamePathSeparator:
		return fmt.Sprintf("%v: slash and backslash cannot occur inside a path component", ErrInvalidName)
	case InvalidNameControlOrFormat:
		if err.HasCharacter {
			return fmt.Sprintf("%v: unsupported control or format character %U", ErrInvalidName, err.Character)
		}
		return fmt.Sprintf("%v: unsupported control or format character", ErrInvalidName)
	default:
		return ErrInvalidName.Error()
	}
}

func (err *InvalidNameError) Unwrap() error { return ErrInvalidName }

// InvalidPathReason classifies why CanonicalPath rejected a catalog path
// without carrying raw user text, letting presenters distinguish path-syntax
// errors (such as slashes or "."/".." components) from component name failures.
type InvalidPathReason uint8

const (
	InvalidPathInvalidUTF8 InvalidPathReason = iota + 1
	InvalidPathEmpty
	InvalidPathTooLong
	InvalidPathBackslash
	InvalidPathLeadingSlash
	InvalidPathTrailingSlash
	InvalidPathTooDeep
	InvalidPathEmptyComponent
	InvalidPathCurrentDir
	InvalidPathParentDir
	InvalidPathInvalidName
)

func (reason InvalidPathReason) Valid() bool {
	return reason >= InvalidPathInvalidUTF8 && reason <= InvalidPathInvalidName
}

func (reason InvalidPathReason) String() string {
	switch reason {
	case InvalidPathInvalidUTF8:
		return "invalid_utf8"
	case InvalidPathEmpty:
		return "empty"
	case InvalidPathTooLong:
		return "too_long"
	case InvalidPathBackslash:
		return "backslash"
	case InvalidPathLeadingSlash:
		return "leading_slash"
	case InvalidPathTrailingSlash:
		return "trailing_slash"
	case InvalidPathTooDeep:
		return "too_deep"
	case InvalidPathEmptyComponent:
		return "empty_component"
	case InvalidPathCurrentDir:
		return "current_dir"
	case InvalidPathParentDir:
		return "parent_dir"
	case InvalidPathInvalidName:
		return "invalid_name"
	default:
		return ""
	}
}

// InvalidPathError explains why CanonicalPath rejected a candidate path while
// unwrapping to ErrInvalidPath (plus ErrPathTooDeep or NameError when
// applicable) for sentinel callers. Depth counts named path components
// (excluding empty, ".", and ".." components) so structural typos do not mask
// themselves as excessive depth.
type InvalidPathError struct {
	Reason            InvalidPathReason
	ComponentIndex    int
	HasComponentIndex bool
	ByteLength        int
	Depth             int
	NameError         *InvalidNameError
}

func (err *InvalidPathError) Error() string {
	switch err.Reason {
	case InvalidPathInvalidUTF8:
		return fmt.Sprintf("%v: invalid UTF-8", ErrInvalidPath)
	case InvalidPathEmpty:
		return fmt.Sprintf("%v: path is empty", ErrInvalidPath)
	case InvalidPathTooLong:
		if err.ByteLength > 0 {
			return fmt.Sprintf("%v: NFC path is %d UTF-8 bytes; limit is %d", ErrInvalidPath, err.ByteLength, MaxPathBytes)
		}
		return fmt.Sprintf("%v: NFC path exceeds %d UTF-8 bytes", ErrInvalidPath, MaxPathBytes)
	case InvalidPathBackslash:
		return fmt.Sprintf(`%v: path must use "/" separators, not "\"`, ErrInvalidPath)
	case InvalidPathLeadingSlash:
		return fmt.Sprintf(`%v: path must not start with "/"`, ErrInvalidPath)
	case InvalidPathTrailingSlash:
		return fmt.Sprintf(`%v: path must not end with "/"`, ErrInvalidPath)
	case InvalidPathTooDeep:
		if err.Depth > 0 {
			return fmt.Sprintf("%v: got %d components", ErrPathTooDeep, err.Depth)
		}
		return ErrPathTooDeep.Error()
	case InvalidPathEmptyComponent:
		if err.HasComponentIndex && err.ComponentIndex >= 0 {
			return fmt.Sprintf("%v: component %d: empty component", ErrInvalidPath, err.ComponentIndex)
		}
		return fmt.Sprintf("%v: empty component", ErrInvalidPath)
	case InvalidPathCurrentDir:
		if err.HasComponentIndex && err.ComponentIndex >= 0 {
			return fmt.Sprintf(`%v: component %d: "." component is not allowed`, ErrInvalidPath, err.ComponentIndex)
		}
		return fmt.Sprintf(`%v: "." component is not allowed`, ErrInvalidPath)
	case InvalidPathParentDir:
		if err.HasComponentIndex && err.ComponentIndex >= 0 {
			return fmt.Sprintf(`%v: component %d: ".." component is not allowed`, ErrInvalidPath, err.ComponentIndex)
		}
		return fmt.Sprintf(`%v: ".." component is not allowed`, ErrInvalidPath)
	case InvalidPathInvalidName:
		nameErr := ErrInvalidName
		if err.NameError != nil {
			nameErr = err.NameError
		}
		if err.HasComponentIndex && err.ComponentIndex >= 0 {
			return fmt.Sprintf("%v: component %d: %v", ErrInvalidPath, err.ComponentIndex, nameErr)
		}
		return fmt.Sprintf("%v: %v", ErrInvalidPath, nameErr)
	default:
		return ErrInvalidPath.Error()
	}
}

func (err *InvalidPathError) Unwrap() []error {
	switch err.Reason {
	case InvalidPathTooDeep:
		return []error{ErrPathTooDeep, ErrInvalidPath}
	case InvalidPathInvalidName:
		if err.NameError != nil {
			return []error{ErrInvalidPath, err.NameError}
		}
		return []error{ErrInvalidPath, ErrInvalidName}
	default:
		return []error{ErrInvalidPath}
	}
}

// General-category tables advance with the Go toolchain. Freezing the Unicode
// 15 Cf ranges keeps validation aligned with the versioned path identity.
var formatCharacterRanges = [...]struct {
	first rune
	last  rune
}{
	{0x00ad, 0x00ad},
	{0x0600, 0x0605},
	{0x061c, 0x061c},
	{0x06dd, 0x06dd},
	{0x070f, 0x070f},
	{0x0890, 0x0891},
	{0x08e2, 0x08e2},
	{0x180e, 0x180e},
	{0x200b, 0x200f},
	{0x202a, 0x202e},
	{0x2060, 0x2064},
	{0x2066, 0x206f},
	{0xfeff, 0xfeff},
	{0xfff9, 0xfffb},
	{0x110bd, 0x110bd},
	{0x110cd, 0x110cd},
	{0x13430, 0x1343f},
	{0x1bca0, 0x1bca3},
	{0x1d173, 0x1d17a},
	{0xe0001, 0xe0001},
	{0xe0020, 0xe007f},
}

// CanonicalName normalizes Unicode before validation so equality and ordering are
// stable across filesystems that expose different normalization forms.
// Destination naming restrictions belong to materialization; rejecting a readable
// source name here would also prevent lossless archives and compatible-name repair.
func CanonicalName(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", &InvalidNameError{Reason: InvalidNameInvalidUTF8}
	}
	return validateCanonicalName(unicode15.NormalizeNFC(name))
}

func validateCanonicalName(canonical string) (string, error) {
	if canonical == "" || canonical == "." || canonical == ".." {
		return "", &InvalidNameError{Reason: InvalidNameEmptyOrRelative}
	}
	if len(canonical) > MaxNameBytes {
		return "", &InvalidNameError{Reason: InvalidNameTooLong, ByteLength: len(canonical)}
	}
	if strings.ContainsAny(canonical, "/\\") {
		return "", &InvalidNameError{Reason: InvalidNamePathSeparator}
	}
	for _, r := range canonical {
		if isControlOrFormatCharacter(r) {
			return "", &InvalidNameError{Reason: InvalidNameControlOrFormat, Character: r, HasCharacter: true}
		}
	}
	return canonical, nil
}

// SourcePathExtent counts public components and NFC bytes, including separators.
// The zero value represents the synthetic root, which has no name of its own.
type SourcePathExtent struct {
	depth int
	bytes int
}

func (parent SourcePathExtent) Child(name string) (SourcePathExtent, error) {
	canonical, err := CanonicalName(name)
	if err != nil {
		return SourcePathExtent{}, err
	}
	return parent.extend(1, len(canonical))
}

func (parent SourcePathExtent) extend(depth, size int) (SourcePathExtent, error) {
	next := SourcePathExtent{depth: parent.depth + depth, bytes: parent.bytes + size}
	if parent.depth != 0 {
		next.bytes++
	}
	if err := validatePathBytes(next.bytes); err != nil {
		return SourcePathExtent{}, err
	}
	if err := validatePathDepth(next.depth); err != nil {
		return SourcePathExtent{}, err
	}
	return next, nil
}

// MeasureSourcePath validates a selected root and its slash-separated ancestry.
// Normalizing the relative path as a unit avoids per-ancestor allocations.
func MeasureSourcePath(rootName, relative string) (SourcePathExtent, error) {
	root, err := (SourcePathExtent{}).Child(rootName)
	if err != nil || relative == "" {
		return root, err
	}
	canonical, err := CanonicalPath(relative)
	if err != nil {
		return SourcePathExtent{}, err
	}
	return root.extend(1+strings.Count(canonical, "/"), len(canonical))
}

func validatePathBytes(size int) error {
	if size > MaxPathBytes {
		return &InvalidPathError{Reason: InvalidPathTooLong, ByteLength: size}
	}
	return nil
}

func validatePathDepth(depth int) error {
	if depth > MaxPathDepth {
		return &InvalidPathError{Reason: InvalidPathTooDeep, Depth: depth}
	}
	return nil
}

func CanonicalPath(path string) (string, error) {
	if !utf8.ValidString(path) {
		return "", &InvalidPathError{Reason: InvalidPathInvalidUTF8}
	}
	canonical := unicode15.NormalizeNFC(path)
	if canonical == "" {
		return "", &InvalidPathError{Reason: InvalidPathEmpty}
	}
	if !utf8.ValidString(canonical) {
		return "", &InvalidPathError{Reason: InvalidPathInvalidUTF8}
	}
	if err := validatePathBytes(len(canonical)); err != nil {
		return "", err
	}
	if strings.ContainsRune(canonical, '\\') {
		return "", &InvalidPathError{Reason: InvalidPathBackslash}
	}
	if strings.HasPrefix(canonical, "/") {
		return "", &InvalidPathError{Reason: InvalidPathLeadingSlash}
	}
	count := 1 + strings.Count(canonical, "/")
	if count > MaxPathDepth {
		if err := validatePathDepth(namedPathDepth(canonical)); err != nil {
			return "", err
		}
	}
	// Remember the first structural component violation ("", ".", "..", trailing "/")
	// but keep scanning remaining components so harder name violations (control
	// characters or over-long names) are not hidden behind a leading dot or "//".
	var firstComponentErr *InvalidPathError
	index := -1
	for component := range strings.SplitSeq(canonical, "/") {
		index++
		if reason, structural := structuralComponentReason(component, index, count); structural {
			if firstComponentErr == nil {
				firstComponentErr = &InvalidPathError{Reason: reason}
				if reason != InvalidPathTrailingSlash {
					firstComponentErr.ComponentIndex = index
					firstComponentErr.HasComponentIndex = true
				}
			}
			continue
		}
		// Slash has combining class zero and cannot compose with a neighbor,
		// so every component of the normalized path is already NFC.
		if _, err := validateCanonicalName(component); err != nil {
			nameErr, _ := errors.AsType[*InvalidNameError](err)
			return "", &InvalidPathError{
				Reason:            InvalidPathInvalidName,
				ComponentIndex:    index,
				HasComponentIndex: true,
				NameError:         nameErr,
			}
		}
	}
	if firstComponentErr != nil {
		return "", firstComponentErr
	}
	return canonical, nil
}

// namedPathDepth counts only named components so repeated slashes or "."/".."
// components at or near MaxPathDepth report their structural typo rather than
// fabricating excessive depth.
func namedPathDepth(path string) int {
	depth := 0
	for component := range strings.SplitSeq(path, "/") {
		if component != "" && component != "." && component != ".." {
			depth++
		}
	}
	return depth
}

func structuralComponentReason(component string, index, total int) (InvalidPathReason, bool) {
	switch component {
	case "":
		if index == total-1 {
			return InvalidPathTrailingSlash, true
		}
		return InvalidPathEmptyComponent, true
	case ".":
		return InvalidPathCurrentDir, true
	case "..":
		return InvalidPathParentDir, true
	default:
		return 0, false
	}
}

// SiblingNameKey returns the key under which sibling names collide: two names
// cannot coexist in one directory listing when their keys are equal, because
// receivers may compare them case- or form-insensitively. Computing it once per
// name lets callers detect collisions with a map instead of pairwise folds.
func SiblingNameKey(name string) string {
	return siblingCollisionKey(name)
}

func siblingCollisionKey(name string) string {
	return unicode15.FoldPortableName(name)
}

// IsRejectedControlOrFormat reports whether scalar is a control or Unicode 15
// format character rejected by CanonicalName (excluding textual joiners and
// soft hyphen). Presenters reuse this rule so offending invisible characters
// render explicitly instead of disappearing in user-facing paths.
func IsRejectedControlOrFormat(scalar rune) bool {
	return isControlOrFormatCharacter(scalar)
}

func isControlOrFormatCharacter(scalar rune) bool {
	// Joining controls carry ordinary language and emoji semantics; soft hyphen
	// is also textual content, not a path operation. Never strip these scalars.
	const softHyphen, zeroWidthNonJoiner, zeroWidthJoiner = '\u00ad', '\u200c', '\u200d'
	if scalar == softHyphen || scalar == zeroWidthNonJoiner || scalar == zeroWidthJoiner {
		return false
	}
	if scalar <= 0x1f || scalar >= 0x7f && scalar <= 0x9f {
		return true
	}
	low, high := 0, len(formatCharacterRanges)
	for low < high {
		middle := low + (high-low)/2
		candidate := formatCharacterRanges[middle]
		switch {
		case scalar < candidate.first:
			high = middle
		case scalar > candidate.last:
			low = middle + 1
		default:
			return true
		}
	}
	return false
}
