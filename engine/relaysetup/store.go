package relaysetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"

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
	isolated         []RecordIssue
}

type FileStore struct{ Settings relayconfig.FileStore }

// TakeCommunityNotice consumes a pending community-paused notice staged by
// eligibility reconciliation so standalone CLI setup commands can display it
// without reaching into Settings directly.
func (store FileStore) TakeCommunityNotice(ctx context.Context) (bool, error) {
	return store.Settings.TakeCommunityNotice(ctx)
}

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
		if err := snapshot.loadRecord(tx, name); err != nil {
			return Snapshot{}, err
		}
	}
	return snapshot, nil
}

func recordName(operationID string) string { return "setup/" + operationID + ".json" }

// RecordIssue identifies a file for manual review. Decoder messages and partially
// decoded fields can contain credentials, so only local classifications escape.
type RecordIssue struct {
	Path   string
	Reason string
}

var errConflictingSetups = errors.New("multiple valid relay pairings found in the setup directory. Back up the records and review the devices in their relay consoles before keeping one pairing")

func (snapshot *Snapshot) loadRecord(tx *statefile.Transaction, name string) error {
	// Keep the original bytes in place. A damaged installation or cancellation
	// may be the only remaining evidence of a credential on the relay.
	isolate := func(reason string) {
		snapshot.isolated = append(snapshot.isolated, RecordIssue{
			Path: filepath.Join(statefile.StateDirectory(tx.SettingsPath()), name), Reason: reason,
		})
	}
	data, err := tx.Read(name)
	var disk checkpointDocument
	switch {
	case errors.Is(err, os.ErrNotExist):
		// A lock-free reader may race a completed operation's removal.
		return nil
	case errors.Is(err, statefile.ErrRecordTooLarge), len(data) > maximumCheckpointBytes:
		isolate("record too large")
	case errors.Is(err, statefile.ErrNotRegularFile):
		isolate("not a regular file")
	case err != nil:
		// A transient I/O failure cannot establish that the pairing is invalid.
		return err
	case disk.decode(data) != nil:
		isolate("invalid checkpoint document")
	case disk.Stage == revocationStage:
		var work revocation
		switch {
		case disk.Intent != nil || strictDecode(disk.Data, &work) != nil || !work.valid():
			isolate("invalid revocation")
		case name != recordName(work.OperationID):
			isolate("revocation identity mismatch")
		default:
			snapshot.trackRevocation(work)
		}
	default:
		var pending PendingSetup
		switch {
		case pending.restore(disk) != nil:
			isolate("invalid pairing")
		case name != recordName(pending.OperationID):
			isolate("pairing identity mismatch")
		case snapshot.Pending != nil:
			// Only fully validated records compete for the single pairing slot.
			return errConflictingSetups
		default:
			snapshot.Pending = &pending
		}
	}
	return nil
}

func (snapshot Snapshot) isolatedOperation(id string) bool {
	// A validated exact match owns its original file even if a broken copy
	// with different casing coexists on a case-sensitive filesystem.
	if len(snapshot.isolated) == 0 || (snapshot.Pending != nil && snapshot.Pending.OperationID == id) {
		return false
	}
	if _, ok := snapshot.revocations[id]; ok {
		return false
	}
	for _, issue := range snapshot.isolated {
		// The same path may be writable under a different case on Windows.
		if strings.EqualFold(filepath.Base(issue.Path), id+".json") {
			return true
		}
	}
	return false
}

func (store FileStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	var result Snapshot
	err := store.Settings.Transact(ctx, func(tx *statefile.Transaction, settings relayconfig.Config) error {
		original, err := loadSnapshot(tx, settings)
		if err != nil {
			return err
		}
		current := original
		revision, before := original.SettingsRevision(), original.Pending
		// Compare against the original file even when an external config edit
		// has already invalidated a grant. Re-adding the mount must not revive it.
		current.ConsoleApprovals = original.ConsoleApprovals.Retain(settings)
		current.revocations = maps.Clone(original.revocations)
		if before != nil {
			copy := *before
			current.Pending = &copy
		}
		if err := change(&current); err != nil {
			return err
		}
		if current.Pending != nil && original.isolatedOperation(current.Pending.OperationID) {
			return ErrDamagedSetup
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
		if err := current.ConsoleApprovals.Stage(tx, original.ConsoleApprovals); err != nil {
			return err
		}
		if err := stageCheckpoint(tx, before, current.Pending); err != nil {
			return err
		}
		if err := stageRevocations(tx, original, current.revocations); err != nil {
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
