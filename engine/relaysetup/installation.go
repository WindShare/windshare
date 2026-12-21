package relaysetup

import (
	"context"
	"errors"

	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
)

func installationResult(saved relayconfig.Config, address, credentialID string) Result {
	result := Result{RelayURL: address, CredentialID: credentialID, FrontURL: saved.FrontURL, ActiveRelays: saved.ActiveRelays, ConfiguredOnly: saved.ConfiguredOnly}
	for _, relay := range saved.Preferences("").Relays {
		if sameRelay(relay.URL, address) {
			result.Enabled, result.ConsoleURL, result.OfferedFrontend = relay.Enabled, relay.ConsoleURL, relay.OfferedFrontend
			break
		}
	}
	return result
}

func (run *Service) install(ctx context.Context, observed Snapshot, candidate relayprofile.Candidate, apply func(relayconfig.Config, relayprofile.Candidate) (relayconfig.Config, error)) (Result, error) {
	pending := observed.installationFor(candidate.PublicURL)
	expected := observed.relayRevision(candidate.PublicURL)
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if revision := current.relayRevision(candidate.PublicURL); revision != expected {
			if pending != nil && pending.owns(current.installations[pending.OperationID]) {
				return pending.options(revision).replacementError(ErrSettingsChanged)
			}
			return ErrSettingsChanged
		}
		if err := current.prepareReplacement(pending, candidate); err != nil {
			return err
		}
		next, err := apply(current.Config, candidate)
		if err == nil {
			current.Config = next
		}
		return err
	})
	recovering := errors.Is(err, relayconfig.ErrCommitPending)
	if err != nil && !recovering {
		// A rejected key or failed write can retry the same choice. A different
		// attempt or revision must never inherit that choice.
		if pending != nil && !errors.Is(err, relayconfig.ErrCommitUnknown) && !errors.Is(err, ErrSetupSuperseded) && !errors.Is(err, ErrSettingsChanged) {
			err = pending.options(expected).replacementError(err)
		}
		return Result{}, err
	}
	if pending != nil {
		run.dependencies.Log.Info("relay_installation_replaced", "operation_id", pending.OperationID, "generation", pending.Generation,
			"profile_changed", expected.Profile != pending.RelayRevision.Profile, "import_changed", expected.ImportID != pending.RelayRevision.ImportID)
	}
	// Offline key imports commit independently of the old console.
	result := installationResult(saved.Config, candidate.PublicURL, "")
	// Even if publication left a busy sidecar, the application can use the
	// profile. A retry must reopen the receipt and pass the write transaction
	// in revoke before it is allowed to contact the console.
	result.Revocations = saved.revocationStatus(candidate.PublicURL)
	return result, nil
}

// Retirement and the new identity must be staged in the same snapshot.
// A key queued for revocation cannot also become the replacement.
func (current *Snapshot) prepareReplacement(pending *installationRecord, candidate relayprofile.Candidate) error {
	if pending != nil {
		if err := current.retire(pending); err != nil {
			return err
		}
		if candidate.AccessKey == pending.Credential.AccessKey {
			return errKeyAwaitingRevocation
		}
	} else if current.HasPendingInstallation(candidate.PublicURL) {
		return ErrSetupSuperseded
	}
	for _, work := range current.revocations {
		if sameRelay(work.RelayURL, candidate.PublicURL) && work.matchesKey(candidate.AccessKey) {
			return errKeyAwaitingRevocation
		}
	}
	return nil
}

func pendingInstallation(current Snapshot, pending *installationRecord) (relayconfig.Config, error) {
	active := current.installations[pending.OperationID]
	if !pending.owns(active) {
		return relayconfig.Config{}, ErrSetupSuperseded
	}
	if current.relayRevision(pending.RelayURL) != pending.RelayRevision {
		return relayconfig.Config{}, ErrSettingsChanged
	}
	return current.ReplaceIdentity(pending.profile(pending.Credential))
}

func (pending installTarget) profile(key credential) relayprofile.Candidate {
	return relayprofile.Candidate{PublicURL: pending.RelayURL, Node: pending.Node, Role: key.Role, AccessKey: key.AccessKey, ConsoleURL: pending.ConsoleURL, ManagedTurn: pending.ManagedTurn, OfferedFrontend: pending.OfferedFrontend}
}

func (pending *installationRecord) owns(active *installationRecord) bool {
	return active != nil && active.claimAuthority == pending.claimAuthority && active.Generation == pending.Generation
}

// Transfer ownership before sending the next acknowledgement. A late cancel
// or response from the previous caller must not consume the new attempt.
func (run *Service) resume(ctx context.Context, pending *installationRecord, request Request, progress func(Progress)) (Result, error) {
	next := *pending
	next.Generation++
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if !pending.owns(current.installations[pending.OperationID]) || next.Generation == 0 {
			return ErrSetupSuperseded
		}
		// A conflict already present at takeover must never reach activation
		// cleanup, which can revoke a key after a lost acknowledgement.
		offer := pending.options(current.relayRevision(pending.RelayURL))
		if err := offer.checkResume(request.Installation); err != nil {
			return err
		}
		current.trackInstallation(&next)
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	run.dependencies.Log.Info("relay_installation_resumed", "operation_id", next.OperationID, "generation", next.Generation)
	cleanup := run.releaseSlots(ctx, saved, request, next.ConsoleURL)
	result, err := run.confirm(ctx, &next, cleanup, progress)
	result.Revocations = cleanup.finish()
	return result, err
}
