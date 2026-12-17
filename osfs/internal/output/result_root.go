package output

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/windshare/windshare/core/catalog"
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
	f, err := containerfs.OpenChildFile(opDir, name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, privateFileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(res.Digest().Bytes()); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	stage := containerfs.NewStagedFile(opDir, name, f)
	return stage.Publish(resultDir, name)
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
func removeResultMarker(
	dir *containerfs.Dir,
	res receivecontract.DestinationReservation,
	restoreTime func(*containerfs.Dir, time.Time) error,
) (mtimeDenied bool, err error) {
	f, err := openResultMarker(dir, res)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The root may already have its final source timestamp.
	modTime, err := dir.ModTime()
	if err != nil {
		return false, errors.Join(err, f.Close())
	}
	unlinkErr := containerfs.UnlinkVerifiedFile(dir, resultMarkerName(res), f)
	closeErr := f.Close()
	if unlinkErr != nil {
		if errors.Is(unlinkErr, errStageDisplaced) || errors.Is(unlinkErr, fs.ErrNotExist) {
			return false, closeErr
		}
		return false, errors.Join(unlinkErr, closeErr)
	}

	// FAT can allow unlink but deny explicit timestamps. Once the marker is
	// gone, retrying cleanup cannot recover the previous directory time.
	restoreErr := restoreTime(dir, modTime)
	if errors.Is(restoreErr, fs.ErrPermission) {
		return true, closeErr
	}
	return false, errors.Join(restoreErr, closeErr)
}

// pruneEmptyResultRoot removes a discarded operation's reserved result root
// when the whole tree holds only empty directories. Discarding an operation
// that kept no files then leaves the destination as it was, and the next
// receive of the same item claims the requested name instead of a
// collision-adjusted one. Cleanup is best effort and never deletes a file: any
// file, link or special entry, or an identity mismatch, keeps the whole tree,
// and a failed removal leaves the remaining empty directories. Volatile marker
// roots are skipped because retirement already removed their marker. The
// returned decision is empty when the operation has no result root.
func pruneEmptyResultRoot(root *containerfs.Dir, meta taskMeta) (string, error) {
	res, ok := meta.Intent.MaterializationPlan().DestinationReservation()
	if root == nil || !ok || res.IsZero() || res.EntryKind() != receivecontract.ContainerEntryResultRoot {
		return "", nil
	}
	if meta.ResultRoot.Method != rootByNativeID && meta.ResultRoot.Method != rootByReservation {
		return "skipped_volatile_identity", nil
	}
	dir, err := containerfs.OpenChildDir(root, res.PhysicalName())
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return "kept_unavailable", nil
	} else if err != nil {
		return "kept_unavailable", err
	}
	decision := ""
	switch {
	case meta.ResultRoot.verify(dir, res) != nil:
		decision = "kept_identity_mismatch"
	case !walkEmptyDirectories(dir, 0, false):
		decision = "kept_entries"
	case !walkEmptyDirectories(dir, 0, true):
		decision = "kept_partial"
	}
	if closeErr := dir.Close(); decision != "" || closeErr != nil {
		return cmp.Or(decision, "kept_partial"), closeErr
	}
	if err := containerfs.RemoveChild(root, res.PhysicalName(), true); err != nil {
		return "kept_partial", err
	}
	return "removed", nil
}

func (op *Operation) traceResultRootPrune(decision string, err error) {
	if decision == "" {
		return
	}
	ev := traceEvent{
		component: "session", operation: "prune_result_root", decision: decision,
		bindingID: op.authority.bindingID, operationID: op.intent.OperationID(), intentDigest: op.intent.Digest(),
	}
	if err != nil {
		ev.failed, ev.failureStage = true, FailureClose
		ev.nativeClass, _ = ClassifyNativeError(err)
	}
	emitTrace(op.authority.diagnostics, ev)
}

// walkEmptyDirectories reports whether dir contains only directories, each of
// which recursively does too. With remove set, it also removes every such
// subdirectory deepest-first; the platform removal refuses non-empty entries,
// so a file created concurrently stops cleanup instead of being deleted.
func walkEmptyDirectories(dir *containerfs.Dir, depth int, remove bool) bool {
	if depth > catalog.MaxPathDepth {
		return false
	}
	names, err := containerfs.ReadDirNames(dir)
	if err != nil {
		return false
	}
	for _, name := range names {
		kind, _, err := containerfs.LstatChild(dir, name)
		if err != nil || kind != containerfs.EntryDirectory {
			return false
		}
		child, err := containerfs.OpenChildDir(dir, name)
		if err != nil {
			return false
		}
		empty := walkEmptyDirectories(child, depth+1, remove)
		if child.Close() != nil || !empty {
			return false
		}
		if remove && containerfs.RemoveChild(dir, name, true) != nil {
			return false
		}
	}
	return true
}
