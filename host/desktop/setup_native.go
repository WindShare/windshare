package desktop

import (
	"context"
	"errors"
	"os"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

type relaySetupEngine interface {
	StartRelaySetup(context.Context, engine.RelaySetupRequest) (*engine.Task[engine.RelaySetupResult], error)
	StopRelaySetupOperation(context.Context, relaysetup.PairingReceipt, relaysetup.StopReason) error
	NotifyRelaySettingsChanged(context.Context)
}

type nativeSetup struct {
	settings relayconfig.FileStore
	engine   relaySetupEngine
	hostname func() (string, error)
}

func newNativeSetup(settings relayconfig.FileStore, app relaySetupEngine) nativeSetup {
	return nativeSetup{settings: settings, engine: app, hostname: os.Hostname}
}

func (setup nativeSetup) defaultDeviceName() string {
	var host string
	if setup.hostname != nil {
		host, _ = setup.hostname()
	}
	return relaysetup.DefaultDeviceName(host)
}

func (setup nativeSetup) run(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
	var result SetupResult
	if input.Preference != nil {
		_, err := setup.settings.Update(ctx, input.Preference.Apply)
		if err == nil {
			setup.engine.NotifyRelaySettingsChanged(ctx)
		}
		result.FrontendSaved = err == nil && input.Preference.Action == "frontend"
		result.RelayRemoved = err == nil && input.Preference.Action == "remove"
		return result, err
	}
	if input.FrontURL != "" {
		if _, err := setup.settings.Update(ctx, func(config *relayconfig.Config) error {
			config.FrontURL = input.FrontURL
			return nil
		}); err != nil {
			return result, err
		}
		// The explicit frontend edit has its own commit point. Relay failure or
		// cancellation cannot roll it back over a later CLI or GUI edit.
		result.FrontendSaved = true
		setup.engine.NotifyRelaySettingsChanged(ctx)
		if progress != nil {
			progress(relaysetup.Progress{Stage: "frontend_saved"})
		}
	}
	if input.RelayURL == "" {
		return result, nil
	}
	current, err := setup.engine.StartRelaySetup(ctx, engine.RelaySetupRequest{
		URL: input.RelayURL, Anonymous: input.Anonymous, Operation: input.RelayOperation, AccessKey: input.AccessKey,
		DeviceName: setup.defaultDeviceName(), ConfirmConsole: input.confirmConsole, Replacement: input.replacement,
	})
	if err != nil {
		// A cancel can beat task admission. The previous pairing still belongs
		// to its holder even though no replacement transaction has run.
		result.receipt = input.replacement.OwnedReceipt()
		if result.receipt.OperationID != "" {
			result.RelayURL = input.RelayURL
		}
		return result, err
	}
	for observation := range current.Observations() {
		if event, ok := observation.Event.(engine.RelaySetupProgress); ok && progress != nil {
			progress(event)
		}
	}
	settled, err := current.Wait(context.Background())
	result.IsolatedRecords = len(settled.Value.IsolatedRecords)
	result.receipt = settled.Value.Pairing
	if err == nil {
		err = settled.Err
	}
	if err == nil {
		result.RelayURL, result.RelaySaved = settled.Value.RelayURL, true
		result.RevocationPending = settled.Value.RevocationPending
		return result, nil
	}
	if failure, ok := errors.AsType[*relaysetup.SetupError](err); ok {
		result.RelayURL = failure.Recovery.RelayURL
		switch failure.Recovery.Action {
		case relaysetup.RecoveryContinue, relaysetup.RecoveryReplace, relaysetup.RecoveryCancel:
			// Discovery may advertise an equivalent spelling. Keep the address
			// the user submitted so clients need no URL normalization of their own.
			result.RelayURL = input.RelayURL
		}
		result.replacement = failure.Recovery.Replacement()
		if failure.Recovery.Action == relaysetup.RecoveryRevoke {
			result.receipt = failure.Recovery.PairingReceipt
		}
	}
	return result, err
}

func (setup nativeSetup) stop(ctx context.Context, receipt relaysetup.PairingReceipt, reason relaysetup.StopReason) error {
	if receipt.OperationID == "" {
		return nil
	}
	err := setup.engine.StopRelaySetupOperation(ctx, receipt, reason)
	// Run has joined before this call. An installation that won the race stays
	// committed; only an unfinished enrollment belongs to this cleanup.
	if errors.Is(err, relaysetup.ErrNoPendingSetup) {
		return nil
	}
	return err
}
