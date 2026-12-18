package output

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

var errResultDirectoryUnverified = errors.New("osfs: cannot verify reserved directory identity")

type nativeObjectID = containerfs.NativeObjectID

func formatNativeObjectID(key string) nativeObjectID {
	return containerfs.FormatNativeObjectID(key)
}

// The reservation already carries a random ID and a digest binding the task,
// name and authority. Only filesystems with volatile numbers need to put that
// evidence inside the result root itself.
type resultRootIdentity struct {
	Method   rootIdentityMethod `json:"method"`
	NativeID nativeObjectID     `json:"native_id,omitempty"`
}

type rootIdentityMethod string

const (
	rootByNativeID    rootIdentityMethod = "native-id"
	rootByMarker      rootIdentityMethod = "reservation-marker"
	rootByReservation rootIdentityMethod = "reservation-only"
)

func resultIdentityFor(dir *containerfs.Dir) (resultRootIdentity, error) {
	id, err := containerfs.DirPersistentIdentity(dir)
	if err != nil {
		return resultRootIdentity{}, err
	}
	switch id.Kind {
	case containerfs.DirIdentityNativeID:
		return resultRootIdentity{Method: rootByNativeID, NativeID: id.NativeID}, nil
	case containerfs.DirIdentityVolatile:
		return resultRootIdentity{Method: rootByMarker}, nil
	default:
		return resultRootIdentity{Method: rootByReservation}, nil
	}
}

func (id resultRootIdentity) verify(dir *containerfs.Dir, res receivecontract.DestinationReservation) error {
	switch id.Method {
	case rootByNativeID:
		current, err := resultIdentityFor(dir)
		if err != nil || current.Method != rootByNativeID {
			return errors.Join(errResultDirectoryUnverified, err)
		}
		if current.NativeID != id.NativeID {
			return ErrUnsafeNamespace
		}
	case rootByMarker:
		f, err := openResultMarker(dir, res)
		if err != nil {
			return err
		}
		return f.Close()
	case rootByReservation:
		// The no-follow directory open is the strongest evidence available.
	default:
		return errResultDirectoryUnverified
	}
	return nil
}

func resultMarkerName(res receivecontract.DestinationReservation) string {
	return ControlDirName + "." + hex.EncodeToString(res.ID().Bytes()) + ".root"
}

func publishResultMarker(opDir, resultDir *containerfs.Dir, res receivecontract.DestinationReservation) error {
	// Stage privately so a short write or a crash cannot leave a partial
	// credential in the user's tree. Publication never replaces another entry.
	name := resultMarkerName(res)
	stage := containerfs.NewStagedFile(opDir, name, nil)
	if err := stage.EnsureWriter(privateFileMode); err != nil {
		return err
	}
	err := stage.WriteAt(res.Digest().Bytes(), 0)
	if err == nil {
		err = stage.File().Sync()
	}
	if err == nil {
		err = stage.Publish(resultDir, name)
	}
	if err != nil {
		// Rollback has no journal entry for an unpublished marker.
		return errors.Join(err, stage.AbortCreation())
	}
	return stage.Close()
}

func openReadOnlyChild(dir *containerfs.Dir, name string) (*os.File, error) {
	return containerfs.OpenChildFile(dir, name, os.O_RDONLY, 0)
}

func openResultMarker(dir *containerfs.Dir, res receivecontract.DestinationReservation) (*os.File, error) {
	f, err := openReadOnlyChild(dir, resultMarkerName(res))
	if err != nil {
		return nil, err
	}
	digest := res.Digest()
	data, err := io.ReadAll(io.LimitReader(f, int64(len(digest)+1)))
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if !bytes.Equal(data, digest[:]) {
		return nil, errors.Join(ErrUnsafeNamespace, f.Close())
	}
	return f, nil
}

// A marker may have been moved or replaced by the user. Only the exact
// reservation can authorize cleanup outside the operation's private directory.
// removed reports that the verified reservation marker existed in dir and was
// unlinked by this call, proving dir belongs to res.
func removeResultMarker(
	dir *containerfs.Dir,
	res receivecontract.DestinationReservation,
	restoreTime func(*containerfs.Dir, time.Time) error,
) (removed bool, mtimeDenied bool, err error) {
	f, err := openResultMarker(dir, res)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	// The root may already have its final source timestamp.
	modTime, err := dir.ModTime()
	if err != nil {
		return false, false, errors.Join(err, f.Close())
	}
	unlinkErr := containerfs.UnlinkVerifiedFile(dir, resultMarkerName(res), f)
	closeErr := f.Close()
	if unlinkErr != nil {
		if errors.Is(unlinkErr, errStageDisplaced) || errors.Is(unlinkErr, fs.ErrNotExist) {
			return false, false, closeErr
		}
		return false, false, errors.Join(unlinkErr, closeErr)
	}

	// FAT can allow unlink but deny explicit timestamps. Once the marker is
	// gone, retrying cleanup cannot recover the previous directory time.
	restoreErr := restoreTime(dir, modTime)
	if errors.Is(restoreErr, fs.ErrPermission) {
		return true, true, closeErr
	}
	return true, false, errors.Join(restoreErr, closeErr)
}

type markerRootState uint8

const (
	markerRootIdentityMismatch markerRootState = iota
	markerRootVerified
	markerRootAbsent
	markerRootUnavailable
)

// verifiedMarkerRoot carries a result-root handle whose reservation marker was
// verified and removed at root/<physicalName>, allowing rootByMarker
// destinations (such as FAT/exFAT/ReFS) to prune safely after scratch
// retirement and dirLock release without ever following a renamed replacement.
type verifiedMarkerRoot struct {
	state markerRootState
	dir   *containerfs.Dir
	err   error
}

func (m *verifiedMarkerRoot) close() {
	if m != nil && m.dir != nil {
		_ = m.dir.Close()
		m.dir = nil
	}
}

// prepareMarkerForRetirement removes a rootByMarker reservation file right
// before state.log is unlinked. When keepForPrune is true, it verifies the
// marker directly on root/<physicalName> and keeps that directory handle open
// for post-retirement pruning; if the reserved directory was moved away,
// replaced, or cannot be opened by name while fallbackDir is open, fallbackDir
// still cleans the marker without authorizing pruning or blocking scratch
// retirement.
func prepareMarkerForRetirement(
	root *containerfs.Dir,
	fallbackDir *containerfs.Dir,
	res receivecontract.DestinationReservation,
	restoreTime func(*containerfs.Dir, time.Time) error,
	keepForPrune bool,
) (verifiedMarkerRoot, bool, error) {
	if !keepForPrune {
		if fallbackDir != nil {
			_, mtimeDenied, err := removeResultMarker(fallbackDir, res, restoreTime)
			return verifiedMarkerRoot{}, mtimeDenied, err
		}
		dir, err := containerfs.OpenChildDir(root, res.PhysicalName())
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
			return verifiedMarkerRoot{}, false, nil
		}
		if err != nil {
			return verifiedMarkerRoot{}, false, err
		}
		_, mtimeDenied, err := removeResultMarker(dir, res, restoreTime)
		return verifiedMarkerRoot{}, mtimeDenied, errors.Join(err, dir.Close())
	}

	dir, err := containerfs.OpenChildDir(root, res.PhysicalName())
	if err != nil {
		return prepareMarkerOpenError(fallbackDir, res, restoreTime, err)
	}
	removed, mtimeDenied, err := removeResultMarker(dir, res, restoreTime)
	if err != nil {
		return verifiedMarkerRoot{}, mtimeDenied, errors.Join(err, dir.Close())
	}
	if removed {
		return verifiedMarkerRoot{state: markerRootVerified, dir: dir}, mtimeDenied, nil
	}
	closeErr := dir.Close()
	if fallbackDir != nil {
		_, fbDenied, fbErr := removeResultMarker(fallbackDir, res, restoreTime)
		return verifiedMarkerRoot{}, mtimeDenied || fbDenied, errors.Join(closeErr, fbErr)
	}
	return verifiedMarkerRoot{}, mtimeDenied, closeErr
}

func prepareMarkerOpenError(
	fallbackDir *containerfs.Dir,
	res receivecontract.DestinationReservation,
	restoreTime func(*containerfs.Dir, time.Time) error,
	openErr error,
) (verifiedMarkerRoot, bool, error) {
	state := markerRootUnavailable
	reportErr := openErr
	switch {
	case errors.Is(openErr, fs.ErrNotExist):
		state = markerRootAbsent
		reportErr = nil
	case errors.Is(openErr, ErrUnsafeNamespace):
		reportErr = nil
	}
	if fallbackDir != nil {
		// Best-effort pruning must not block active scratch retirement when the
		// already-open result directory handle can still remove its own marker.
		_, mtimeDenied, fbErr := removeResultMarker(fallbackDir, res, restoreTime)
		return verifiedMarkerRoot{state: state, err: reportErr}, mtimeDenied, fbErr
	}
	return verifiedMarkerRoot{state: state, err: reportErr}, false, reportErr
}

func (op *Operation) markerRemover(
	root *containerfs.Dir,
	meta taskMeta,
	keepForPrune bool,
	marker *verifiedMarkerRoot,
	restoreTime func(*containerfs.Dir, time.Time) error,
) func() error {
	if !op.ownsRes || meta.ResultRoot.Method != rootByMarker {
		return nil
	}
	res, _ := op.intent.MaterializationPlan().DestinationReservation()
	return func() error {
		verified, mtimeDenied, err := prepareMarkerForRetirement(
			root, op.resultDir, res, restoreTime, keepForPrune && root != nil && marker != nil,
		)
		if marker != nil {
			*marker = verified
		} else {
			verified.close()
		}
		if mtimeDenied {
			emitTrace(op.authority.diagnostics, traceEvent{
				component:    "session",
				operation:    "remove_result_marker",
				decision:     "mtime_restore_denied",
				nativeClass:  NativeErrorAccessDenied,
				bindingID:    op.authority.bindingID,
				operationID:  op.intent.OperationID(),
				intentDigest: op.intent.Digest(),
			})
		}
		return err
	}
}
