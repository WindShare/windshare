package relaysetup

import (
	"context"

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
		active := current.installationFor(candidate.PublicURL)
		if pending != nil {
			if active == nil || active.OperationID != pending.OperationID {
				return ErrSetupSuperseded
			}
			if candidate.AccessKey == active.Credential.AccessKey {
				return errKeyAwaitingRevocation
			}
			current.retire(active)
		} else if active != nil {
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
	run.retryRevocations(ctx, saved, Request{URL: candidate.PublicURL})
	return installationResult(saved.Config, candidate.PublicURL, ""), nil
}

func pendingInstallation(current Snapshot, pending *installationRecord) (relayconfig.Config, error) {
	active := current.installations[pending.OperationID]
	if active == nil || active.claimAuthority != pending.claimAuthority {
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
