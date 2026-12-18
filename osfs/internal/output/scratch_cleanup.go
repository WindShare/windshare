package output

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

var errUnclaimedStage = errors.New("osfs: staged file has no verified owner")

// Only a pure ownership refusal is advisory after delivery. A simultaneous
// I/O or close error must still fail cleanup, even if the stage was unclaimed.
func cleanupAttention(err error) AttentionReason {
	//nolint:errorlint // Check the entire error tree, not only the first matching cause.
	switch cause := err.(type) {
	case interface{ Unwrap() []error }:
		reason := AttentionCleanup
		for _, child := range cause.Unwrap() {
			reason = cleanupAttention(child)
			if reason != AttentionUnclaimed {
				break
			}
		}
		return reason
	case interface{ Unwrap() error }:
		return cleanupAttention(cause.Unwrap())
	default:
		if errors.Is(err, errUnclaimedStage) {
			return AttentionUnclaimed
		}
		return AttentionCleanup
	}
}

type scratchCleanup struct {
	dir    *containerfs.Dir
	meta   taskMeta
	stages map[string]cleanupClaim
	sink   diagnostics.Sink
}

func planScratchCleanup(dir *containerfs.Dir, state journalState, sink diagnostics.Sink) scratchCleanup {
	return scratchCleanup{dir: dir, meta: state.meta, stages: state.cleanupClaims(), sink: sink}
}

func (plan scratchCleanup) retire(ctrl *containerfs.Dir, name string, beforeJournal func() error) error {
	dir, err := containerfs.OpenChildDir(ctrl, name)
	if errors.Is(err, fs.ErrNotExist) {
		if beforeJournal != nil {
			return beforeJournal()
		}
		return nil
	}
	if err != nil {
		return err
	}
	id, ok := isValidOpDirName(name)
	if !ok || !dir.SameDirectory(plan.dir) {
		return errors.Join(ErrOperationChanged, dir.Close())
	}
	retained, err := plan.removeOwned(dir, id, beforeJournal)
	if err = errors.Join(err, dir.Close()); err != nil {
		return err
	}
	if retained {
		// Removing the task header releases automatic selection. Retaining
		// unknown entries is intentional and must not fail a completed transfer.
		emitTrace(plan.sink, traceEvent{component: "session", operation: "cleanup_scratch", decision: "retained_unknown", operationID: id})
		return nil
	}
	return containerfs.RemoveEmptyChildDir(ctrl, name)
}

func (plan scratchCleanup) removeOwned(dir *containerfs.Dir, id receivecontract.OperationID, beforeJournal func() error) (bool, error) {
	names, err := containerfs.ReadDirNames(dir)
	if err != nil || len(names) == 0 {
		return false, err
	}
	if plan.meta.Intent.IsZero() {
		// Journal-less cleanup was admitted under dirLock. Recheck the only
		// permissible nonempty case on the reopened directory before unlinking.
		if len(names) != 1 || names[0] != taskLockFileName {
			return false, ErrOperationChanged
		}
		removed, err := removeMatchingFile(dir, taskLockFileName, id.Bytes())
		if err == nil && !removed {
			return false, ErrOperationChanged
		}
		return false, err
	}
	journal, err := openReadOnlyChild(dir, journalFileName)
	if err != nil {
		return false, err
	}
	header, err := decodeJournalHeader(journal)
	if err != nil || header.Intent.OperationID() != id || header.Intent.Digest() != plan.meta.Intent.Digest() {
		return false, errors.Join(ErrOperationChanged, err, journal.Close())
	}

	// Keep the header and reservation until every verified stage was removed.
	// A sharing violation must remain retryable with the same operation ID.
	retained := false
	var unresolved error
	for _, name := range names {
		if name == journalFileName {
			continue
		}
		removed, err := plan.removeEntry(dir, id, name)
		if err != nil {
			if cleanupAttention(err) != AttentionUnclaimed {
				return retained, errors.Join(err, journal.Close())
			}
			unresolved = err
		}
		retained = retained || !removed
	}
	if unresolved != nil {
		return true, errors.Join(unresolved, journal.Close())
	}
	if retained && !hasRetirementReceipt(dir, id, names) {
		if err := markPreserved(dir, id); err != nil {
			return false, errors.Join(err, journal.Close())
		}
	}
	if beforeJournal != nil {
		if err := beforeJournal(); err != nil {
			return retained, errors.Join(err, journal.Close())
		}
	}
	return retained, errors.Join(containerfs.UnlinkVerifiedFile(dir, journalFileName, journal), journal.Close())
}

func (plan scratchCleanup) removeEntry(dir *containerfs.Dir, id receivecontract.OperationID, name string) (bool, error) {
	if name == taskLockFileName {
		return removeMatchingFile(dir, name, id.Bytes())
	}
	if proof, ok := plan.stages[name]; ok && managedStageName(name, proof.fileID) {
		removed, err := removeScratchFile(dir, name, proof.canDiscard)
		decision := "removed"
		if !removed {
			decision = "retained"
		}
		class, _ := ClassifyNativeError(err)
		emitTrace(plan.sink, traceEvent{component: "file", operation: "cleanup_stage", decision: decision,
			fileID: proof.fileID, operationID: id, intentDigest: plan.meta.Intent.Digest(), failed: err != nil, nativeClass: class})
		return removed, err
	}
	// A crash can leave a writer without its first journal record. The
	// spelling warrants inspection, never deletion, even after a successful retry.
	if _, possible := parseStageName(name); !possible {
		return false, nil
	}
	kind, _, err := containerfs.LstatChild(dir, name)
	if err != nil || kind != containerfs.EntryRegularFile {
		return kind == containerfs.EntryAbsent, err
	}
	emitTrace(plan.sink, traceEvent{component: "file", operation: "cleanup_stage", decision: "unclaimed", operationID: id, failed: true})
	return false, &os.PathError{Op: "verify staged file", Path: filepath.Join(dir.Path(), name), Err: errUnclaimedStage}
}

// A different persistent ID proves the entry belongs to someone else.
// Inconclusive evidence for nonempty data leaves the task visible for manual resolution.
func (c cleanupClaim) canDiscard(file *os.File) (bool, error) {
	verdict, err := c.verify(file, containerfs.NativePublicationIdentity)
	if err != nil || verdict == stageIdentityConflict || verdict == stageEmptyUnidentified {
		return false, err
	}
	if verdict == stageTruncated && c.guard == nil {
		return true, nil
	}
	if !c.guard.accepts(verdict) {
		return false, &os.PathError{Op: "verify staged file", Path: file.Name(), Err: errUnclaimedStage}
	}
	return true, nil
}

func removeScratchFile(dir *containerfs.Dir, name string, verify func(*os.File) (bool, error)) (bool, error) {
	kind, _, err := containerfs.LstatChild(dir, name)
	if err != nil || kind != containerfs.EntryRegularFile {
		return kind == containerfs.EntryAbsent, err
	}
	f, err := openReadOnlyChild(dir, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owned, err := verify(f)
	if err == nil && owned {
		err = containerfs.UnlinkVerifiedFile(dir, name, f)
	}
	if errors.Is(err, errStageDisplaced) {
		return false, f.Close()
	}
	return owned && err == nil, errors.Join(err, f.Close())
}

// A receipt distinguishes preserved entries from a corrupt task with a
// missing journal. Only create it on the exceptional path. A previous receipt
// is inert while the journal still exists, including after a failed unlink.
const receiptPrefix = "retired-"

func markPreserved(dir *containerfs.Dir, id receivecontract.OperationID) error {
	name := receiptPrefix + rand.Text()
	f, err := containerfs.OpenChildFile(dir, name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, privateFileMode)
	if err != nil {
		return err
	}
	_, err = f.Write(id.Bytes())
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		err = errors.Join(err, containerfs.UnlinkVerifiedFile(dir, name, f))
	}
	return errors.Join(err, f.Close())
}

func retiredScratch(dir *containerfs.Dir, id receivecontract.OperationID) bool {
	kind, _, err := containerfs.LstatChild(dir, journalFileName)
	if err != nil || kind != containerfs.EntryAbsent {
		return false
	}
	names, err := containerfs.ReadDirNames(dir)
	return err == nil && hasRetirementReceipt(dir, id, names)
}

func hasRetirementReceipt(dir *containerfs.Dir, id receivecontract.OperationID, names []string) bool {
	for _, name := range names {
		if !strings.HasPrefix(name, receiptPrefix) {
			continue
		}
		if tokenMatchesAt(dir, name, id.Bytes()) {
			return true
		}
	}
	return false
}

func tokenMatchesAt(dir *containerfs.Dir, name string, want []byte) bool {
	f, err := openReadOnlyChild(dir, name)
	if err != nil {
		return false
	}
	match, err := matchesToken(f, want)
	return errors.Join(err, f.Close()) == nil && match
}

func matchesToken(f *os.File, want []byte) (bool, error) {
	raw, err := io.ReadAll(io.LimitReader(f, int64(len(want)+1)))
	return bytes.Equal(raw, want), err
}

func removeMatchingFile(dir *containerfs.Dir, name string, want []byte) (bool, error) {
	return removeScratchFile(dir, name, func(f *os.File) (bool, error) { return matchesToken(f, want) })
}

func removeOrphanAuthorityRef(dir *containerfs.Dir) {
	f, err := openReadOnlyChild(dir, authorityIDFile)
	if err != nil {
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, receivecontract.AuthorityRefBytes+1))
	if err != nil {
		return
	}
	if _, err := receivecontract.AuthorityRefFromBytes(raw); err == nil {
		_ = containerfs.UnlinkVerifiedFile(dir, authorityIDFile, f)
	}
}
