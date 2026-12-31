package engine

import (
	"context"
	"time"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/engine/internal/share"
)

type ShareStartupState uint8

const (
	SharePreparing ShareStartupState = iota
	// Optional authorization can unblock an official relay while this share
	// still has an independent path to publication.
	ShareAuthorizationOptional
	ShareAuthorizationRequired
	ShareReadyReached
	ShareStartupFailed
)

// ShareSourceOmissions counts all skipped entries. Issues are bounded per cause.
type ShareSourceOmissions = share.SourceOmissionSummary
type ShareSourceIssue = share.SourceIssue

// ShareSnapshot separates retained startup from lifecycle and current relay
// admission. Existing P2P transfers do not depend on relay availability.
type ShareSnapshot struct {
	Idle              ShareIdleStatus
	State             TaskState
	Startup           ShareStartupState
	Ready             ShareReady
	StartupError      error
	StartupRetryAt    time.Time
	Authorization     *ShareAuthorization
	RelayAvailability *RelayAvailability
	SourceOmissions   *ShareSourceOmissions
	// Result is present only after Done closes: all task work has joined.
	Result *TaskResult[ShareResult]
}

func (current *ShareTask) Snapshot() ShareSnapshot {
	select {
	case <-current.Done():
		return current.terminalSnapshot()
	default:
	}
	snapshot := current.controllerSnapshot()
	// Read lifecycle after controller state so cancellation cannot pair a newer
	// readiness result with a lifecycle sampled before the stop.
	snapshot.State = current.State()
	select {
	case <-current.Done():
		return current.terminalSnapshot()
	default:
	}
	return snapshot
}

// terminalSnapshot reads controller state only after Done has closed so every
// field happens-after background scans, shutdown joins, and controller.finish.
func (current *ShareTask) terminalSnapshot() ShareSnapshot {
	snapshot := current.controllerSnapshot()
	result, _ := current.Wait(context.Background())
	snapshot.Result = &result
	snapshot.State = TaskFinished
	if result.Outcome == OutcomeFailed && snapshot.Startup == ShareStartupFailed {
		snapshot.Authorization = shareAuthorization(snapshot.StartupError, current.selection)
	}
	return snapshot
}

func (current *ShareTask) controllerSnapshot() ShareSnapshot {
	var snapshot ShareSnapshot
	status, hasStatus := current.controller.RelayStatus()
	_, err, settled := current.controller.Startup()
	switch {
	case settled && err != nil:
		snapshot.Startup = ShareStartupFailed
		snapshot.StartupError = err
	case settled:
		ready, projectionErr := current.Ready(context.Background())
		if projectionErr != nil {
			snapshot.Startup = ShareStartupFailed
			snapshot.StartupError = projectionErr
		} else {
			snapshot.Startup = ShareReadyReached
			snapshot.Ready = ready
			snapshot.Idle = current.controller.IdleStatus()
		}
	default:
		snapshot.StartupRetryAt = status.StartupRetryAt
		if status.Authorization != relayset.NoAuthorizationAction {
			snapshot.Startup = ShareAuthorizationOptional
			if status.Authorization == relayset.AuthorizationRequired {
				snapshot.Startup = ShareAuthorizationRequired
			}
			snapshot.Authorization = &ShareAuthorization{Kind: ShareOfficialAuthorization}
		}
	}
	if hasStatus && status.Availability.Total > 0 {
		value := relayAvailability(status.Availability)
		snapshot.RelayAvailability = &value
	}
	if omissions, hasOmissions := current.controller.SourceOmissions(); hasOmissions {
		snapshot.SourceOmissions = &omissions
	}
	return snapshot
}
