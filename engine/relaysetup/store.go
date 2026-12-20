package relaysetup

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/engine/internal/statefile"
	"github.com/windshare/windshare/engine/relayconfig"
)

// Snapshot is a setup transaction's view, never a configuration document.
type Snapshot struct {
	relayconfig.Config
	ConsoleApprovals relayconfig.ConsoleApprovals
	importID         string
	pairings         map[string]*PendingSetup
	revocations      map[string]revocation
	isolated         []RecordIssue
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

// PendingFor matches the relay mount, including equivalent HTTPS and WSS
// spellings. Only its operation ID may mutate or retire the returned pairing.
func (snapshot Snapshot) PendingFor(address string) *PendingSetup {
	for _, pending := range snapshot.pairings {
		if sameRelay(pending.RelayURL, address) {
			return pending
		}
	}
	return nil
}

func (snapshot Snapshot) relayRevision(address string) pairingRevision {
	return pairingRevision{importID: snapshot.importID, profile: snapshot.RelayRevision(address)}
}

func (snapshot *Snapshot) trackPairing(pending *PendingSetup) {
	if snapshot.pairings == nil {
		snapshot.pairings = make(map[string]*PendingSetup)
	}
	snapshot.pairings[pending.OperationID] = pending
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
	importID, err := tx.Read(statefile.SettingsImport)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, err
	}
	snapshot := Snapshot{Config: settings, ConsoleApprovals: approvals, importID: string(importID)}
	for _, name := range names {
		if err := snapshot.loadRecord(tx, name); err != nil {
			return Snapshot{}, err
		}
	}
	// Index validated mounts once, rather than repeatedly normalizing every
	// pair of addresses on each installation poll.
	if len(snapshot.pairings) > 1 {
		mounts := make(map[string]struct{}, len(snapshot.pairings))
		for _, pending := range snapshot.pairings {
			endpoint, err := networkendpoint.NormalizeRelay(pending.RelayURL)
			if err != nil {
				return Snapshot{}, err
			}
			if _, exists := mounts[endpoint.DialURL]; exists {
				return Snapshot{}, errConflictingSetups
			}
			mounts[endpoint.DialURL] = struct{}{}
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

var errConflictingSetups = errors.New("multiple pairings for the same relay. Back up the records and review the devices in that relay console before keeping one pairing")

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
		default:
			snapshot.trackPairing(&pending)
		}
	}
	return nil
}

func (snapshot Snapshot) isolatedOperation(id string) bool {
	// A validated exact match owns its original file even if a broken copy
	// with different casing coexists on a case-sensitive filesystem.
	if len(snapshot.isolated) == 0 || snapshot.pairings[id] != nil {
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
		revision := original.SettingsRevision()
		// Compare against the original file even when an external config edit
		// has already invalidated a grant. Re-adding the mount must not revive it.
		current.ConsoleApprovals = original.ConsoleApprovals.Retain(settings)
		current.revocations = maps.Clone(original.revocations)
		// Pairings are immutable. A phase transition replaces just its entry.
		current.pairings = maps.Clone(original.pairings)
		if err := change(&current); err != nil {
			return err
		}
		// Consume transaction-scoped observations so the returned Snapshot
		// remains a pure view of persisted state.
		observed := current.observedPublicRelays
		current.observedPublicRelays = nil
		if err := stageSettings(tx, revision, current.Config); err != nil {
			return err
		}
		if revision != current.SettingsRevision() || len(observed) != 0 {
			if _, err := relayconfig.ReconcileEligibility(tx, current.Config, observed); err != nil {
				return err
			}
		}
		current.ConsoleApprovals = current.ConsoleApprovals.Retain(current.Config)
		if err := current.ConsoleApprovals.Stage(tx, original.ConsoleApprovals); err != nil {
			return err
		}
		if err := stagePairings(tx, original, current); err != nil {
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

func stagePairings(tx *statefile.Transaction, original, current Snapshot) error {
	for id := range original.pairings {
		if current.pairings[id] == nil {
			if err := tx.Delete(recordName(id)); err != nil {
				return err
			}
		}
	}
	for id, pending := range current.pairings {
		if original.pairings[id] == pending {
			continue
		}
		if original.isolatedOperation(id) {
			return ErrDamagedSetup
		}
		if _, revoking := current.revocations[id]; revoking || id != pending.OperationID {
			return ErrSetupSuperseded
		}
		data, err := json.Marshal(pending)
		if err != nil {
			return err
		}
		if err := tx.Put(recordName(id), data); err != nil {
			return err
		}
	}
	return nil
}
