package relaysetup

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/engine/relayconfig"
)

const cleanupTimeout = 3 * time.Second

// A failed setup may still owe a batch retry. The actual mount can differ
// from the input, and a guest switch may already have queued its own cleanup.
func (result *Result) recordCleanup(mount string, status RevocationStatus, refs []RevocationRef) {
	if status != RevocationClear {
		result.Revocations, result.RevocationRefs = status, refs
		if result.RelayURL == "" {
			result.RelayURL = mount
		}
	}
}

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
		return work.reference().retryError(revoke(ctx))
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

func (run *Service) retryRevocations(ctx context.Context, refs []RevocationRef, request Request) ([]RevocationRef, error) {
	_, receipts, err := run.retryTargets(refs)
	if err != nil {
		return refs, err
	}
	cleanup, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	return run.cleanup(cleanup, receipts, request)
}

func (run *Service) cleanup(ctx context.Context, receipts []revocation, request Request) ([]RevocationRef, error) {
	var failures []error
	var deferred []RevocationRef
	for _, work := range receipts {
		if err := run.retryReceipt(ctx, request, work, run.notifyCancellation); err != nil {
			deferred = append(deferred, work.reference())
			failures = append(failures, err)
		}
	}
	if len(failures) == 1 {
		return deferred, deferred[0].retryError(failures[0])
	}
	return deferred, errors.Join(failures...)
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
	return service.loadRecords()
}

func (service *Service) loadRecords() (Snapshot, error) {
	if service.dependencies.Store == nil {
		return Snapshot{}, errors.New("relay configuration storage is unavailable")
	}
	return service.dependencies.Store.Load()
}

// Cancel accepts either the current pairing's address or an attempt from a
// recovery prompt. Only the latter can survive reuse of the same address.
func (service *Service) Cancel(ctx context.Context, target string) error {
	pending, err := service.cancellationTarget(target)
	if err != nil {
		return err
	}
	return service.abandon(ctx, pending, nil)
}

// Cleanup is idempotent, including when another process already finished it.
func (service *Service) Cleanup(ctx context.Context, target string) error {
	saved, receipts, err := service.cleanupTargets(target)
	if err != nil {
		return err
	}
	_, err = service.cleanup(ctx, receipts, Request{})
	// A damaged file cannot safely identify its relay. Still process every
	// valid receipt, but an explicit audit cannot certify a clean result.
	if len(saved.invalidRecords) != 0 {
		return errors.Join(err, ErrDamagedRecord)
	}
	return err
}
