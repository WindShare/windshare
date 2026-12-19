package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

// Snapshot is a setup transaction's view, never a configuration document.
type Snapshot struct {
	relayconfig.Config
	ConsoleApprovals relayconfig.ConsoleApprovals
	Pending          *PendingSetup
	revocations      map[string]revocation
}

type FileStore struct{ Settings relayconfig.FileStore }

func (store FileStore) Load() (Snapshot, error) {
	var result Snapshot
	err := store.Settings.Read(context.Background(), func(tx *statefile.Transaction, settings relayconfig.Config) error {
		current, err := loadSnapshot(tx, settings)
		if err != nil {
			return err
		}
		current.ConsoleApprovals = current.ConsoleApprovals.Retain(settings)
		result = current
		return nil
	})
	return result, err
}

func loadSnapshot(tx *statefile.Transaction, settings relayconfig.Config) (Snapshot, error) {
	names, err := tx.Operations()
	if err != nil {
		return Snapshot{}, err
	}
	approvals, err := relayconfig.ReadConsoleApprovals(tx)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{Config: settings, ConsoleApprovals: approvals}
	for _, name := range names {
		data, err := tx.Read(name)
		if errors.Is(err, os.ErrNotExist) {
			// A lock-free reader may race a completed operation's removal.
			continue
		}
		if err != nil {
			return Snapshot{}, err
		}
		if err := snapshot.restoreRecord(name, data); err != nil {
			return Snapshot{}, err
		}
	}
	return snapshot, nil
}

func recordName(operationID string) string { return "setup/" + operationID + ".json" }

func (snapshot *Snapshot) restoreRecord(name string, data []byte) error {
	var disk checkpointDocument
	if err := disk.decode(data); err != nil {
		return err
	}
	mismatch := errors.New("setup record identity mismatch")
	if disk.Stage == revocationStage {
		var work revocation
		if err := strictDecode(disk.Data, &work); err != nil {
			return err
		}
		if disk.Intent != nil || !work.valid() {
			return errors.New("invalid credential revocation record")
		}
		if name != recordName(work.OperationID) {
			return mismatch
		}
		snapshot.trackRevocation(work)
		return nil
	}
	if snapshot.Pending != nil {
		return ErrPendingSetup
	}
	var pending PendingSetup
	if err := pending.restore(disk); err != nil {
		return err
	}
	if name != recordName(pending.OperationID) {
		return mismatch
	}
	snapshot.Pending = &pending
	return nil
}

func (store FileStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	var result Snapshot
	err := store.Settings.Transact(ctx, func(tx *statefile.Transaction, settings relayconfig.Config) error {
		current, err := loadSnapshot(tx, settings)
		if err != nil {
			return err
		}
		revision, before := current.SettingsRevision(), current.Pending
		// Compare against the original file even when an external config edit
		// has already invalidated a grant. Re-adding the mount must not revive it.
		approvals := current.ConsoleApprovals
		current.ConsoleApprovals = approvals.Retain(settings)
		revocations := maps.Clone(current.revocations)
		if before != nil {
			copy := *before
			current.Pending = &copy
		}
		if err := change(&current); err != nil {
			return err
		}
		if err := stageSettings(tx, revision, current.Config); err != nil {
			return err
		}
		if revision != current.SettingsRevision() {
			var observed map[string]serviceauthority.PublicRelay
			if before != nil && current.Pending == nil && before.credential().Role == relayprofile.Owner {
				observed = map[string]serviceauthority.PublicRelay{before.Node.NodeKey: before.PublicRelay}
			}
			if _, err := relayconfig.ReconcileEligibility(tx, current.Config, observed); err != nil {
				return err
			}
		}
		current.ConsoleApprovals = current.ConsoleApprovals.Retain(current.Config)
		if err := current.ConsoleApprovals.Stage(tx, approvals); err != nil {
			return err
		}
		if err := stageCheckpoint(tx, before, current.Pending); err != nil {
			return err
		}
		if err := stageRevocations(tx, revocations, current.revocations); err != nil {
			return err
		}
		result = current
		return nil
	})
	return result, err
}

func stageSettings(tx *statefile.Transaction, revision string, next relayconfig.Config) error {
	if revision == next.SettingsRevision() {
		return nil
	}
	data, err := relayconfig.Encode(next)
	if err != nil {
		return err
	}
	return tx.Put(statefile.Settings, data)
}

func stageCheckpoint(tx *statefile.Transaction, before, next *PendingSetup) error {
	if next == nil {
		if before == nil {
			return nil
		}
		return tx.Delete(recordName(before.OperationID))
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	previous, err := json.Marshal(before)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, previous) {
		if err := tx.Put(recordName(next.OperationID), data); err != nil {
			return err
		}
	}
	if before != nil && next.OperationID != before.OperationID {
		return tx.Delete(recordName(before.OperationID))
	}
	return nil
}
