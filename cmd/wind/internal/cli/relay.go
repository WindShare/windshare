package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/term"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relayprofile"
	"github.com/windshare/windshare/engine/relaysetup"
)

// Relay synopses are the single source of truth shared between `wind relay`
// help and top-level `wind` usage so subcommands cannot drift out of sync.
const (
	relayAddSynopsis        = command.Name + " relay add <url> [--access-key <key> | --anonymous] [--name <device>] [--no-browser] [--trust-console <origin>]"
	relayOnboardSynopsis    = command.Name + " relay onboard <url> [--name <device>] [--no-browser] [--trust-console <origin>]"
	relayPreferenceSynopsis = command.Name + " relay list | mode <automatic|selected> | enable|disable|remove <url|ref> | confirm-previous <ref> | community <on|off> | frontend <url|default>"
	relayCancelSynopsis     = command.Name + " relay cancel <url|ref> | cleanup <url|ref>"
)

const relayUsage = "Usage:\n" +
	"  " + relayAddSynopsis + "\n" +
	"  " + relayOnboardSynopsis + "\n" +
	"  " + relayPreferenceSynopsis + "\n" +
	"  " + relayCancelSynopsis

func relaySetupHelpSynopsis(operation string) string {
	return "relay " + operation + " <url> [options]"
}

func (app *App) runRelay(ctx context.Context, args []string) int {
	return app.relayCommand().Execute(ctx, args).Int()
}

func (app *App) relayCommand() command.Node {
	setupAction := func(name string) command.Node {
		return command.Leaf(command.LeafSpec{
			Name: name,
			Run: func(ctx context.Context, args []string) command.ExitCode {
				request, outcome := app.parseRelaySetupRequest(name, args)
				if outcome != requestParseReady {
					return command.ExitCode(outcome.exitCode())
				}
				return command.ExitCode(app.runRelaySetup(ctx, request))
			},
			Help: func() { app.writeRelaySetupHelp(name) },
		})
	}
	preferenceAction := func(name string) command.Node {
		return command.Leaf(command.LeafSpec{
			Name: name,
			Run: func(ctx context.Context, args []string) command.ExitCode {
				return command.ExitCode(app.relayPreferences(ctx, append([]string{name}, args...)))
			},
		})
	}
	cleanupAction := func(name string, action func(*relaysetup.Service, context.Context, string) error, scope, success string) command.Node {
		label := "relay " + name
		synopsis := label + " <url|ref>\n" + scope
		return command.Leaf(command.LeafSpec{
			Name: name,
			Help: func() { command.WriteFlagHelp(app.stderrLines(), command.NewFlagSet(label), synopsis) },
			Run: func(ctx context.Context, args []string) command.ExitCode {
				target, outcome := app.parseRelayTarget(command.NewFlagSet(label), synopsis, "relay URL or reference", args)
				if outcome != requestParseReady {
					return command.ExitCode(outcome.exitCode())
				}
				// Cleanup needs only the local settings and the owning console.
				if err := action(relaysetup.New(app.engineConfig.RelaySetup), ctx, target); err != nil {
					app.writeCompleteLine("%s: %v", label, err)
					if errors.Is(err, relaysetup.ErrRevocationPending) {
						app.writeCleanupHint(target, err)
					}
					return command.ExitCode(relayCancelExitCode(err))
				}
				app.writeCompleteLine("%s", success)
				return command.ExitCode(ExitOK)
			},
		})
	}
	return command.Group(command.GroupSpec{
		Name:        "relay",
		UnknownNoun: "action",
		Output:      app.stderrLines(),
		Usage:       func() { app.stderrLines().WriteLines(relayUsage) },
		Subcommands: []command.Node{
			setupAction("add"),
			setupAction("onboard"),
			preferenceAction("list"),
			preferenceAction("mode"),
			preferenceAction("enable"),
			preferenceAction("disable"),
			preferenceAction("remove"),
			preferenceAction("confirm-previous"),
			preferenceAction("frontend"),
			preferenceAction("community"),
			cleanupAction("cancel", (*relaysetup.Service).Cancel,
				"A URL cancels the current pairing. Use the printed pair-… reference to cancel only that attempt.", "Pending relay setup cancelled."),
			cleanupAction("cleanup", (*relaysetup.Service).Cleanup,
				"A URL retries all pending revocations for that relay. Use revoke-… to retry one grant.", "Relay credential cleanup complete."),
		},
	})
}

type relaySetupCommand struct {
	request   engine.RelaySetupRequest
	noBrowser bool
}

func newRelaySetupFlagSet(operation string) (*command.FlagSet, *relaySetupCommand) {
	cmd := &relaySetupCommand{request: engine.RelaySetupRequest{Operation: relaysetup.AddProfile}}
	if operation == "onboard" {
		cmd.request.Operation = relaysetup.AuthorizeDevice
	}
	flags := command.NewFlagSet("relay " + operation)
	if operation == "add" {
		flags.BoolVar(&cmd.request.Anonymous, false, command.Option{Name: "anonymous", Usage: "use public guest access without pairing"})
		flags.StringVar(&cmd.request.AccessKey, "", command.Option{
			Name: "access-key", Placeholder: "key", Usage: "save this relay access key",
		})
	}
	flags.StringVar(&cmd.request.TrustedConsoleOrigin, "", command.Option{
		Name: "trust-console", Placeholder: "origin", Usage: "require this exact console origin for pairing, including retries",
	})
	hostname, _ := os.Hostname()
	flags.BoolVar(&cmd.noBrowser, false, command.Option{Name: "no-browser", Usage: "display the approval URL without opening a browser"})
	flags.StringVar(&cmd.request.DeviceName, relaysetup.DefaultDeviceName(hostname), command.Option{
		Name: "name", Placeholder: "device", Usage: "device name displayed for browser approval",
	})
	return flags, cmd
}

func (app *App) writeRelaySetupHelp(operation string) {
	flags, _ := newRelaySetupFlagSet(operation)
	command.WriteFlagHelp(app.stderrLines(), flags, relaySetupHelpSynopsis(operation))
}

func (app *App) parseRelaySetupRequest(operation string, args []string) (relaySetupCommand, requestParseOutcome) {
	flags, cmd := newRelaySetupFlagSet(operation)
	address, outcome := app.parseRelayTarget(flags, relaySetupHelpSynopsis(operation), "relay URL", args)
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
	if flags.WasSet("trust-console") {
		if cmd.request.Anonymous || cmd.request.AccessKey != "" {
			app.writeCompleteLine("--trust-console is only available for browser pairing.")
			return relaySetupCommand{}, requestParseUsageFailure
		}
		origin, err := relaysetup.ParseConsoleOrigin(cmd.request.TrustedConsoleOrigin)
		if err != nil {
			app.writeCompleteLine("--trust-console requires a public HTTPS or loopback origin.")
			return relaySetupCommand{}, requestParseUsageFailure
		}
		cmd.request.TrustedConsoleOrigin = origin
	}
	cmd.request.URL = address
	return *cmd, requestParseReady
}

func (app *App) parseRelayTarget(flags *command.FlagSet, synopsis, noun string, args []string) (string, requestParseOutcome) {
	positionals, err := command.ParseInterleaved(flags, args)
	if outcome := app.projectFlagParse(flags, synopsis, err); outcome != requestParseReady {
		return "", outcome
	}
	if len(positionals) != 1 || positionals[0] == "" {
		app.writeCompleteLine("%s: exactly one %s is required", flags.Name(), noun)
		return "", requestParseUsageFailure
	}
	return positionals[0], requestParseReady
}

func (app *App) runRelaySetup(ctx context.Context, setup relaySetupCommand) int {
	setup.request.ConfirmConsole = app.confirmRelayConsole
	presenter := app.newRelaySetupPresenter(ctx, setup.noBrowser)
	defer presenter.stop()
	// Standalone relay add/onboard runs relaysetup directly without starting a
	// transfer Engine or unsolicited built-in directory/community/frontend loops.
	receipt, setupErr := relaysetup.New(app.engineConfig.RelaySetup).Run(ctx, setup.request, presenter.handle)
	// Stop any still-blocked browser launcher and join its goroutine before
	// emitting community notices or final results so stderr writes stay ordered.
	presenter.stop()
	if setupErr == nil {
		app.deliverRelaySetupCommunityNotice(ctx)
	}
	if setupErr != nil {
		code := app.writeRelaySetupFailure(setupErr)
		if receipt.Revocations != relaysetup.RevocationClear && !errors.Is(setupErr, relaysetup.ErrRevocationPending) {
			app.writeDeferredCleanupHint(receipt)
		}
		// A concrete input error takes precedence over cancellation: retrying
		// the unchanged command would fail again.
		if code != ExitUsage {
			app.writeRelaySetupHint(ctx, setup.request.URL, setupErr)
		}
		return code
	}
	return app.writeRelaySetupReceipt(receipt)
}

type relaySetupPresenter struct {
	app             *App
	noBrowser       bool
	shownEnrollment string
	retrying        bool
	launchBrowser   func(target string)
	stopBrowser     func()
}

func (app *App) newRelaySetupPresenter(ctx context.Context, noBrowser bool) *relaySetupPresenter {
	browserCtx, cancelBrowser := context.WithCancel(ctx)
	var browserWG sync.WaitGroup
	return &relaySetupPresenter{
		app:       app,
		noBrowser: noBrowser,
		launchBrowser: func(target string) {
			// Launch the OS browser asynchronously so a blocking launcher (such as
			// xdg-open waiting on a newly spawned browser or a hung D-Bus call)
			// never delays /api/enrollments/claim polling.
			browserWG.Go(func() {
				if err := app.openBrowser(browserCtx, target); err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
					app.writeCompleteLine("Open the approval URL on another device and confirm the code.")
				}
			})
		},
		stopBrowser: func() {
			cancelBrowser()
			browserWG.Wait()
		},
	}
}

func (presenter *relaySetupPresenter) stop() {
	presenter.stopBrowser()
}

func (presenter *relaySetupPresenter) handle(event engine.RelaySetupProgress) {
	presenter.presentPollingTransition(event)
	if event.Approval == nil {
		return
	}
	// The account lookup can finish after the owner code was printed.
	if presenter.shownEnrollment == event.EnrollmentID {
		presenter.app.presentServiceLogin(event.Approval.ServiceLogin)
		return
	}
	presenter.app.presentRelayApproval(*event.Approval)
	presenter.shownEnrollment = event.EnrollmentID
	if !presenter.noBrowser && event.Approval.ServiceLogin == nil && presenter.app.openBrowser != nil {
		presenter.launchBrowser(event.Approval.VerificationURL)
	}
}

func (presenter *relaySetupPresenter) presentPollingTransition(event engine.RelaySetupProgress) {
	switch {
	case event.PollingChange == relaysetup.PollRetrying:
		presenter.retrying = true
		presenter.app.writeCompleteLine("Relay console temporarily unavailable. Retrying automatically…")
	case presenter.retrying && event.Stage == relaysetup.StageInstalling:
		presenter.retrying = false
		presenter.app.writeCompleteLine("Device approved. Saving relay access…")
	case event.PollingChange == relaysetup.PollRecovered:
		presenter.retrying = false
		presenter.app.writeCompleteLine("Relay console connection restored.")
	}
	switch event.ApprovalLimitNotice {
	case relaysetup.ApprovalNodeFull:
		presenter.app.writeCompleteLine("The relay was full. Free a credential slot and approve this code again. Still waiting for approval…")
	case relaysetup.ApprovalAccountFull:
		presenter.app.writeCompleteLine("This relay had no free account device slots. Ask the node owner to free one, then retry in your browser, or choose another relay. Still waiting for approval…")
	}
}

func (app *App) writeRelaySetupReceipt(receipt relaysetup.Result) int {
	mode := relayconfig.Automatic
	if receipt.ConfiguredOnly {
		mode = relayconfig.Selected
	}
	app.writeCompleteLine("Relay saved: %s", savedRelayLabel(receipt.RelayURL, receipt.Enabled))
	if receipt.Revocations != relaysetup.RevocationClear {
		app.writeDeferredCleanupHint(receipt)
	}
	front := receipt.FrontURL
	if front == "" {
		var err error
		front, err = app.defaultFrontend()
		if err != nil {
			return app.writeRelaySetupFailure(err)
		}
	}
	app.writeCompleteLine("Relay mode: %s. Share website: %s", mode, front)
	if receipt.ReservedSlots == relayprofile.MaximumEndpoints {
		app.writeCompleteLine("All relay slots are paused. Run %s relay list to review saved addresses before enabling this relay.", command.Name)
	} else if receipt.ConfiguredOnly && len(receipt.ActiveRelays) == 0 {
		app.writeCompleteLine("No saved relay is enabled, so shares cannot start in selected mode. Run %s or %s relay mode automatic.",
			relayActionCommand("enable", relayURLCommandArg(relayconfig.SavedRelayTarget(receipt.RelayURL), hostShellIsWindows())), command.Name)
	}
	if receipt.OfferedFrontend != "" && receipt.OfferedFrontend != front {
		if hint, ok := offeredFrontendHint(receipt.OfferedFrontend, hostShellIsWindows()); ok {
			app.writeCompleteLine("%s", hint)
		}
	}
	return ExitOK
}

type communityNoticeStore interface {
	TakeCommunityNotice(context.Context) (bool, error)
}

func (app *App) deliverRelaySetupCommunityNotice(ctx context.Context) {
	notices, ok := app.engineConfig.RelaySetup.Store.(communityNoticeStore)
	if !ok {
		return
	}
	if show, err := notices.TakeCommunityNotice(ctx); err == nil && show {
		app.writeCompleteLine(communityPausedMessage)
	}
}

func (app *App) confirmRelayConsole(ctx context.Context, prompt relaysetup.ConsoleConfirmation) error {
	app.writeCompleteLine("Relay: %s", prompt.RelayBaseURL)
	app.writeCompleteLine("Authorization website: %s", prompt.ConsoleOrigin)
	app.writeCompleteLine("Device name: %q", prompt.DeviceName)
	input, inOK := app.Stdin.(*os.File)
	output, outOK := app.Stderr.(*os.File)
	if !inOK || !outOK || !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(output.Fd())) {
		return fmt.Errorf("%w; verify the website, then retry with --trust-console %s", relaysetup.ErrConsoleConfirmation, prompt.ConsoleOrigin)
	}
	if err := app.stderrLines().WritePrompt(ctx, "Send this device name and remember the website after pairing? [y/N] "); err != nil {
		return err
	}
	const answerLimit = 32
	answer, err := commandinput.ReadLine(ctx, bufio.NewReader(io.LimitReader(input, answerLimit)))
	if err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return ctx.Err()
	default:
		return errors.New("console authorization cancelled")
	}
}

func (app *App) presentServiceLogin(login *relaysetup.ServiceLogin) {
	if login == nil {
		return
	}
	switch login.Status {
	case relaysetup.LoginChecking:
		app.writeCompleteLine("Checking account sign-in. If you own this node, you can pair your device now.")
	case relaysetup.LoginUnavailable:
		app.writeCompleteLine("Account sign-in is unavailable. If you own this node, you can still pair your device.")
	case relaysetup.LoginAvailable:
		app.writeCompleteLine("Sign in with %s: %s", login.Host, login.URL)
	}
}

func (app *App) presentRelayApproval(event relaysetup.DeviceApproval) {
	if event.ConnectAsGuest != nil {
		app.writeCompleteLine("For guest access, interrupt this command and run %s relay add --anonymous with the same relay address.", command.Name)
	}
	app.presentServiceLogin(event.ServiceLogin)
	if event.ServiceLogin != nil {
		app.writeCompleteLine("Pair as node owner: %s", event.VerificationURL)
	} else {
		app.writeCompleteLine("Approve this device: %s", event.VerificationURL)
	}
	app.writeCompleteLine("Device code: %s", event.UserCode)
}

func (app *App) writeRelaySetupFailure(err error) int {
	app.writeCompleteLine("relay setup: %v", err)
	if errors.Is(err, relaysetup.ErrConsoleMismatch) {
		app.writeCompleteLine("Verify the console address with the relay owner before changing --trust-console.")
	}
	if errors.Is(err, relaysetup.ErrInvalidDeviceName) {
		app.writeCompleteLine("Choose another device name with --name.")
		return ExitUsage
	}
	if relaysetup.IsUsageError(err) {
		return ExitUsage
	}
	return ExitFailure
}

// relayCancelExitCode treats "nothing is pending" as a user error, like naming
// an --only path or a resume item that does not exist: the command named
// nothing to act on, and retrying it unchanged cannot succeed.
func relayCancelExitCode(err error) int {
	if errors.Is(err, relaysetup.ErrNoPendingSetup) || relaysetup.IsUsageError(err) {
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

func (app *App) writeDeferredCleanupHint(receipt relaysetup.Result) {
	if len(receipt.RevocationRefs) == 1 {
		app.writeRevocationRetry(string(receipt.RevocationRefs[0]))
		return
	}
	app.writeCleanupHint(receipt.RelayURL, nil)
}

func (app *App) writeCleanupHint(address string, err error) {
	if pending, ok := errors.AsType[*relaysetup.PendingRevocation](err); ok {
		app.writeRevocationRetry(pending.RetryTarget)
		return
	}
	app.writeCompleteLine("Remote revocation is unconfirmed. Retry all pending revocations for this relay with %s", relayActionCommand("cleanup", relayURLCommandArg(address, hostShellIsWindows())))
}

func (app *App) writeRevocationRetry(target string) {
	app.writeCompleteLine("Remote revocation is unconfirmed. Retry with %s", relayActionCommand("cleanup", relayURLCommandArg(target, hostShellIsWindows())))
}

func (app *App) writeRelaySetupHint(ctx context.Context, address string, err error) {
	if pending, ok := errors.AsType[*relaysetup.InterruptedInstallation](err); ok {
		arg := relayURLCommandArg(address, hostShellIsWindows())
		cancel := relayActionCommand("cancel", relayURLCommandArg(pending.CancelTarget(), hostShellIsWindows()))
		switch pending.Options {
		case relaysetup.CanResume:
			if errors.Is(err, relaysetup.ErrInstallationPending) {
				app.writeCompleteLine("Resume with %s, or run %s to abandon this installation before switching access.", relayActionCommand("add", arg), cancel)
			} else {
				app.writeCompleteLine("Repeat the command to resume. To abandon this installation, run %s", cancel)
			}
		case relaysetup.CanReplace:
			app.writeCompleteLine("To switch access from the CLI, first abandon this pairing with %s", cancel)
		case relaysetup.CanOnlyAbandon, relaysetup.UnverifiedMount:
			app.writeCompleteLine("To discard the old pairing, run %s", cancel)
		}
		return
	}
	switch {
	case errors.Is(err, relaysetup.ErrRevocationPending):
		app.writeCleanupHint(address, err)
	case ctx.Err() == nil && relaysetup.SuggestAccessKey(err):
		app.writeCompleteLine("Retry the command, or use an existing key with relay add --access-key.")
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
		// CommandContext kills a running launcher with an exit/signal error rather
		// than ctx.Err(); surface cancellation so callers suppress fallback hints.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("open approval browser: %w", err)
	}
	return nil
}
