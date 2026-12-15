package account

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"syscall"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
)

// These markers describe the failing I/O phase without turning transient
// errors into persistent state corruption for the refresh scheduler.
var (
	errReadState = errors.New("could not read account state")
	errSaveState = errors.New("could not save account state")
)

func storeFailure(phase, err error) error {
	if isLocalStoreError(err) || errors.Is(err, errReadState) || errors.Is(err, errSaveState) || errors.Is(err, ErrSuperseded) {
		return err
	}
	return fmt.Errorf("%w: %w", phase, err)
}

type StorageKind string

const (
	StorageIssuerMismatch StorageKind = "issuer_mismatch"
	StorageSignature      StorageKind = "signature_rejected"
	StorageWrongType      StorageKind = "not_regular_file"
	StorageInvalid        StorageKind = "invalid_contents"
	StorageReadDenied     StorageKind = "read_denied"
	StorageWriteDenied    StorageKind = "write_denied"
	StorageFull           StorageKind = "disk_full"
	StorageReadFailed     StorageKind = "read_failed"
	StorageWriteFailed    StorageKind = "write_failed"
)

type StorageFailure struct {
	Kind StorageKind
	Path string
}

// DescribeStorageFailure exposes only a local path supplied by the store.
// Network and authority errors can also contain nested filesystem errors.
func DescribeStorageFailure(err error) (StorageFailure, bool) {
	if !isLocalStoreError(err) && !errors.Is(err, errSaveState) && !errors.Is(err, errReadState) {
		return StorageFailure{}, false
	}
	failure := StorageFailure{Kind: storageKind(err)}
	if path, ok := errors.AsType[*fs.PathError](err); ok {
		failure.Path = path.Path
	} else if link, ok := errors.AsType[*os.LinkError](err); ok {
		failure.Path = link.New
	}
	return failure, true
}

func storageKind(err error) StorageKind {
	switch {
	case errors.Is(err, errIssuerMismatch):
		return StorageIssuerMismatch
	case errors.Is(err, serviceauthority.ErrSignature):
		return StorageSignature
	case errors.Is(err, statefile.ErrNotRegularFile), errors.Is(err, statefile.ErrParentNotDirectory):
		return StorageWrongType
	case errors.Is(err, errWriteDenied):
		return StorageWriteDenied
	case errors.Is(err, fs.ErrPermission):
		if errors.Is(err, errSaveState) {
			return StorageWriteDenied
		}
		return StorageReadDenied
	case errors.Is(err, ErrInvalidState):
		return StorageInvalid
	case diskFull(err):
		return StorageFull
	case errors.Is(err, errSaveState):
		return StorageWriteFailed
	default:
		return StorageReadFailed
	}
}

func diskFull(err error) bool {
	const (
		winDiskFull       syscall.Errno = 112
		winHandleDiskFull syscall.Errno = 39
	)
	return errors.Is(err, syscall.ENOSPC) || runtime.GOOS == "windows" &&
		(errors.Is(err, winDiskFull) || errors.Is(err, winHandleDiskFull))
}
