package relaysetup

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

func (service *Service) Cancel(ctx context.Context, address string) error {
	// A malformed target would look like a different relay during matching.
	if err := relayconfig.ValidateRelayURL(address); err != nil {
		return err
	}
	finish, interrupted, err := service.beginCancellation(ctx, address)
	if err != nil {
		return err
	}
	defer finish()
	if service.dependencies.Store == nil {
		return errors.New("relay configuration storage is unavailable")
	}
	saved, err := service.dependencies.Store.Load()
	if err != nil {
		return err
	}
	service.logIsolated(saved.isolated, "")
	if work, ok := saved.revocationFor(address); ok {
		return service.revoke(ctx, work)
	}
	if saved.Pending != nil && sameRelay(saved.Pending.RelayURL, address) {
		return service.cancelPending(ctx, saved.Pending)
	}
	// A damaged document cannot establish which relay the user meant.
	// Never direct them to cancel a different, healthy pairing.
	if interrupted == nothingRunning && len(saved.isolated) != 0 {
		return ErrDamagedSetup
	}
	if saved.Pending == nil {
		service.dependencies.Log.Info("relay_cancel_without_pending", "address", address, "interruption", interrupted.String())
		switch interrupted {
		case stoppedRunning:
			// The setup stopped before saving a pending record (for example
			// during discovery), so stopping it is the whole cancellation.
			return nil
		case finishedFirst:
			return errFinishedBeforeCancel
		default:
			// Reporting success here would hide a mistyped URL or an already
			// finished setup behind "cancelled".
			return ErrNoPendingSetup
		}
	}
	return ErrPendingSetup
}

// CancelOperation is for owners that have joined their Run. A delayed cleanup
// must never interrupt a replacement pairing, even at the same relay URL.
func (service *Service) CancelOperation(ctx context.Context, operationID string) error {
	if service.dependencies.Store == nil {
		return errors.New("relay configuration storage is unavailable")
	}
	saved, err := service.dependencies.Store.Load()
	if err != nil {
		return err
	}
	service.logIsolated(saved.isolated, operationID)
	if work, ok := saved.revocations[operationID]; ok {
		return service.revoke(ctx, work)
	}
	if saved.Pending == nil || saved.Pending.OperationID != operationID {
		if saved.isolatedOperation(operationID) {
			return ErrDamagedSetup
		}
		return ErrNoPendingSetup
	}
	return service.cancelPending(ctx, saved.Pending)
}

// Uninstalled approvals cannot activate once their local checkpoint is gone.
// Give the console a brief chance to remove the prompt before it expires.
const approvalDismissalTimeout = 3 * time.Second

func (pending *PendingSetup) revocation() revocation {
	return revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.enrollment().ID}
}

// A claim can complete in another process after Load. Only the locked phase
// tells us whether the server may already have activated a credential.
func (current *Snapshot) abandonPairing(pending *PendingSetup) (*PendingSetup, error) {
	if err := ownsPending(*current, pending); err != nil {
		return nil, err
	}
	active := current.Pending
	if _, ok := active.phase.(installing); ok {
		current.trackRevocation(active.revocation())
	}
	current.Pending = nil
	return active, nil
}

func (run *workflow) cancelPending(ctx context.Context, pending *PendingSetup) error {
	var abandoned *PendingSetup
	_, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		var err error
		abandoned, err = current.abandonPairing(pending)
		return err
	})
	if err != nil {
		return err
	}
	return run.finishCancellation(ctx, abandoned)
}

func (run *workflow) finishCancellation(ctx context.Context, abandoned *PendingSetup) error {
	work, phase := abandoned.revocation(), abandoned.phase
	run.dependencies.Log.Info("relay_setup_abandoned", "operation_id", work.OperationID,
		"enrollment_id", work.EnrollmentID, "phase", phase.stage(), "relay_url", work.RelayURL)
	switch value := phase.(type) {
	case installing:
		return run.revoke(ctx, work)
	case awaiting:
		if run.dependencies.Now().UnixMilli() < value.Enrollment.ExpiresAt {
			notify, cancel := context.WithTimeout(ctx, approvalDismissalTimeout)
			defer cancel()
			_ = run.notifyCancellation(notify, work)
		}
	}
	run.emit(nil, Progress{Stage: "cancelled", OperationID: work.OperationID, EnrollmentID: work.EnrollmentID})
	return nil
}
