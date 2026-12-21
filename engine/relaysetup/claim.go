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
	// Preserve a complete claim across shutdown before any request can
	// activate it. Only the bounded local write outlives the caller.
	claimed := &installationRecord{installTarget: pending.installTarget, EnrollmentID: approval.ID, Credential: credential(issued)}
	handoff, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	_, err = run.dependencies.Store.Update(handoff, func(current *Snapshot) error {
		if errors.Is(context.Cause(ctx), errGuestSelected) {
			return context.Canceled
		}
		if current.relayRevision(claimed.RelayURL) != claimed.RelayRevision {
			return ErrSettingsChanged
		}
		if current.installationFor(claimed.RelayURL) != nil || current.installations[claimed.OperationID] != nil || current.revocations[claimed.OperationID].OperationID != "" {
			return ErrSetupSuperseded
		}
		// Another relay may have taken the last slot during browser approval.
		// Capacity limits activation, not the durability of a valid claim.
		if err := claimed.validate(); err != nil {
			return err
		}
		current.trackInstallation(claimed)
		return nil
	})
	return claimed, err
}
