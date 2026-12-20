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
	if pending := saved.PendingFor(address); pending != nil {
		return service.cancelPending(ctx, pending)
	}
	// A damaged document cannot establish which relay the user meant.
	// Never direct them to cancel a different, healthy pairing.
	if interrupted == nothingRunning && len(saved.isolated) != 0 {
		return ErrDamagedSetup
	}
	service.dependencies.Log.Info("relay_cancel_without_pending", "address", address, "interruption", interrupted.String())
	switch interrupted {
	case stoppedRunning:
		// Discovery can stop before the first checkpoint is saved.
		return nil
	case finishedFirst:
		return errFinishedBeforeCancel
	default:
		// A different relay's pairing says nothing about this address.
		return ErrNoPendingSetup
	}
}

type StopReason string

const (
	AbandonPairing      StopReason = "abandon"
	ApplicationShutdown StopReason = "shutdown"
)

// StopOperation runs after the owner joins Run. Only the phase read under
// the write lock can tell whether another process has since acquired a key.
func (service *Service) StopOperation(ctx context.Context, receipt PairingReceipt, reason StopReason) error {
	operationID := receipt.OperationID
	if service.dependencies.Store == nil {
		return errors.New("relay configuration storage is unavailable")
	}
	if reason != AbandonPairing && reason != ApplicationShutdown {
		return errors.New("invalid pairing stop reason")
	}
	var abandoned *PendingSetup
	saved, err := service.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		pending := current.pairings[operationID]
		if pending == nil {
			if _, ok := current.revocations[operationID]; ok {
				return nil
			}
			if current.isolatedOperation(operationID) {
				return ErrDamagedSetup
			}
			return ErrNoPendingSetup
		}
		if pending.receipt() != receipt {
			service.dependencies.Log.Info("relay_setup_cleanup_superseded", "operation_id", operationID,
				"expected_resume_count", receipt.ResumeCount, "current_resume_count", pending.ResumeCount)
			return ErrNoPendingSetup
		}
		if _, installingKey := pending.phase.(installing); reason == ApplicationShutdown && installingKey {
			// The server may already have activated the key, even after the
			// browser deadline. Only an explicit abandonment may revoke it.
			return nil
		}
		var err error
		abandoned, err = current.abandonPairing(pending)
		return err
	})
	if err != nil {
		return err
	}
	service.logIsolated(saved.isolated, operationID)
	if abandoned != nil {
		return service.finishCancellation(ctx, abandoned)
	}
	if work, ok := saved.revocations[operationID]; ok {
		if reason == ApplicationShutdown {
			return nil
		}
		return service.revoke(ctx, work)
	}
	service.dependencies.Log.Info("relay_installation_paused", "operation_id", operationID, "reason", reason)
	return nil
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
	active := current.pairings[pending.OperationID]
	if _, ok := active.phase.(installing); ok {
		current.trackRevocation(active.revocation())
	}
	delete(current.pairings, pending.OperationID)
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
