package relaysetup

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/engine/relayprofile"
)

func (run *Service) awaitCredential(ctx context.Context, pending *browserPairing, progress func(Progress)) (*installationRecord, error) {
	var issued credentialResponse
	approval := pending.Enrollment
	plan := pollPlan{phase: approvalPoll, operationID: pending.OperationID, enrollmentID: approval.ID,
		deadline: time.UnixMilli(approval.ExpiresAt), interval: time.Duration(approval.IntervalMS) * time.Millisecond}
	err := run.poll(ctx, plan, progress, func(attempt context.Context) error {
		current, err := run.dependencies.Store.PairingRevision(attempt, pending.RelayURL)
		if err != nil {
			return err
		}
		if current != pending.RelayRevision {
			run.dependencies.Log.Info("relay_approval_invalidated", "operation_id", pending.OperationID, "enrollment_id", approval.ID,
				"profile_changed", current.Profile != pending.RelayRevision.Profile, "import_changed", current.ImportID != pending.RelayRevision.ImportID)
			return ErrSettingsChanged
		}
		return run.post(attempt, pending.claimAuthority, "/claim", pending.claimant(approval.ID), &issued)
	})
	if err != nil {
		return nil, err
	}
	if issued.ID == "" || issued.AccessKey == "" {
		return nil, errors.New("empty enrollment credential")
	}
	if issued.Role == "" && pending.Node.Platform == "" {
		issued.Role = relayprofile.Service
	}
	switch issued.Role {
	case relayprofile.Owner, relayprofile.Service, relayprofile.Account:
	default:
		return nil, errors.New("invalid enrollment credential role")
	}
	// Fence concurrent edits and persist the credential before the first
	// request that can activate it, never while the browser is still open.
	claimed := &installationRecord{installTarget: pending.installTarget, EnrollmentID: approval.ID, Credential: credential(issued)}
	_, err = run.dependencies.Store.Update(ctx, func(current *Snapshot) error {
		if current.relayRevision(claimed.RelayURL) != claimed.RelayRevision {
			return ErrSettingsChanged
		}
		if current.installationFor(claimed.RelayURL) != nil || current.installations[claimed.OperationID] != nil || current.revocations[claimed.OperationID].OperationID != "" {
			return ErrSetupSuperseded
		}
		if _, err := current.ReplaceIdentity(claimed.profile(claimed.Credential)); err != nil {
			return err
		}
		current.trackInstallation(claimed)
		return nil
	})
	return claimed, err
}
