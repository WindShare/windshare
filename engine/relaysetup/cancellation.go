package relaysetup

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

const cleanupTimeout = 3 * time.Second

// An uninstalled approval cannot activate by itself. Dismiss the browser
// prompt if reachable, otherwise let the relay expire it.
func (run *Service) dismiss(pending *browserPairing) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	_ = run.notifyCancellation(ctx, revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.Enrollment.ID})
}

// Retire the installable key before contacting the relay. A late acknowledgement
// can no longer publish it, even if cancellation loses its response.
func (current *Snapshot) retire(pending *installationRecord) {
	delete(current.installations, pending.OperationID)
	work := revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.EnrollmentID, KeyDigest: credentialDigest(pending.Credential.AccessKey)}
	if !work.inUse(*current) {
		current.trackRevocation(work)
	}
}

func (run *Service) abandon(ctx context.Context, pending *installationRecord) error {
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		active := current.installations[pending.OperationID]
		if active == nil || active.claimAuthority != pending.claimAuthority {
			return ErrSetupSuperseded
		}
		current.retire(active)
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrSetupSuperseded) {
			return err
		}
		return errors.Join(ErrCancellationUnconfirmed, err)
	}
	if work, ok := saved.revocations[pending.OperationID]; ok {
		return run.revoke(ctx, saved, work)
	}
	return nil
}

// Only revisit receipts for the requested relay. A missing console must not
// prevent another credential from being saved or become a UI workflow.
func (run *Service) retryRevocations(ctx context.Context, saved Snapshot, request Request) {
	cleanup, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	for _, work := range saved.revocations {
		if !sameRelay(request.URL, work.RelayURL) || request.checkSavedConsole(work.claimAuthority) != nil {
			continue
		}
		if err := run.revoke(cleanup, saved, work); err != nil {
			run.dependencies.Log.Warn("relay_cleanup_deferred", "operation_id", work.OperationID, "reason", err)
			return
		}
	}
}

// Cancel is the CLI escape hatch for a previously interrupted installation.
// Active browser requests belong to their caller and stop with its context.
func (service *Service) Cancel(ctx context.Context, address string) error {
	if err := relayconfig.ValidateRelayURL(address); err != nil {
		return err
	}
	if service.dependencies.Store == nil {
		return errors.New("relay configuration storage is unavailable")
	}
	saved, err := service.dependencies.Store.Load()
	if err != nil {
		return err
	}
	if pending := saved.installationFor(address); pending != nil {
		return service.abandon(ctx, pending)
	}
	if work, ok := saved.revocationFor(address); ok {
		return service.revoke(ctx, saved, work)
	}
	return ErrNoPendingSetup
}
