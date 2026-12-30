package cli

import (
	"context"
	"errors"
	"slices"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/core/networkendpoint"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

func (app *App) defaultFrontend() (string, error) {
	network, err := app.ensureNetwork()
	if err != nil {
		return "", err
	}
	if network != nil {
		return network.LinkHost, nil
	}
	return "default receiver website", nil
}

func savedRelayLabel(address string, enabled bool) string {
	base := networkendpoint.DisplayRelayAddress(address)
	state := relayEnabledLabel(enabled)
	if base != address {
		return base + " (" + state + ", query hidden)  " + relayconfig.SavedRelayTarget(address)
	}
	return base + " (" + state + ")"
}

func relayEnabledLabel(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

func (app *App) parseRelayPreferenceArgs(args []string) (string, string, int, bool) {
	action := args[0]
	flags := command.NewFlagSet("relay " + action)
	if action == "list" {
		err := command.ParseNoPositionals(flags, args[1:])
		if errors.Is(err, command.ErrHelp) {
			app.stderrLines().WriteLines(relayUsage)
			return "", "", ExitOK, false
		}
		if err != nil {
			app.writeCompleteLine("relay list: %v", err)
			return "", "", command.ParseExitCode(err).Int(), false
		}
		return action, "", ExitOK, true
	}
	positionals, err := command.ParseInterleaved(flags, args[1:])
	if errors.Is(err, command.ErrHelp) {
		app.stderrLines().WriteLines(relayUsage)
		return "", "", ExitOK, false
	}
	if err != nil {
		app.writeCompleteLine("relay %s: %v", action, err)
		return "", "", command.ParseExitCode(err).Int(), false
	}
	if len(positionals) != 1 || positionals[0] == "" {
		app.stderrLines().WriteLines(relayUsage)
		return "", "", ExitUsage, false
	}
	return action, positionals[0], ExitOK, true
}

func (app *App) writeRelayPreferenceFailure(action string, err error) int {
	app.writeCompleteLine("relay %s: %v", action, err)
	if errors.Is(err, relayconfig.ErrInvalidPreference) || relayconfig.IsUsageError(err) {
		return ExitUsage
	}
	return ExitFailure
}

func (app *App) relayPreferences(ctx context.Context, args []string) int {
	action, value, code, ready := app.parseRelayPreferenceArgs(args)
	if !ready {
		return code
	}
	store := app.engineConfig.RelaySetup.Store
	if store == nil {
		return app.writeRelayPreferenceFailure(action, errors.New("relay configuration storage is unavailable"))
	}
	var saved relaysetup.Snapshot
	var err error
	if action == "list" {
		saved, err = store.Load()
	} else {
		change := relayconfig.PreferenceEdit{Action: action, Value: value}
		switch {
		case change.Action == "community":
			change.Action = "community_nodes"
		case change.Action == "frontend" && change.Value == "default":
			change.Value = ""
		}
		saved, err = store.Update(ctx, func(snapshot *relaysetup.Snapshot) error { return change.Apply(&snapshot.Config) })
	}
	if errors.Is(err, relayconfig.ErrCommitPending) {
		app.writeCompleteLine("%s", relayconfig.FormatSaveError(err))
	} else if err != nil {
		return app.writeRelayPreferenceFailure(action, err)
	}
	frontend, err := app.defaultFrontend()
	if err != nil {
		return app.writeRelayPreferenceFailure(action, err)
	}
	view := saved.Preferences(frontend)
	app.writeCompleteLine("Relay mode: %s. Share website: %s", view.Mode, view.Frontend)
	switch {
	case view.Mode == relayconfig.Automatic:
		app.writeCompleteLine("Community nodes: %s", relayEnabledLabel(view.CommunityNodes))
	case action == "community":
		app.writeCompleteLine("Community nodes: %s (applies in automatic mode)", relayEnabledLabel(view.CommunityNodes))
	}
	for _, relay := range view.Relays {
		app.writeCompleteLine("%s", savedRelayLabel(relay.URL, relay.Enabled))
	}
	for _, repair := range view.Repairs {
		app.writeRelayRepair(repair)
	}
	if warning := relaySelectionWarning(view); warning != "" {
		app.writeCompleteLine("%s", warning)
	}
	return ExitOK
}

func (app *App) writeRelayRepair(repair relayconfig.MountRepair) {
	kind := "relay"
	if repair.Kind == relayconfig.RepairSelection {
		kind = "selection"
	}
	state := "disabled"
	if repair.Selected {
		state = "paused"
	}
	app.writeCompleteLine("%s (%s %s, check address)", repair.Address, kind, state)
	switch repair.Confirmation {
	case relayconfig.ConfirmationIdentityConflict:
		app.writeCompleteLine("  This entry cannot be restored while another saved relay uses the previous address.")
	case relayconfig.ConfirmationAvailable:
		if repair.Kind == relayconfig.RepairCredential {
			app.writeCompleteLine("  Only if you authorized %s, run %s relay confirm-previous %s", repair.Previous, command.Name, repair.Reference)
		} else {
			app.writeCompleteLine("  To confirm %s, run %s relay confirm-previous %s", repair.Previous, command.Name, repair.Reference)
		}
	}
	if repair.Selected && repair.Kind != relayconfig.RepairSelection {
		app.writeCompleteLine("  Free the slot and keep this relay with %s relay disable %s", command.Name, repair.Reference)
	}
	app.writeCompleteLine("  Remove this %s with %s relay remove %s", kind, command.Name, repair.Reference)
}

func relaySelectionWarning(view relayconfig.Preferences) string {
	enabled := view.HasEnabledRelay()
	switch {
	case view.AtCapacity && !enabled:
		return "All eight selected relays are paused. Disable a relay or remove a selection to free a slot."
	case view.AtCapacity && view.Mode == relayconfig.Automatic:
		return "All eight relay slots are selected. Disable a relay to make room for the built-in network."
	case view.Mode != relayconfig.Selected || enabled:
		return ""
	case slices.ContainsFunc(view.Repairs, func(r relayconfig.MountRepair) bool { return r.Selected }):
		return "No selected relay is ready. Review the paused addresses above or choose another relay."
	case len(view.Relays) == 0 && len(view.Repairs) > 0:
		return "No saved relay is ready. Review the disabled addresses above or add another relay."
	default:
		return selectedModeNoEnabledRelayWarning(view.Relays, hostShellIsWindows())
	}
}

func selectedModeNoEnabledRelayWarning(relays []relayconfig.RelayView, windows bool) string {
	if len(relays) == 0 {
		return "No relay is saved, so shares cannot start in selected mode. Run " +
			command.Name + " relay add <url> or " + command.Name + " relay mode automatic."
	}
	if len(relays) == 1 {
		return "No saved relay is enabled, so shares cannot start in selected mode. Run " +
			command.Name + " relay mode automatic or " + command.Name + " relay add <url>, or enable it with: " +
			relayActionCommand("enable", relayURLCommandArg(relayconfig.SavedRelayTarget(relays[0].URL), windows))
	}
	return "No saved relay is enabled, so shares cannot start in selected mode. Run " +
		relayActionCommand("enable", shellArgument(relayURLPlaceholder)) + ", " + command.Name + " relay add <url>, or " + command.Name + " relay mode automatic."
}
