package relaysetup

import (
	"context"
	"strconv"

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
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if current.relayRevision(candidate.PublicURL) != observed.relayRevision(candidate.PublicURL) {
			return ErrSettingsChanged
		}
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
		next, err := apply(current.Config, candidate)
		if err == nil {
			current.Config = next
		}
		return err
	})
	if err != nil {
		return Result{}, err
	}
	// Offline key imports commit independently of the old console.
	result := installationResult(saved.Config, candidate.PublicURL, "")
	result.RevocationPending = run.retryRevocations(ctx, saved, Request{URL: candidate.PublicURL}) != nil
	return result, nil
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

// InterruptedInstallation identifies the only attempt a recovery action may target.
type InterruptedInstallation struct {
	Attempt string
	err     error
}

func (e *InterruptedInstallation) Error() string { return e.err.Error() }
func (e *InterruptedInstallation) Unwrap() error { return e.err }

func (pending *installationRecord) attempt() string {
	return pending.OperationID + "." + strconv.FormatUint(pending.Generation, 10)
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
		current.trackInstallation(&next)
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	run.dependencies.Log.Info("relay_installation_resumed", "operation_id", next.OperationID, "generation", next.Generation)
	result, err := run.confirm(ctx, &next, progress)
	if err == nil {
		result.RevocationPending = run.retryRevocations(ctx, saved, request) != nil
	} else {
		result.RevocationPending = saved.hasRevocation(request.URL)
	}
	return result, err
}
