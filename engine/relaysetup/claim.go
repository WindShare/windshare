package relaysetup

import (
	"context"
	"errors"

	"github.com/windshare/windshare/engine/relayprofile"
)

func (run *workflow) awaitCredential(ctx context.Context, pending *PendingSetup, progress func(Progress)) (Snapshot, error) {
	var credential credentialResponse
	err := run.poll(ctx, pending, progress, func(attempt context.Context) error {
		current, err := run.currentPending(pending)
		if err != nil {
			return err
		}
		if current.SettingsRevision() != pending.SettingsRevision {
			run.dependencies.Log.Info("relay_setup_settings_changed", "operation_id", pending.OperationID,
				"enrollment_id", pending.enrollment().ID)
			return errSettingsChangedWhilePending
		}
		return run.post(attempt, pending.claimAuthority, "/claim", claimant(pending), &credential)
	})
	if err != nil {
		return Snapshot{}, err
	}
	if credential.ID == "" || credential.AccessKey == "" {
		return Snapshot{}, errors.New("empty enrollment credential")
	}
	if credential.Role == "" && pending.Node.Platform == "" {
		credential.Role = relayprofile.Service
	}
	switch credential.Role {
	case relayprofile.Owner, relayprofile.Service, relayprofile.Account:
	default:
		return Snapshot{}, errors.New("invalid enrollment credential role")
	}
	// Retain cancellation authority even if settings changed during the
	// HTTP call; only installation may publish the issued credential.
	return run.checkpoint(ctx, pending, func(current *PendingSetup) setupPhase {
		return installing{Enrollment: current.enrollment(), Credential: credentialValue(credential)}
	})
}
