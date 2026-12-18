package output

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

// Task scratch is flat. Only live journal evidence can authorize removing a
// closed writer. No directory, suffix or deterministic name grants ownership.
type scratchCleanup struct {
	dir    *containerfs.Dir
	meta   taskMeta
	stages map[string]stageEvidence
	sink   diagnostics.Sink
}

func planScratchCleanup(dir *containerfs.Dir, state journalState, sink diagnostics.Sink) scratchCleanup {
	plan := scratchCleanup{dir: dir, meta: state.meta, sink: sink}
	if len(state.partials)+len(state.publishing) == 0 {
		return plan
	}
	plan.stages = make(map[string]stageEvidence, len(state.partials)+len(state.publishing))
	for path, p := range state.partials {
		if _, guarded := state.guards[path]; !guarded {
			plan.stages[p.PartName] = p.evidence()
		}
	}
	for path, p := range state.publishing {
		if _, guarded := state.guards[path]; !guarded {
			plan.stages[p.PartName] = p.evidence()
		}
	}
	return plan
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
	for _, name := range names {
		if name == journalFileName {
			continue
		}
		var removed bool
		if name == taskLockFileName {
			removed, err = removeMatchingFile(dir, name, id.Bytes())
		} else if proof, ok := plan.stages[name]; ok && proof.identity.Valid() {
			removed, err = removeScratchFile(dir, name, proof.canDiscard)
			decision := "removed"
			if !removed {
				decision = "retained"
			}
			class, _ := ClassifyNativeError(err)
			emitTrace(plan.sink, traceEvent{component: "file", operation: "cleanup_stage", decision: decision,
				fileID: proof.fileID, operationID: id, intentDigest: header.Intent.Digest(), failed: err != nil, nativeClass: class})
		}
		if err != nil {
			return retained, errors.Join(err, journal.Close())
		}
		retained = retained || !removed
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
		f, err := openReadOnlyChild(dir, name)
		if err != nil {
			continue
		}
		match, err := matchesToken(f, id.Bytes())
		_ = f.Close()
		if match && err == nil {
			return true
		}
	}
	return false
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
