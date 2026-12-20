package relaysetup

import "context"

func ownsPending(current Snapshot, pending *PendingSetup) error {
	if current.Pending != nil && current.Pending.OperationID == pending.OperationID {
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
	if current.Pending.phase.stage() != pending.phase.stage() {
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

func (run *workflow) checkpoint(ctx context.Context, pending *PendingSetup, change func(*PendingSetup) setupPhase) (Snapshot, error) {
	return run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if err := ownsPhase(*current, pending); err != nil {
			return err
		}
		current.Pending = current.Pending.withPhase(change(current.Pending))
		return nil
	})
}

func (run *workflow) releaseUncreated(ctx context.Context, pending *PendingSetup) (bool, error) {
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if err := ownsPending(*current, pending); err != nil {
			return err
		}
		// Delivery failure or a pre-creation refusal only rules out this attempt.
		// A concurrent retry may have started or advanced the same operation.
		if current.Pending.isInitialRequest() {
			current.Pending = nil
		}
		return nil
	})
	return err == nil && saved.Pending == nil, err
}

func (run *workflow) clearPending(ctx context.Context, pending *PendingSetup) (Snapshot, error) {
	return run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if err := ownsPhase(*current, pending); err != nil {
			return err
		}
		current.Pending = nil
		return nil
	})
}
