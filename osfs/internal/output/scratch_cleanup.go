package output

import (
	"errors"
	"io/fs"
	"os"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/osfs/internal/containerfs"
)

// Task scratch is flat. Only live journal evidence can authorize removing a
// closed writer. No directory, suffix or deterministic name grants ownership.
type scratchCleanup struct {
	stages map[string]stageEvidence
	sink   diagnostics.Sink
}

func planScratchCleanup(state journalState, sink diagnostics.Sink) scratchCleanup {
	plan := scratchCleanup{sink: sink}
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
	if !ok {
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
	return containerfs.RemoveChild(ctrl, name, true)
}

func (plan scratchCleanup) removeOwned(dir *containerfs.Dir, id receivecontract.OperationID, beforeJournal func() error) (bool, error) {
	names, err := containerfs.ReadDirNames(dir)
	if err != nil || len(names) == 0 {
		return false, err
	}
	journal, err := openReadOnlyChild(dir, journalFileName)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnsafeNamespace) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	header, err := decodeJournalHeader(journal)
	if err != nil {
		if errors.Is(err, errJournalCorrupt) {
			return true, journal.Close()
		}
		return false, errors.Join(err, journal.Close())
	}
	if header.Intent.OperationID() != id {
		return false, errors.Join(ErrOperationChanged, journal.Close())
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
			removed, err = removeScratchFile(dir, name, func(f *os.File) (bool, error) {
				info, err := f.Stat()
				return err == nil && info.Mode().IsRegular() && info.Size() == 0, err
			})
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
