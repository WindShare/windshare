package account

import (
	"context"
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
	errLockTimeout = errors.New("timed out waiting for the account store")
	errReadState   = errors.New("could not read account state")
	errSaveState   = errors.New("could not save account state")
)

func storeFailure(phase, err error) error {
	if errors.Is(err, errLockTimeout) || isLocalStoreError(err) || errors.Is(err, errReadState) || errors.Is(err, errSaveState) || errors.Is(err, ErrSuperseded) {
		return err
	}
	return fmt.Errorf("%w: %w", phase, err)
}

type replacementCheck string

const (
	checkPrevious   replacementCheck = "previous"
	checkProposed   replacementCheck = "proposed"
	checkDifferent  replacementCheck = "different"
	checkUnreadable replacementCheck = "unreadable"
)

// Atomic writes can fail on a short-lived staging file. Keep the account
// destination for repair guidance and the original OS error for inspection.
type accountWriteError struct {
	target      string
	cause       error
	publication statefile.Publication
	check       replacementCheck
	selected    selectionKey
}

func (err *accountWriteError) applied() bool {
	return err.publication == statefile.DurabilityUncertain || err.check == checkProposed
}

// A visible record may be used now even when a crash could lose it.
func writeApplied(err error) bool {
	write, ok := errors.AsType[*accountWriteError](err)
	return ok && write.applied()
}

func (err *accountWriteError) Error() string        { return errSaveState.Error() }
func (err *accountWriteError) Unwrap() error        { return err.cause }
func (err *accountWriteError) Is(target error) bool { return target == errSaveState }

type StorageKind string

const (
	StorageLockTimeout         StorageKind = "lock_timeout"
	StorageTimeout             StorageKind = "io_timeout"
	StorageIssuerMismatch      StorageKind = "issuer_mismatch"
	StorageSignature           StorageKind = "signature_rejected"
	StorageWrongType           StorageKind = "not_regular_file"
	StorageInvalid             StorageKind = "invalid_contents"
	StorageReadDenied          StorageKind = "read_denied"
	StorageWriteDenied         StorageKind = "write_denied"
	StorageFull                StorageKind = "disk_full"
	StorageReadFailed          StorageKind = "read_failed"
	StorageWriteFailed         StorageKind = "write_failed"
	StorageDurabilityUncertain StorageKind = "durability_uncertain"
	StorageCommitUnknown       StorageKind = "commit_unknown"
)

type StorageFailure struct {
	Kind StorageKind `json:"kind"`
	Path string      `json:"-"`
}

func (storage StorageFailure) commitResult() string {
	switch storage.Kind {
	case StorageDurabilityUncertain, StorageCommitUnknown:
		return string(storage.Kind)
	default:
		return "failed"
	}
}

// Only human-facing local clients should receive a filesystem path.
// Network and authority errors can also contain nested filesystem errors.
func describeStorageFailure(err error) StorageFailure {
	if errors.Is(err, errLockTimeout) {
		return StorageFailure{Kind: StorageLockTimeout}
	}
	if !isLocalStoreError(err) && !errors.Is(err, errSaveState) && !errors.Is(err, errReadState) {
		return StorageFailure{}
	}
	failure := StorageFailure{Kind: storageKind(err)}
	if write, ok := errors.AsType[*accountWriteError](err); ok {
		failure.Path = write.target
		switch {
		case write.applied():
			failure.Kind = StorageDurabilityUncertain
		case write.check == checkUnreadable:
			failure.Kind = StorageCommitUnknown
		}
	} else if path, ok := errors.AsType[*fs.PathError](err); ok {
		failure.Path = path.Path
	} else if link, ok := errors.AsType[*os.LinkError](err); ok {
		failure.Path = link.New
	}
	return failure
}

func storageKind(err error) StorageKind {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return StorageTimeout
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
