// Package containerfs owns OS-level handle-anchored container primitives:
// verified directory handles, deferred destination preflight/materialization,
// verified staged-file publication, persistent file/directory identities,
// destination and file locks, handle-level timestamps, and native OS error
// classification.
package containerfs

import (
	"errors"
	"io/fs"

	"github.com/windshare/windshare/osfs/internal/pathfailure"
)

var (
	ErrUnsafeNamespace       = errors.New("osfs: output namespace is unsafe")
	ErrDestinationChanged    = errors.New("osfs: destination changed during preparation")
	ErrNamespaceCollision    = errors.New("osfs: output namespace entry already exists")
	ErrNameRejected          = errors.New("osfs: destination rejects the output name")
	ErrNamespaceLockBusy     = errors.New("osfs: output namespace lock is already held")
	ErrUnsupportedOutput     = errors.New("osfs: recoverable native output is unsupported by the destination")
	ErrNotDirectory          = errors.New("osfs: destination is not a directory")
	ErrStageDisplaced        = errors.New("osfs: staged name no longer identifies the downloaded file")
	ErrStageSizeMismatch     = errors.New("osfs: staged file size does not match expected length")
	ErrPublicationUnverified = errors.New("osfs: cannot confirm published file identity")
)

type NativeErrorClass uint8

const (
	NativeErrorAccessDenied NativeErrorClass = iota + 1
	NativeErrorSharingViolation
	NativeErrorNotFound
	NativeErrorInvalidHandle
	NativeErrorUnsupported
	NativeErrorIO
	NativeErrorNoSpace
	NativeErrorUnknown
)

func (class NativeErrorClass) Valid() bool {
	return class >= NativeErrorAccessDenied && class <= NativeErrorUnknown
}

func (class NativeErrorClass) String() string {
	switch class {
	case NativeErrorAccessDenied:
		return "access_denied"
	case NativeErrorSharingViolation:
		return "sharing_violation"
	case NativeErrorNotFound:
		return "not_found"
	case NativeErrorInvalidHandle:
		return "invalid_handle"
	case NativeErrorUnsupported:
		return "unsupported"
	case NativeErrorIO:
		return "io"
	case NativeErrorNoSpace:
		return "no_space"
	case NativeErrorUnknown:
		return "unknown"
	default:
		return ""
	}
}

// ClassifyNativeError maps an underlying OS error into a closed diagnostic class
// so higher layers can present bounded guidance without leaking host paths.
func ClassifyNativeError(err error) (NativeErrorClass, bool) {
	if err == nil {
		return 0, false
	}
	if class, ok := classifyPlatformError(err); ok {
		return class, true
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return NativeErrorAccessDenied, true
	case errors.Is(err, fs.ErrNotExist):
		return NativeErrorNotFound, true
	case errors.Is(err, ErrUnsupportedOutput):
		return NativeErrorUnsupported, true
	default:
		return 0, false
	}
}

// IsNotDirectoryError reports whether err is a native OS not-a-directory error
// (distinct from generic missing-path errors on Windows where syscall.ENOTDIR
// aliases ERROR_PATH_NOT_FOUND).
func IsNotDirectoryError(err error) bool {
	return isPlatformNotDirectoryError(err)
}

// IsReadOnlyFilesystemError reports whether err indicates a read-only mount or
// write-protected volume.
func IsReadOnlyFilesystemError(err error) bool {
	return isPlatformReadOnlyFilesystemError(err)
}

// IsInvalidPathError reports whether err indicates an invalid destination path
// or component name (for example overlong segments or Windows reserved/invalid
// characters). It never matches missing-path errors such as ENOENT or
// ERROR_PATH_NOT_FOUND.
func IsInvalidPathError(err error) bool {
	return errors.Is(err, ErrNameRejected) ||
		pathfailure.IsTooLong(err) ||
		isPlatformInvalidPathError(err)
}
