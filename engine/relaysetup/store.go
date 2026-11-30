package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

// Snapshot is a setup transaction's view, never a configuration document.
type Snapshot struct {
	relayconfig.Config
	Pending *PendingSetup
}

type FileStore struct{ Settings relayconfig.FileStore }

func (store FileStore) Load() (Snapshot, error) {
	var result Snapshot
	err := store.Settings.Read(context.Background(), func(tx *statefile.Transaction, settings relayconfig.Config) error {
		current, err := loadSnapshot(tx, settings)
		if err != nil {
			return err
		}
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
	if len(names) > 1 {
		return Snapshot{}, ErrPendingSetup
	}
	snapshot := Snapshot{Config: settings}
	if len(names) == 1 {
		data, err := tx.Read(names[0])
		if errors.Is(err, os.ErrNotExist) {
			// Under lock-free reads, a concurrent single-file checkpoint removal
			// can delete the setup record between ReadDir and Open.
			return snapshot, nil
		}
		if err != nil {
			return Snapshot{}, err
		}
		var pending PendingSetup
		if err := json.Unmarshal(data, &pending); err != nil {
			return Snapshot{}, err
		}
		if names[0] != recordName(&pending) {
			return Snapshot{}, errors.New("setup record identity mismatch")
		}
		snapshot.Pending = &pending
	}
	return snapshot, nil
}

func recordName(pending *PendingSetup) string { return "setup/" + pending.OperationID + ".json" }

func (store FileStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	var result Snapshot
	err := store.Settings.Transact(ctx, func(tx *statefile.Transaction, settings relayconfig.Config) error {
		current, err := loadSnapshot(tx, settings)
		if err != nil {
			return err
		}
		revision, before := current.SettingsRevision(), current.Pending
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
		if err := stageCheckpoint(tx, before, current.Pending); err != nil {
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
		return tx.Delete(recordName(before))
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
		if err := tx.Put(recordName(next), data); err != nil {
			return err
		}
	}
	if before != nil && next.OperationID != before.OperationID {
		return tx.Delete(recordName(before))
	}
	return nil
}
