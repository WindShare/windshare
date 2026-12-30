package relaysetup

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"

	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/relaymount"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
)

// Snapshot is a setup transaction's view, never a configuration document.
type Snapshot struct {
	relayconfig.Config
	ConsoleApprovals relayconfig.ConsoleApprovals
	importID         string
	invalidRecords   []string
	installations    map[string]*installationRecord
	revocations      map[string]revocation
	// observedPublicRelays carries transaction-scoped observations from an
	// installation commit to eligibility reconciliation and is never persisted.
	observedPublicRelays map[string]serviceauthority.PublicRelay
}

func (snapshot *Snapshot) observePublicRelay(nodeKey string, state serviceauthority.PublicRelay) {
	if nodeKey == "" || state == serviceauthority.RelayUnknown {
		return
	}
	if snapshot.observedPublicRelays == nil {
		snapshot.observedPublicRelays = make(map[string]serviceauthority.PublicRelay, 1)
	}
	snapshot.observedPublicRelays[nodeKey] = state
}

// HasPendingInstallation reports whether activation may need confirmation.
func (snapshot Snapshot) HasPendingInstallation(address string) bool {
	return snapshot.installationFor(address) != nil
}

// A pasted address can still name a new, explicitly stored installation.
// An unresolved receipt with that exact spelling takes priority for discard.
func (snapshot Snapshot) installationFor(address string) *installationRecord {
	if len(snapshot.installations) == 0 {
		return nil
	}
	if target := relaymount.Explicit(address); target != address {
		if unresolved := snapshot.recordedInstallation(address); unresolved != nil {
			return unresolved
		}
		address = target
	}
	return snapshot.recordedInstallation(address)
}

func (snapshot Snapshot) recordedInstallation(address string) *installationRecord {
	key := receiptKey(address)
	for _, pending := range snapshot.installations {
		if receiptKey(pending.RelayURL) == key {
			return pending
		}
	}
	return nil
}

func (snapshot Snapshot) relayRevision(address string) PairingRevision {
	return PairingRevision{ImportID: snapshot.importID, Profile: snapshot.RelayRevision(address)}
}

func (snapshot *Snapshot) trackInstallation(pending *installationRecord) {
	if snapshot.installations == nil {
		snapshot.installations = make(map[string]*installationRecord)
	}
	snapshot.installations[pending.OperationID] = pending
}

type FileStore struct{ Settings relayconfig.FileStore }

// TakeCommunityNotice consumes a pending community-paused notice staged by
// eligibility reconciliation so standalone CLI setup commands can display it
// without reaching into Settings directly.
func (store FileStore) TakeCommunityNotice(ctx context.Context) (bool, error) {
	return store.Settings.TakeCommunityNotice(ctx)
}

func (store FileStore) WithRevocation(ctx context.Context, digest string, action func() error) error {
	return store.Settings.WithRevocation(ctx, digest, action)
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

func readImportID(tx *statefile.Transaction) (string, error) {
	data, err := tx.Read(statefile.SettingsImport)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

// Browser polling must stay independent of the number of interrupted
// installations and revocations in the settings directory.
func (store FileStore) PairingRevision(ctx context.Context, address string) (PairingRevision, error) {
	var revision PairingRevision
	err := store.Settings.Read(ctx, func(tx *statefile.Transaction, settings relayconfig.Config) error {
		id, err := readImportID(tx)
		if err != nil {
			return err
		}
		revision = Snapshot{Config: settings, importID: id}.relayRevision(address)
		return nil
	})
	return revision, err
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
	importID, err := readImportID(tx)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot := Snapshot{Config: settings, ConsoleApprovals: approvals, importID: importID}
	for _, name := range names {
		if err := snapshot.loadRecord(tx, name); err != nil {
			return Snapshot{}, err
		}
	}
	return snapshot, nil
}

func recordName(operationID string) string { return "setup/" + operationID + ".json" }

// A malformed receipt must never authorize a network request or block a
// different installation. Leave the bytes untouched for local review.
func (snapshot *Snapshot) loadRecord(tx *statefile.Transaction, name string) error {
	data, err := tx.Read(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil && !errors.Is(err, statefile.ErrRecordTooLarge) && !errors.Is(err, statefile.ErrNotRegularFile) {
		return err
	}
	var disk checkpointDocument
	if err == nil && len(data) <= maximumCheckpointBytes && strictDecode(data, &disk) == nil {
		switch {
		case disk.Installation != nil && disk.Revocation == nil:
			pending := disk.Installation
			if name == recordName(pending.OperationID) && pending.validate() == nil {
				return snapshot.restoreInstallation(pending)
			}
		case disk.Revocation != nil && disk.Installation == nil:
			work := disk.Revocation
			if name == recordName(work.OperationID) && work.valid() {
				snapshot.trackRevocation(*work)
				return nil
			}
		}
	}
	snapshot.invalidRecords = append(snapshot.invalidRecords, name)
	slog.Warn("relay_installation_record_invalid", "record", name)
	return nil
}

func (snapshot *Snapshot) restoreInstallation(pending *installationRecord) error {
	if snapshot.recordedInstallation(pending.RelayURL) != nil {
		return errors.New("multiple interrupted installations for the same relay")
	}
	if pending.unverifiedMount() {
		slog.Debug("relay_installation_recovery_limited", "operation_id", pending.OperationID,
			"generation", pending.Generation, "reason", UnverifiedMount)
	} else {
		pending.RelayRevision.Profile = snapshot.RestoreRelayRevision(pending.RelayURL, pending.RelayRevision.Profile)
	}
	snapshot.trackInstallation(pending)
	return nil
}

func (store FileStore) Update(ctx context.Context, change func(*Snapshot) error) (Snapshot, error) {
	var result Snapshot
	err := store.Settings.Transact(ctx, func(tx *statefile.Transaction, settings relayconfig.Config) error {
		original, err := loadSnapshot(tx, settings)
		if err != nil {
			return err
		}
		current := original
		revision := original.SettingsRevision()
		// Compare against the original file even when an external config edit
		// has already invalidated a grant. Re-adding the mount must not revive it.
		current.ConsoleApprovals = original.ConsoleApprovals.Retain(settings)
		current.revocations = maps.Clone(original.revocations)
		// Installation records are immutable until committed or abandoned.
		current.installations = maps.Clone(original.installations)
		if err := change(&current); err != nil {
			return err
		}
		// Consume transaction-scoped observations so the returned Snapshot
		// remains a pure view of persisted state.
		observed := current.observedPublicRelays
		current.observedPublicRelays = nil
		changed := revision != current.SettingsRevision()
		if changed {
			if err := relayconfig.StageSettings(tx, current.Config); err != nil {
				return err
			}
		}
		if changed || len(observed) != 0 {
			if _, err := relayconfig.ReconcileEligibility(tx, current.Config, observed); err != nil {
				return err
			}
		}
		current.ConsoleApprovals = current.ConsoleApprovals.Retain(current.Config)
		if err := current.ConsoleApprovals.Stage(tx, original.ConsoleApprovals); err != nil {
			return err
		}
		if err := stageInstallations(tx, original, current); err != nil {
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

func stageInstallations(tx *statefile.Transaction, original, current Snapshot) error {
	for id := range original.installations {
		if current.installations[id] == nil {
			if err := tx.Delete(recordName(id)); err != nil {
				return err
			}
		}
	}
	for id, pending := range current.installations {
		if original.installations[id] == pending {
			continue
		}
		if _, revoking := current.revocations[id]; revoking || id != pending.OperationID {
			return ErrSetupSuperseded
		}
		if err := pending.validate(); err != nil {
			return err
		}
		data, err := encodeRecord(checkpointDocument{Installation: pending})
		if err != nil {
			return err
		}
		if err := tx.Put(recordName(id), data); err != nil {
			return err
		}
	}
	return nil
}
