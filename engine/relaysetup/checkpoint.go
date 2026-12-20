package relaysetup

import (
	"context"
	"errors"
	"strings"
)

// Imports replace the allowed set even when the target profile is identical.
// A profile edit alone can be reversed without invalidating the grant.
type pairingRevision struct {
	importID string
	profile  string
}

func (revision pairingRevision) MarshalText() ([]byte, error) {
	return []byte(revision.importID + "." + revision.profile), nil
}

func (revision *pairingRevision) UnmarshalText(data []byte) error {
	id, profile, ok := strings.Cut(string(data), ".")
	if !ok || profile == "" || strings.Contains(profile, ".") {
		return errors.New("invalid relay pairing revision")
	}
	*revision = pairingRevision{importID: id, profile: profile}
	return nil
}

type pairingValidity uint8

const (
	pairingCurrent pairingValidity = iota
	profileConflict
	invalidatedByImport
)

func (pending *PendingSetup) validity(saved Snapshot) pairingValidity {
	if pending.RelayRevision.importID != saved.importID {
		return invalidatedByImport
	}
	if pending.RelayRevision.profile != saved.RelayRevision(pending.RelayURL) {
		return profileConflict
	}
	return pairingCurrent
}

func ownsPending(current Snapshot, pending *PendingSetup) error {
	if active := current.pairings[pending.OperationID]; active != nil && sameRelay(active.RelayURL, pending.RelayURL) {
		return nil
	}
	// Cancellation frees the pairing slot before the relay confirms revocation.
	// Another pairing may already own that slot when this operation resumes.
	if work, ok := current.revocations[pending.OperationID]; ok {
		return work.failure(ErrSetupSuperseded)
	}
	if current.isolatedOperation(pending.OperationID) {
		return ErrDamagedSetup
	}
	return ErrSetupSuperseded
}

func ownsPhase(current Snapshot, pending *PendingSetup) error {
	if err := ownsPending(current, pending); err != nil {
		return err
	}
	if current.pairings[pending.OperationID].phase.stage() != pending.phase.stage() {
		return ErrSetupSuperseded
	}
	return nil
}

func (run *workflow) currentPending(pending *PendingSetup) (Snapshot, error) {
	current, err := run.dependencies.Store.Load()
	if err != nil {
		return Snapshot{}, err
	}
	if err := ownsPhase(current, pending); err != nil {
		return Snapshot{}, err
	}
	return current, nil
}

func (run *workflow) checkpoint(ctx context.Context, pending *PendingSetup, change func(*PendingSetup) setupPhase) (*PendingSetup, error) {
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if err := ownsPhase(*current, pending); err != nil {
			return err
		}
		active := current.pairings[pending.OperationID]
		current.trackPairing(active.withPhase(change(active)))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return saved.pairings[pending.OperationID], nil
}

func (run *workflow) releaseUncreated(ctx context.Context, pending *PendingSetup) (bool, error) {
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if err := ownsPending(*current, pending); err != nil {
			return err
		}
		// Delivery failure or a pre-creation refusal only rules out this attempt.
		// A concurrent retry may have started or advanced the same operation.
		if current.pairings[pending.OperationID].isInitialRequest() {
			delete(current.pairings, pending.OperationID)
		}
		return nil
	})
	return err == nil && saved.pairings[pending.OperationID] == nil, err
}

func (run *workflow) clearPending(ctx context.Context, pending *PendingSetup) (Snapshot, error) {
	return run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if err := ownsPhase(*current, pending); err != nil {
			return err
		}
		delete(current.pairings, pending.OperationID)
		return nil
	})
}
