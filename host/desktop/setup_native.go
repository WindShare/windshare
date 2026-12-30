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

func (setup nativeSetup) savePreference(ctx context.Context, change func(*relayconfig.Config) error) error {
	_, err := setup.settings.Update(ctx, change)
	if err != nil && !errors.Is(err, relayconfig.ErrCommitPending) {
		return err
	}
	// Admission and the running network must use the published policy even
	// while local bookkeeping is waiting for the next read.
	setup.engine.NotifyRelaySettingsChanged(ctx)
	return nil
}

func (setup nativeSetup) run(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (SetupResult, error) {
	var result SetupResult
	if input.Preference != nil {
		var change relayconfig.PreferenceResult
		err := setup.savePreference(ctx, func(config *relayconfig.Config) error {
			var err error
			change, err = input.Preference.ApplyWithResult(config)
			return err
		})
		if err != nil {
			return SetupResult{}, err
		}
		return SetupResult{FrontendSaved: change.FrontendSaved, Removal: change.Removal}, nil
	}
	if input.FrontURL != "" {
		if err := setup.savePreference(ctx, func(config *relayconfig.Config) error {
			config.FrontURL = input.FrontURL
			return nil
		}); err != nil {
			return result, err
		}
		// The explicit frontend edit has its own commit point. Relay failure or
		// cancellation cannot roll it back over a later CLI or GUI edit.
		result.FrontendSaved = true
		if progress != nil {
			progress(relaysetup.Progress{Stage: "frontend_saved"})
		}
	}
	if input.RelayURL == "" {
		return result, nil
	}
	receipt, err := setup.runRelay(ctx, input, progress)
	result.Revocations = receipt.Revocations
	if err != nil {
		result.RelayURL = input.RelayURL
		result.uncommittedAttempt = receipt.UncommittedAttempt(input.InstallationDecision, err)
		return result, err
	}
	result.RelayURL, result.RelaySaved = receipt.RelayURL, input.Action != relaysetup.AbandonInstallation
	return result, nil
}

func (setup nativeSetup) runRelay(ctx context.Context, input SetupInput, progress func(relaysetup.Progress)) (relaysetup.Result, error) {
	current, err := setup.engine.StartRelaySetup(ctx, engine.RelaySetupRequest{
		URL: input.RelayURL, Anonymous: input.Anonymous, Operation: input.RelayOperation, AccessKey: input.AccessKey,
		DeviceName: setup.defaultDeviceName(), ConfirmConsole: input.confirmConsole,
		Installation:     input.InstallationDecision,
		StartRevocations: input.startRevocations,
	})
	if err != nil {
		return relaysetup.Result{}, err
	}
	for observation := range current.Observations() {
		if event, ok := observation.Event.(engine.RelaySetupProgress); ok && progress != nil {
			progress(event)
		}
	}
	settled, err := current.Wait(context.Background())
	if err != nil {
		return relaysetup.Result{}, err
	}
	return settled.Value, settled.Err
}
