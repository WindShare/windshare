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

func (run *workflow) install(ctx context.Context, observed Snapshot, candidate relayprofile.Candidate, apply func(relayconfig.Config, relayprofile.Candidate) (relayconfig.Config, error)) (Result, error) {
	pending := observed.PendingFor(candidate.PublicURL)
	saved, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if current.SettingsRevision() != observed.SettingsRevision() || current.importID != observed.importID {
			return errSettingsChangedBeforePending
		}
		if pending != nil {
			if err := current.retireInvalidated(pending); err != nil {
				return err
			}
		} else if current.PendingFor(candidate.PublicURL) != nil {
			return ErrPendingSetup
		}
		if work, ok := current.revocationFor(candidate.PublicURL); ok && work.matchesKey(candidate.AccessKey) {
			return errKeyAwaitingRevocation
		}
		next, err := apply(current.Config, candidate)
		if err == nil {
			current.expireApprovals(run.dependencies.Now())
			current.Config = next
		}
		return err
	})
	if err != nil {
		return Result{}, err
	}
	if pending != nil {
		run.logInvalidation(saved, pending)
	}
	result := installationResult(saved.Config, candidate.PublicURL, "")
	_, result.RevocationPending = saved.revocationFor(candidate.PublicURL)
	return result, nil
}

func replacementSettingsChangedErr(replacement KeyReplacement) error {
	if replacement.source == RecoveryContinue {
		return errSettingsChangedWhilePending
	}
	return errSettingsChangedBeforePending
}

// Discovery can run concurrently with a second client finishing the pairing.
// Commit the key and retire the exact checkpoint in the same local transaction.
func (run *workflow) replacePairing(ctx context.Context, saved Snapshot, request Request) (Result, error) {
	pending := saved.PendingFor(request.URL)
	if !pending.matches(request) {
		return Result{}, ErrSetupSuperseded
	}
	if pending.validity(saved) == invalidatedByImport {
		return Result{}, run.retireInvalidated(ctx, pending, request)
	}
	expected := request.Replacement.expectedRevision(pending)
	if saved.relayRevision(pending.RelayURL) != expected {
		run.dependencies.Log.Info("relay_pairing_replacement_stale", "operation_id", pending.OperationID,
			"phase", pending.phase.stage(), "source", request.Replacement.source, "stage", "preflight")
		return Result{}, replacementSettingsChangedErr(request.Replacement)
	}
	profile := run.manualProfile(ctx, saved, request)
	var abandoned *PendingSetup
	committed, err := run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		active := current.pairings[pending.OperationID]
		if !active.matches(request) {
			return ErrSetupSuperseded
		}
		if active.RelayRevision != pending.RelayRevision ||
			active.validity(*current) == invalidatedByImport ||
			current.relayRevision(active.RelayURL) != expected {
			return replacementSettingsChangedErr(request.Replacement)
		}
		if active.credential().AccessKey == request.AccessKey {
			return errReplacingWithClaimedKey
		}
		next, err := current.ReplaceIdentity(profile)
		if err != nil {
			return err
		}
		abandoned, err = current.abandonPairing(pending)
		if err == nil {
			current.Config = next
		}
		return err
	})
	if err != nil {
		if errors.Is(err, ErrSettingsChanged) {
			run.dependencies.Log.Info("relay_pairing_replacement_stale", "operation_id", pending.OperationID,
				"phase", pending.phase.stage(), "source", request.Replacement.source, "stage", "commit")
		}
		return Result{}, err
	}

	// A blocked console must not turn a committed offline import into a failure.
	// An unconfirmed revocation remains durable for the next cleanup attempt.
	result := installationResult(committed.Config, profile.PublicURL, "")
	cleanup, cancel := context.WithTimeout(ctx, approvalDismissalTimeout)
	defer cancel()
	result.RevocationPending = run.finishCancellation(cleanup, committed, abandoned) != nil
	run.dependencies.Log.Info("relay_pairing_replaced", "operation_id", abandoned.OperationID,
		"phase", abandoned.phase.stage(), "revocation_pending", result.RevocationPending)
	return result, nil
}

func pendingInstallation(current Snapshot, pending *PendingSetup) (relayconfig.Config, error) {
	if err := ownsPending(current, pending); err != nil {
		return relayconfig.Config{}, err
	}
	if current.pairings[pending.OperationID].phase.stage() != (installing{}).stage() {
		return relayconfig.Config{}, ErrSetupSuperseded
	}
	if pending.validity(current) != pairingCurrent {
		return relayconfig.Config{}, errSettingsChangedWhilePending
	}
	return current.ReplaceIdentity(pending.profile(pending.credential().AccessKey))
}

func (pending *PendingSetup) profile(accessKey string) relayprofile.Candidate {
	return relayprofile.Candidate{PublicURL: pending.RelayURL, Node: pending.Node, Role: pending.credential().Role, AccessKey: accessKey, ConsoleURL: pending.ConsoleURL, ManagedTurn: pending.ManagedTurn, OfferedFrontend: pending.OfferedFrontend}
}
