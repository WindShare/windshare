package cli

import (
	"context"
	"errors"

	"github.com/windshare/windshare/cmd/wind/internal/command"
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
		app.writeCompleteLine("%s (%s)", relay.URL, relayEnabledLabel(relay.Enabled))
	}
	for _, repair := range view.Repairs {
		kind := "relay"
		if repair.Kind == relayconfig.RepairSelection {
			kind = "selection"
		}
		state := "disabled"
		if repair.Selected {
			state = "paused"
		}
		app.writeCompleteLine("%s (%s %s, check address)", repair.Address, kind, state)
		if repair.Previous != "" {
			if repair.Kind == relayconfig.RepairCredential {
				app.writeCompleteLine("  Only if you authorized %s, run %s relay confirm-previous %s", repair.Previous, command.Name, repair.Reference)
			} else {
				app.writeCompleteLine("  To keep using %s, run %s relay confirm-previous %s", repair.Previous, command.Name, repair.Reference)
			}
		}
		app.writeCompleteLine("  Remove this %s with %s relay remove %s", kind, command.Name, repair.Reference)
	}
	if view.AtCapacity && view.Mode == relayconfig.Automatic {
		app.writeCompleteLine("All eight relay slots are selected. Disable a relay to make room for the built-in network.")
	}
	// Selected mode excludes the built-in network, so without an enabled relay
	// every later share would stop before publishing a link.
	if view.Mode == relayconfig.Selected && !view.HasEnabledRelay() {
		if len(view.Repairs) > 0 {
			app.writeCompleteLine("No selected relay is ready. Review the addresses above or enable another saved relay.")
		} else {
			app.writeCompleteLine("%s", selectedModeNoEnabledRelayWarning(view.Relays, hostShellIsWindows()))
		}
	}
	return ExitOK
}

func selectedModeNoEnabledRelayWarning(relays []relayconfig.RelayView, windows bool) string {
	if len(relays) == 0 {
		return "No relay is saved, so shares cannot start in selected mode. Run " +
			command.Name + " relay add <url> or " + command.Name + " relay mode automatic."
	}
	if len(relays) == 1 {
		return "No saved relay is enabled, so shares cannot start in selected mode. Run " +
			command.Name + " relay mode automatic or " + command.Name + " relay add <url>, or enable it with: " +
			relayActionCommand("enable", relayURLCommandArg(relays[0].URL, windows))
	}
	return "No saved relay is enabled, so shares cannot start in selected mode. Run " +
		relayActionCommand("enable", shellArgument(relayURLPlaceholder)) + ", " + command.Name + " relay add <url>, or " + command.Name + " relay mode automatic."
}
