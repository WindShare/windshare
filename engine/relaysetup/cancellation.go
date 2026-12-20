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
		return service.revoke(ctx, saved, work)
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
			return ErrSetupSuperseded
		}
		// A temporary profile conflict or expired browser code doesn't
		// tell us whether the server already activated the claimed key.
		if _, claimed := pending.phase.(installing); claimed && reason == ApplicationShutdown && pending.validity(*current) != invalidatedByImport {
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
		if reason == ApplicationShutdown && abandoned.validity(saved) == invalidatedByImport {
			// Leave the receipt for an explicit retry. Shutdown must not wait for the console.
			service.logInvalidation(saved, abandoned)
			return nil
		}
		return service.finishCancellation(ctx, saved, abandoned)
	}
	if work, ok := saved.revocations[operationID]; ok {
		if reason == ApplicationShutdown {
			return nil
		}
		return service.revoke(ctx, saved, work)
	}
	service.dependencies.Log.Info("relay_installation_paused", "operation_id", operationID, "reason", reason)
	return nil
}

// Uninstalled approvals cannot activate once their local checkpoint is gone.
// Give the console a brief chance to remove the prompt before it expires.
const approvalDismissalTimeout = 3 * time.Second

func (pending *PendingSetup) revocation() revocation {
	return revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.enrollment().ID,
		KeyDigest: credentialDigest(pending.credential().AccessKey)}
}

// A claim can complete in another process after Load. Only the locked phase
// tells us whether the server may already have activated a credential.
func (current *Snapshot) abandonPairing(pending *PendingSetup) (*PendingSetup, error) {
	if err := ownsPending(*current, pending); err != nil {
		return nil, err
	}
	active := current.pairings[pending.OperationID]
	if active.receipt() != pending.receipt() {
		return nil, ErrSetupSuperseded
	}
	if _, ok := active.phase.(installing); ok {
		if work := active.revocation(); !work.inUse(*current) {
			current.trackRevocation(work)
		}
	}
	delete(current.pairings, pending.OperationID)
	return active, nil
}

func (current *Snapshot) retireInvalidated(pending *PendingSetup) error {
	if err := ownsPending(*current, pending); err != nil {
		return err
	}
	active := current.pairings[pending.OperationID]
	if active.RelayRevision != pending.RelayRevision || active.validity(*current) != invalidatedByImport {
		return ErrSetupSuperseded
	}
	_, err := current.abandonPairing(pending)
	return err
}

func (run *workflow) retireInvalidated(ctx context.Context, pending *PendingSetup, request Request) error {
	if err := request.checkSavedConsole(pending.claimAuthority); err != nil {
		return err
	}
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		return current.retireInvalidated(pending)
	})
	if err != nil {
		return err
	}
	run.logInvalidation(saved, pending)
	if request.Replacement.target.OperationID != "" {
		// An old switch confirmation cannot authorize writing into a new import.
		return errSettingsChangedBeforePending
	}
	if work, ok := saved.revocations[pending.OperationID]; ok {
		if err := run.revoke(ctx, saved, work); err != nil {
			return err
		}
	}
	return ErrSetupSuperseded
}

func (run *workflow) cancelPending(ctx context.Context, pending *PendingSetup) error {
	var abandoned *PendingSetup
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		var err error
		abandoned, err = current.abandonPairing(pending)
		return err
	})
	if err != nil {
		return err
	}
	return run.finishCancellation(ctx, saved, abandoned)
}

func (run *workflow) logInvalidation(saved Snapshot, pending *PendingSetup) {
	_, queued := saved.revocations[pending.OperationID]
	run.dependencies.Log.Info("relay_pairing_invalidated", "operation_id", pending.OperationID,
		"phase", pending.phase.stage(), "reason", "settings_import", "revocation_pending", queued)
}

func (run *workflow) finishCancellation(ctx context.Context, saved Snapshot, abandoned *PendingSetup) error {
	phase := abandoned.phase
	run.dependencies.Log.Info("relay_setup_abandoned", "operation_id", abandoned.OperationID,
		"enrollment_id", abandoned.enrollment().ID, "phase", phase.stage(), "relay_url", abandoned.RelayURL)
	switch value := phase.(type) {
	case installing:
		if receipt, ok := saved.revocations[abandoned.OperationID]; ok {
			return run.revoke(ctx, saved, receipt)
		}
	case awaiting:
		if run.dependencies.Now().UnixMilli() < value.Enrollment.ExpiresAt {
			notify, cancel := context.WithTimeout(ctx, approvalDismissalTimeout)
			defer cancel()
			_ = run.notifyCancellation(notify, abandoned.revocation())
		}
	}
	run.emit(nil, Progress{Stage: "cancelled", OperationID: abandoned.OperationID, EnrollmentID: abandoned.enrollment().ID})
	return nil
}
