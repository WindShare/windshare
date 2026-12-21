package desktop

import (
	"context"
	"os"

	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

type relaySetupEngine interface {
	StartRelaySetup(context.Context, engine.RelaySetupRequest) (*engine.Task[engine.RelaySetupResult], error)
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
		DeviceName: setup.defaultDeviceName(), ConfirmConsole: input.confirmConsole,
		Installation: input.InstallationDecision,
	})
	if err != nil {
		return result, err
	}
	for observation := range current.Observations() {
		if event, ok := observation.Event.(engine.RelaySetupProgress); ok && progress != nil {
			progress(event)
		}
	}
	settled, err := current.Wait(context.Background())
	if err == nil {
		err = settled.Err
	}
	result.RevocationPending = settled.Value.RevocationPending
	if err == nil {
		result.RelayURL, result.RelaySaved = settled.Value.RelayURL, input.Action != relaysetup.AbandonInstallation
		return result, nil
	}
	result.RelayURL = input.RelayURL
	return result, err
}
