package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
)

// Relay synopses are the single source of truth shared between `wind relay`
// help and top-level `wind` usage so subcommands cannot drift out of sync.
const (
	relayAddSynopsis        = command.Name + " relay add <url> [--access-key <key> | --anonymous] [--name <device>] [--no-browser]"
	relayOnboardSynopsis    = command.Name + " relay onboard <url> [--name <device>] [--no-browser]"
	relayPreferenceSynopsis = command.Name + " relay list | mode <automatic|selected> | enable|disable|remove <url> | community <on|off> | frontend <url|default>"
	relayCancelSynopsis     = command.Name + " relay cancel <url>"
)

const relayUsage = "Usage:\n" +
	"  " + relayAddSynopsis + "\n" +
	"  " + relayOnboardSynopsis + "\n" +
	"  " + relayPreferenceSynopsis + "\n" +
	"  " + relayCancelSynopsis

type relayAction struct {
	run  func(context.Context, []string) int
	help command.HelpTarget
}

func (app *App) runRelay(ctx context.Context, args []string) int {
	if len(args) == 0 {
		app.stderrLines().WriteLines(relayUsage)
		return ExitUsage
	}
	if command.IsHelpFlag(args[0]) {
		app.stderrLines().WriteLines(relayUsage)
		return ExitOK
	}
	if args[0] == "help" {
		return app.relayHelpGroup().Resolve(command.HelpArgs{Args: args[1:]}).Int()
	}
	action, ok := app.lookupRelayAction(args[0])
	if !ok {
		return app.unknownRelayAction(args[0])
	}
	return action.run(ctx, args[1:])
}

func (app *App) lookupRelayAction(name string) (relayAction, bool) {
	switch name {
	case "add", "onboard":
		return relayAction{
			run: func(ctx context.Context, args []string) int {
				request, outcome := app.parseRelaySetupRequest(name, args)
				if outcome != requestParseReady {
					return outcome.exitCode()
				}
				return app.runRelaySetup(ctx, request)
			},
			help: command.HelpTarget{Show: func() command.ExitCode {
				_, outcome := app.parseRelaySetupRequest(name, []string{"--help"})
				return command.ExitCode(outcome.exitCode())
			}},
		}, true
	case "list", "mode", "enable", "disable", "remove", "frontend", "community":
		return relayAction{
			run: func(ctx context.Context, args []string) int {
				return app.relayPreferences(ctx, append([]string{name}, args...))
			},
		}, true
	case "cancel":
		return relayAction{
			run: app.runRelayCancel,
			help: command.HelpTarget{Show: func() command.ExitCode {
				_, outcome := app.parseRelayCancelURL([]string{"--help"})
				return command.ExitCode(outcome.exitCode())
			}},
		}, true
	default:
		return relayAction{}, false
	}
}

func (app *App) unknownRelayAction(action string) int {
	app.writeCompleteLine("relay: unknown action %q", command.RedactCommandToken(action))
	app.stderrLines().WriteLines(relayUsage)
	return ExitUsage
}

func (app *App) relayHelpGroup() command.HelpGroup {
	return command.HelpGroup{
		Label:     "relay help",
		WriteSelf: func() { app.stderrLines().WriteLines(relayUsage) },
		Lookup: func(topic string) (command.HelpTarget, bool) {
			action, ok := app.lookupRelayAction(topic)
			return action.help, ok
		},
		Unknown: func(topic string) {
			app.unknownRelayAction(topic)
		},
		WriteError: func(message string) {
			app.writeCompleteLine("%s", message)
		},
	}
}

func (app *App) parseRelayCancelURL(args []string) (string, requestParseOutcome) {
	flags := command.NewFlagSet("relay cancel")
	return app.parseRelayURL(flags, "relay cancel <url>", args)
}

func (app *App) runRelayCancel(ctx context.Context, args []string) (code int) {
	address, outcome := app.parseRelayCancelURL(args)
	if outcome != requestParseReady {
		return outcome.exitCode()
	}
	closeApp, err := app.ensureApplication(diagnostics.Sink{})
	if err != nil {
		return ExitFailure
	}
	defer app.closeCommandApplication(closeApp, &code)
	if err := app.application.CancelRelaySetup(ctx, address); err != nil {
		app.writeCompleteLine("relay cancel: %v", err)
		return relayCancelExitCode(err)
	}
	app.writeCompleteLine("Pending relay setup cancelled.")
	return ExitOK
}

type relaySetupCommand struct {
	request   engine.RelaySetupRequest
	noBrowser bool
}

func (app *App) parseRelaySetupRequest(operation string, args []string) (relaySetupCommand, requestParseOutcome) {
	cmd := relaySetupCommand{request: engine.RelaySetupRequest{Operation: relaysetup.AddProfile}}
	if operation == "onboard" {
		cmd.request.Operation = relaysetup.AuthorizeDevice
	}
	flags := command.NewFlagSet("relay " + operation)
	if operation == "add" {
		flags.BoolVar(&cmd.request.Anonymous, "anonymous", false, "use public guest access without pairing")
		flags.StringVar(&cmd.request.AccessKey, "access-key", "", "save this relay access key")
	}
	hostname, _ := os.Hostname()
	flags.BoolVar(&cmd.noBrowser, "no-browser", false, "display the approval URL without opening a browser")
	flags.StringVar(&cmd.request.DeviceName, "name", relaysetup.DefaultDeviceName(hostname), "device name displayed for browser approval")
	address, outcome := app.parseRelayURL(flags, flags.Name()+" <url> [options]", args)
	if outcome != requestParseReady {
		return relaySetupCommand{}, outcome
	}
	if err := relaysetup.ValidateDeviceName(cmd.request.DeviceName); err != nil {
		app.writeRelaySetupFailure(err)
		return relaySetupCommand{}, requestParseUsageFailure
	}
	if cmd.request.Anonymous && cmd.request.AccessKey != "" {
		app.writeCompleteLine("Choose one of --access-key and --anonymous.")
		return relaySetupCommand{}, requestParseUsageFailure
	}
	cmd.request.URL = address
	return cmd, requestParseReady
}

func (app *App) parseRelayURL(flags *flag.FlagSet, synopsis string, args []string) (string, requestParseOutcome) {
	positionals, err := command.ParseInterleaved(flags, args)
	if outcome := app.projectFlagParse(flags.Name(), flags, synopsis, err); outcome != requestParseReady {
		return "", outcome
	}
	if len(positionals) != 1 || positionals[0] == "" {
		app.writeCompleteLine("%s: exactly one relay URL is required", flags.Name())
		return "", requestParseUsageFailure
	}
	return positionals[0], requestParseReady
}

func (app *App) runRelaySetup(ctx context.Context, setup relaySetupCommand) (code int) {
	closeApp, err := app.ensureApplication(diagnostics.Sink{})
	if err != nil {
		return ExitFailure
	}
	defer app.closeCommandApplication(closeApp, &code)
	current, err := app.application.StartRelaySetup(ctx, setup.request)
	if err != nil {
		return app.writeRelaySetupFailure(err)
	}
	for observation := range current.Observations() {
		if event, ok := observation.Event.(engine.RelaySetupProgress); ok && event.Stage == "approval_required" {
			app.presentRelayApproval(ctx, event, setup.noBrowser)
		}
	}
	result, err := current.Wait(context.Background())
	if err != nil {
		return app.writeRelaySetupFailure(err)
	}
	if result.Err != nil {
		code := app.writeRelaySetupFailure(result.Err)
		// A concrete input error takes precedence over cancellation: retrying
		// the unchanged command would fail again.
		if code != ExitUsage && ctx.Err() != nil {
			app.writeInterruptedRelaySetupHint(result.Err)
		}
		return code
	}
	receipt := result.Value
	mode := relayconfig.Automatic
	if receipt.ConfiguredOnly {
		mode = relayconfig.Selected
	}
	app.writeCompleteLine("Relay saved: %s (%s)", receipt.RelayURL, relayEnabledLabel(receipt.Enabled))
	front := receipt.FrontURL
	if front == "" {
		var err error
		front, err = app.defaultFrontend()
		if err != nil {
			return app.writeRelaySetupFailure(err)
		}
	}
	app.writeCompleteLine("Relay mode: %s. Share website: %s", mode, front)
	if receipt.ConfiguredOnly && len(receipt.ActiveRelays) == 0 {
		app.writeCompleteLine("No saved relay is enabled, so shares cannot start in selected mode. Run %s or %s relay mode automatic.",
			relayActionCommand("enable", relayURLCommandArg(receipt.RelayURL, hostShellIsWindows())), command.Name)
	}
	if receipt.OfferedFrontend != "" && receipt.OfferedFrontend != front {
		if hint, ok := offeredFrontendHint(receipt.OfferedFrontend, hostShellIsWindows()); ok {
			app.writeCompleteLine("%s", hint)
		}
	}
	return ExitOK
}

func (app *App) presentRelayApproval(ctx context.Context, event engine.RelaySetupProgress, noBrowser bool) {
	if event.GuestAvailable {
		app.writeCompleteLine("For guest access, interrupt this command and run %s relay add --anonymous with the same relay address.", command.Name)
	}
	if event.ServiceLogin != nil {
		// Match Desktop: when both service-account sign-in and owner approval
		// are available, display the discovered login host and let the user
		// choose instead of auto-opening one destination.
		app.writeCompleteLine("Sign in with %s: %s", event.ServiceLogin.Host, event.ServiceLogin.URL)
		app.writeCompleteLine("Or pair as node owner: %s", event.VerificationURL)
		app.writeCompleteLine("Device code: %s", event.UserCode)
		return
	}
	app.writeCompleteLine("Approve this device: %s", event.VerificationURL)
	app.writeCompleteLine("Device code: %s", event.UserCode)
	if !noBrowser && app.openBrowser != nil {
		if err := app.openBrowser(ctx, event.VerificationURL); err != nil && ctx.Err() == nil {
			app.writeCompleteLine("Open the approval URL on another device and confirm the code.")
		}
	}
}

func (app *App) writeRelaySetupFailure(err error) int {
	app.writeCompleteLine("relay setup: %v", err)
	if errors.Is(err, relaysetup.ErrInvalidDeviceName) {
		app.writeCompleteLine("Choose another device name with --name.")
		return ExitUsage
	}
	if relayconfig.IsUsageError(err) {
		return ExitUsage
	}
	return ExitFailure
}

// relayCancelExitCode treats "nothing is pending" as a user error, like naming
// an --only path or a resume item that does not exist: the command named
// nothing to act on, and retrying it unchanged cannot succeed.
func relayCancelExitCode(err error) int {
	if errors.Is(err, relaysetup.ErrNoPendingSetup) || relayconfig.IsUsageError(err) {
		return ExitUsage
	}
	return ExitFailure
}

func relayActionCommand(action string, target shellArgument) string {
	return command.Name + " relay " + action + " " + string(target)
}

// offeredFrontendHint formats a remote-advertised receiver website as a
// copy-paste command and suppresses the hint when the value cannot be quoted
// safely for the host shell.
func offeredFrontendHint(offered string, windows bool) (string, bool) {
	target, ok := formatShellArgument(offered, windows)
	if !ok {
		return "", false
	}
	return "Use your receiver website: " + relayActionCommand("frontend", target), true
}

func (app *App) writeInterruptedRelaySetupHint(err error) {
	var failure *relaysetup.SetupError
	if !errors.As(err, &failure) {
		return
	}
	app.writeCompleteLine("%s", interruptedRelaySetupHint(failure.Recovery, hostShellIsWindows()))
}

func interruptedRelaySetupHint(recovery relaysetup.Recovery, windows bool) string {
	cancelCmd := relayActionCommand("cancel", relayURLCommandArg(recovery.RelayURL, windows))
	switch recovery.Action {
	case relaysetup.RecoveryRestart:
		return "No pending setup was recorded; run the same command to start again."
	case relaysetup.RecoveryContinue:
		return "Setup was saved. Run the same command to continue, or cancel it with: " + cancelCmd
	case relaysetup.RecoveryCancel:
		return "Run " + cancelCmd + " to cancel the saved setup, then run the same command again."
	case relaysetup.RecoveryRetryCancel:
		return "Cancellation is unfinished; run " + cancelCmd + " to finish it."
	case relaysetup.RecoveryBlocked:
		return "Finish the pending setup for " + recovery.RelayURL + ", or cancel it with: " + cancelCmd
	default:
		return "Setup state could not be confirmed."
	}
}

func openRelayBrowser(ctx context.Context, address string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		command = exec.CommandContext(ctx, "rundll32.exe", "url.dll,FileProtocolHandler", address)
	case "darwin":
		command = exec.CommandContext(ctx, "open", address)
	default:
		command = exec.CommandContext(ctx, "xdg-open", address)
	}
	if err := command.Run(); err != nil {
		return fmt.Errorf("open approval browser: %w", err)
	}
	return nil
}
