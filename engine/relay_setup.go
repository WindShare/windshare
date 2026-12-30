package engine

import (
	"context"
	"errors"

	"github.com/windshare/windshare/engine/internal/task"
	"github.com/windshare/windshare/engine/relaysetup"
)

type RelaySetupRequest = relaysetup.Request
type RelaySetupResult = relaysetup.Result
type RelaySetupProgress = relaysetup.Progress

func (engine *Engine) StartRelaySetup(ctx context.Context, request RelaySetupRequest) (*Task[RelaySetupResult], error) {
	return start(engine, ctx, func(ctx context.Context, control task.Control) task.Completion[RelaySetupResult] {
		result, err := engine.relaySetup.Commit(ctx, request, func(event relaysetup.Progress) { control.Emit(event) })
		if err == nil && request.Installation.Action != relaysetup.AbandonInstallation {
			engine.network.RelaySettingsChanged(ctx)
		}
		return task.Completion[RelaySetupResult]{Value: result, Settlement: relaySetupSettlement(ctx, err)}
	})
}

func (engine *Engine) RelayRecovery() (relaysetup.Recovery, error) {
	return engine.relaySetup.Recovery()
}

func (engine *Engine) RetryRelayRevocations(ctx context.Context, refs []relaysetup.RevocationRef) error {
	return engine.relaySetup.RetryRevocations(ctx, refs)
}

// NotifyRelaySettingsChanged delivers any newly pending community eligibility
// notice and wakes background community discovery after direct relayconfig edits.
func (engine *Engine) NotifyRelaySettingsChanged(ctx context.Context) {
	engine.mu.Lock()
	closing := engine.closing
	engine.mu.Unlock()
	if closing {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	engine.network.RelaySettingsChanged(ctx)
}

func relaySetupSettlement(ctx context.Context, err error) task.Settlement {
	if err == nil {
		return task.Settlement{Outcome: task.OutcomeSuccess}
	}
	if errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return task.Settlement{Outcome: task.OutcomeCancelled, Err: err}
	}
	return task.Settlement{Outcome: task.OutcomeFailed, FailureClass: task.FailureLocal, Err: err}
}
