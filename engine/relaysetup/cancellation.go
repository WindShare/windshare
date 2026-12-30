package relaysetup

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/engine/internal/relaymount"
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
func (current *Snapshot) retire(pending *installationRecord) error {
	if pending == nil || !pending.owns(current.installations[pending.OperationID]) {
		return ErrSetupSuperseded
	}
	delete(current.installations, pending.OperationID)
	work := revocation{claimAuthority: pending.claimAuthority, EnrollmentID: pending.EnrollmentID, KeyDigest: relayconfig.CredentialDigest(pending.Credential.AccessKey)}
	if !work.inUse(*current) {
		current.trackRevocation(work)
	}
	return nil
}

func (run *Service) abandon(ctx context.Context, pending *installationRecord, cleanup *pairingCleanup) error {
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		return current.retire(pending)
	})
	if err != nil {
		if errors.Is(err, ErrSetupSuperseded) {
			return err
		}
		return errors.Join(ErrCancellationUnconfirmed, err)
	}
	run.dependencies.Log.Info("relay_installation_abandoned", "operation_id", pending.OperationID, "generation", pending.Generation)
	work, ok := saved.revocations[pending.OperationID]
	if !ok {
		return nil
	}
	revoke := run.reserveRevocation(work, run.notifyCancellation)
	if cleanup == nil || cleanup.start == nil {
		return revoke(ctx)
	}
	// The receipt is durable and cannot be installed. Only the remote
	// acknowledgement may outlive this pairing, never the local decision.
	// An explicit discard only owns this receipt, not older failed ones.
	previous := cleanup.status
	cleanup.status = RevocationRunning
	cleanup.start(func(lifetime context.Context) RevocationStatus {
		attempt, cancel := context.WithTimeout(lifetime, cleanupTimeout)
		defer cancel()
		if err := revoke(attempt); err != nil {
			run.dependencies.Log.Warn("relay_cleanup_deferred", "operation_id", work.OperationID, "reason", err)
			return RevocationDeferred
		}
		if previous == RevocationDeferred {
			return RevocationDeferred
		}
		return RevocationClear
	})
	return nil
}

// Only revisit receipts for the requested relay. A missing console must not
// prevent another credential from being saved or become a UI workflow.
func (run *Service) retryRevocations(ctx context.Context, saved Snapshot, request Request) error {
	cleanup, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	return run.cleanup(cleanup, saved, request)
}

func (run *Service) cleanup(ctx context.Context, saved Snapshot, request Request) error {
	var failures []error
	for _, work := range saved.revocationsFor(request.URL) {
		if err := run.retryReceipt(ctx, request, work, run.notifyCancellation); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (run *Service) retryReceipt(ctx context.Context, request Request, work revocation, notify cancellationSender) error {
	if err := request.checkSavedConsole(work.claimAuthority); err != nil {
		return errors.Join(ErrRevocationPending, err)
	}
	revoke := run.reserveRevocation(work, notify)
	err := revoke(ctx)
	if err != nil {
		run.dependencies.Log.Warn("relay_cleanup_deferred", "operation_id", work.OperationID, "reason", err)
	}
	return err
}

func (service *Service) records(address string) (Snapshot, error) {
	if err := relayconfig.ValidateRelayURL(address); err != nil {
		return Snapshot{}, err
	}
	if service.dependencies.Store == nil {
		return Snapshot{}, errors.New("relay configuration storage is unavailable")
	}
	return service.dependencies.Store.Load()
}

// Cancel abandons the current installation. Retrying cleanup must never
// implicitly withdraw a newer approval for the same relay.
func (service *Service) Cancel(ctx context.Context, address string) error {
	saved, err := service.records(address)
	if err != nil {
		return err
	}
	if pending := saved.installationFor(address); pending != nil {
		return service.abandon(ctx, pending, nil)
	}
	if len(saved.invalidRecords) != 0 {
		return ErrDamagedRecord
	}
	return ErrNoPendingSetup
}

// Cleanup is idempotent, including when another process already finished it.
func (service *Service) Cleanup(ctx context.Context, address string) error {
	saved, err := service.records(address)
	if err != nil {
		return err
	}
	// A CLI user can paste the original input. A retry from a displayed
	// recovery row must never fall through to a different row after a race.
	if target := relaymount.Explicit(address); target != address && saved.revocationStatus(address) == RevocationClear {
		address = target
	}
	err = service.cleanup(ctx, saved, Request{URL: address})
	// A damaged file cannot safely identify its relay. Still process every
	// valid receipt, but an explicit audit cannot certify a clean result.
	if len(saved.invalidRecords) != 0 {
		return errors.Join(err, ErrDamagedRecord)
	}
	return err
}
