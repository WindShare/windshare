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
		result, err := engine.relaySetup.Run(ctx, request, func(event relaysetup.Progress) { control.Emit(event) })
		if err == nil {
			engine.network.RelaySettingsChanged(ctx)
		}
		return task.Completion[RelaySetupResult]{Value: result, Settlement: relaySetupSettlement(ctx, err)}
	})
}

func (engine *Engine) CancelRelaySetup(ctx context.Context, address string) error {
	return engine.stopRelaySetup(ctx, func(ctx context.Context) error { return engine.relaySetup.Cancel(ctx, address) })
}

// StopRelaySetupOperation targets only the receipt returned by a joined setup.
func (engine *Engine) StopRelaySetupOperation(ctx context.Context, receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) error {
	return engine.stopRelaySetup(ctx, func(ctx context.Context) error {
		return engine.relaySetup.StopOperation(ctx, receipt, reason)
	})
}

func (engine *Engine) stopRelaySetup(ctx context.Context, stop func(context.Context) error) error {
	// Cancellation changes durable local and remote state, so shutdown must join
	// it just as it joins enrollment instead of admitting work after Close.
	current, err := start(engine, ctx, func(ctx context.Context, _ task.Control) task.Completion[struct{}] {
		return task.Completion[struct{}]{Settlement: relaySetupSettlement(ctx, stop(ctx))}
	})
	if err != nil {
		return err
	}
	// The task already inherits ctx. Join it so a timeout cannot mask the
	// distinction between a failed local write and a deferred revocation.
	result, err := current.Wait(context.Background())
	return errors.Join(err, result.Err)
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
