// Package accountcommand presents the engine's shared official-service account.
package accountcommand

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/engine/account"
	"golang.org/x/term"
)

var (
	jsonOption          = command.Option{Name: "json"}
	passwordStdinOption = command.Option{Name: "password-stdin"}
)

func Synopsis() string {
	return "  " + command.Name + " account status [" + jsonOption.Syntax() + "] | register | resume | refresh\n" +
		"  " + command.Name + " account login <username> | password <username> [" + passwordStdinOption.Syntax() + "]\n" +
		"  " + command.Name + " account email <address> | verify <code> | revoke <credential>"
}

func accountUsage() string { return "Usage:\n" + Synopsis() }

type usageError struct{ message string }

func (err usageError) Error() string { return err.message }

type Service interface {
	Snapshot() (account.Snapshot, <-chan struct{})
	RefreshOnce(context.Context) (account.RefreshOutcome, error)
	Register(context.Context) error
	ResumeRegistration(context.Context) error
	Login(context.Context, string, string) error
	SetPassword(context.Context, string, string, string) error
	RequestEmail(context.Context, string) (account.Operation, error)
	VerifyLatestEmailCode(context.Context, string) error
	RevokeCredential(context.Context, string, [16]byte) error
}

// Output keeps diagnostics best-effort. WritePrompt must complete the write
// before input starts and honor cancellation so terminal mode can be restored.
// A successful write to redirected stderr cannot guarantee visibility.
type Output interface {
	command.LineOutput
	WritePrompt(context.Context, string) error
}

type Runner struct {
	Service    Service
	Input      io.Reader
	Output     Output
	JSONOutput io.Writer
}

// Request is a validated account subcommand ready to execute against a Service.
type Request struct {
	action        string
	jsonOutput    bool
	value         string
	passwordStdin bool
	credential    [16]byte
}

// Command returns the account command node sharing execution dispatch and help
// routing. Arguments are parsed and help requests are answered before execute
// is invoked so callers can initialize the account service lazily.
func Command(
	output command.LineOutput,
	execute func(context.Context, Request) command.ExitCode,
) command.Node {
	run := func(ctx context.Context, request Request) command.ExitCode {
		if execute == nil {
			return command.ExitFailure
		}
		return execute(ctx, request)
	}
	action := func(
		name string,
		parse func(string, []string, command.LineOutput) (Request, command.ExitCode, bool),
	) command.Node {
		return command.Leaf(command.LeafSpec{
			Name: name,
			Run: func(ctx context.Context, args []string) command.ExitCode {
				request, code, ready := parse(name, args, output)
				if !ready {
					return code
				}
				return run(ctx, request)
			},
		})
	}
	return command.Group(command.GroupSpec{
		Name:        "account",
		UnknownNoun: "action",
		Output:      output,
		Usage:       func() { command.WriteLines(output, accountUsage()) },
		OnEmpty:     func(ctx context.Context) command.ExitCode { return run(ctx, Request{action: "status"}) },
		Subcommands: []command.Node{
			action("status", parseAccountStatus),
			action("register", parseAccountNoArgAction),
			action("resume", parseAccountNoArgAction),
			action("refresh", parseAccountNoArgAction),
			action("login", parseAccountPasswordAction),
			action("password", parseAccountPasswordAction),
			action("email", parseAccountSingleArgAction),
			action("verify", parseAccountSingleArgAction),
			action("revoke", parseAccountRevoke),
		},
	})
}

func parseAccountStatus(action string, rest []string, output command.LineOutput) (Request, command.ExitCode, bool) {
	var req Request
	req.action = action
	flags := command.NewFlagSet("account " + action)
	flags.BoolVar(&req.jsonOutput, false, jsonOption)
	if code, ok := projectAccountFlagParse(output, "account "+action, command.ParseNoPositionals(flags, rest)); !ok {
		return Request{}, code, false
	}
	return req, command.ExitOK, true
}

func parseAccountNoArgAction(action string, rest []string, output command.LineOutput) (Request, command.ExitCode, bool) {
	flags := command.NewFlagSet("account " + action)
	if code, ok := projectAccountFlagParse(output, "account "+action, command.ParseNoPositionals(flags, rest)); !ok {
		return Request{}, code, false
	}
	return Request{action: action}, command.ExitOK, true
}

func parseAccountPasswordAction(action string, rest []string, output command.LineOutput) (Request, command.ExitCode, bool) {
	var req Request
	req.action = action
	flags := command.NewFlagSet("account " + action)
	flags.BoolVar(&req.passwordStdin, false, passwordStdinOption)
	positionals, err := command.ParseInterleaved(flags, rest)
	if code, ok := projectAccountFlagParse(output, "account "+action, err); !ok {
		return Request{}, code, false
	}
	if len(positionals) != 1 || positionals[0] == "" {
		command.WriteLines(output, accountUsage())
		return Request{}, command.ExitUsage, false
	}
	req.value = positionals[0]
	return req, command.ExitOK, true
}

func parseAccountSingleArgAction(action string, rest []string, output command.LineOutput) (Request, command.ExitCode, bool) {
	flags := command.NewFlagSet("account " + action)
	positionals, err := command.ParseInterleaved(flags, rest)
	if code, ok := projectAccountFlagParse(output, "account "+action, err); !ok {
		return Request{}, code, false
	}
	if len(positionals) != 1 || positionals[0] == "" {
		command.WriteLines(output, accountUsage())
		return Request{}, command.ExitUsage, false
	}
	return Request{action: action, value: positionals[0]}, command.ExitOK, true
}

func parseAccountRevoke(action string, rest []string, output command.LineOutput) (Request, command.ExitCode, bool) {
	positionals, err := parseRevokePositionals(rest)
	if code, ok := projectAccountFlagParse(output, "account "+action, err); !ok {
		return Request{}, code, false
	}
	if len(positionals) != 1 || positionals[0] == "" {
		command.WriteLines(output, accountUsage())
		return Request{}, command.ExitUsage, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(positionals[0])
	if err != nil || len(raw) != 16 {
		command.WriteLines(output, "Account: invalid credential ID")
		return Request{}, command.ExitUsage, false
	}
	return Request{action: action, credential: [16]byte(raw)}, command.ExitOK, true
}

// parseRevokePositionals enforces revoke's option-free positional contract:
// Base64URL credential IDs can legitimately start with "-", so non-help tokens
// before "--" stay positional instead of failing as unknown options.
func parseRevokePositionals(args []string) ([]string, error) {
	positionals := make([]string, 0, len(args))
	for i, arg := range args {
		if arg == "--" {
			return append(positionals, args[i+1:]...), nil
		}
		if command.IsHelpFlag(arg) {
			return nil, command.ErrHelp
		}
		positionals = append(positionals, arg)
	}
	return positionals, nil
}

func projectAccountFlagParse(output command.LineOutput, label string, err error) (command.ExitCode, bool) {
	if err == nil {
		return command.ExitOK, true
	}
	if errors.Is(err, command.ErrHelp) {
		command.WriteLines(output, accountUsage())
		return command.ExitOK, false
	}
	command.WriteLinef(output, "%s: %v", label, err)
	return command.ParseExitCode(err), false
}

func (runner Runner) Run(ctx context.Context, args []string) command.ExitCode {
	return Command(runner.Output, runner.Execute).Execute(ctx, args)
}

func (runner Runner) Execute(ctx context.Context, request Request) command.ExitCode {
	if runner.Service == nil {
		runner.writeLines(account.ErrNotConfigured.Error())
		return command.ExitFailure
	}
	if request.action == "status" && request.jsonOutput {
		snapshot, _ := runner.Service.Snapshot()
		if err := command.WriteJSON(runner.JSONOutput, snapshot); err != nil {
			runner.writeLinef("account status: %v", err)
			return command.ExitFailure
		}
		return command.ExitOK
	}
	if err := runner.execute(ctx, request); err != nil {
		// A pipe that accepted the prompt may have filled while we waited for
		// input. Reporting cancellation synchronously could trap the CLI again.
		if ctx.Err() != nil {
			return command.ExitFailure
		}
		if usage, ok := errors.AsType[usageError](err); ok {
			runner.writeLines(usage.message)
			return command.ExitUsage
		}
		snapshot, _ := runner.Service.Snapshot()
		runner.writeLines("Account: " + failureMessage(err, snapshot))
		return command.ExitFailure
	}
	snapshot, _ := runner.Service.Snapshot()
	if request.action == "verify" {
		runner.writeLines("Account setup complete.")
	} else {
		runner.writeLines(Describe(snapshot))
	}
	if identity := IdentityLines(snapshot); len(identity) > 0 {
		runner.writeLines(identity...)
	}
	return command.ExitOK
}

func (runner Runner) writeLines(records ...string) {
	command.WriteLines(runner.Output, records...)
}

func (runner Runner) writeLinef(format string, args ...any) {
	command.WriteLinef(runner.Output, format, args...)
}

func (runner Runner) execute(ctx context.Context, request Request) error {
	switch request.action {
	case "register":
		return runner.register(ctx)
	case "resume":
		return runner.Service.ResumeRegistration(ctx)
	case "status":
		return nil
	case "refresh":
		return runner.refresh(ctx)
	case "login":
		password, err := runner.password(ctx, request.passwordStdin)
		if err != nil {
			return err
		}
		return runner.Service.Login(ctx, request.value, password)
	case "password":
		return runner.setPassword(ctx, request.value, request.passwordStdin)
	case "email":
		completed, err := runner.Service.RequestEmail(ctx, request.value)
		if err == nil && completed == account.CommandResume {
			runner.writeLines("Restored the original registration. No new verification email was sent.")
		}
		return err
	case "verify":
		return runner.Service.VerifyLatestEmailCode(ctx, request.value)
	case "revoke":
		return runner.revoke(ctx, request.credential)
	default:
		return usageError{message: accountUsage()}
	}
}

func (runner Runner) register(ctx context.Context) error {
	runner.writeLines("Creating your account…")
	done := make(chan error, 1)
	go func() { done <- runner.Service.Register(ctx) }()
	// A redirected terminal should get a few useful milestones, even on slow devices.
	const milestone = 100 // ten percent, in thousandths
	var previous uint16
	for {
		value, changed := runner.Service.Snapshot()
		if step := value.RegistrationPermille / milestone; value.State == account.Registering && step > previous {
			runner.writeLines(Describe(value))
			previous = step
		}
		select {
		case err := <-done:
			return err
		case <-changed:
		}
	}
}

func requireAccount(snapshot account.Snapshot) error {
	if snapshot.Selection == account.SelectionUnknown {
		return localMessage(Describe(snapshot))
	}
	if snapshot.Selection != account.Selected {
		return localMessage("account setup is still pending")
	}
	return nil
}

func (runner Runner) setPassword(ctx context.Context, username string, stdin bool) error {
	// Bind the update to the current account before password entry can block.
	snapshot, _ := runner.Service.Snapshot()
	if err := requireAccount(snapshot); err != nil {
		return err
	}
	password, err := runner.password(ctx, stdin)
	if err != nil {
		return err
	}
	return runner.Service.SetPassword(ctx, snapshot.Account, username, password)
}

func (runner Runner) revoke(ctx context.Context, credential [16]byte) error {
	snapshot, _ := runner.Service.Snapshot()
	if err := requireAccount(snapshot); err != nil {
		return err
	}
	return runner.Service.RevokeCredential(ctx, snapshot.Account, credential)
}

func (runner Runner) password(ctx context.Context, stdin bool) (string, error) {
	if stdin {
		if runner.Input == nil {
			return "", localMessage("standard input is unavailable")
		}
		text, err := commandinput.ReadLine(ctx, bufio.NewReader(io.LimitReader(runner.Input, 258)))
		if err != nil && !errors.Is(err, io.EOF) {
			return "", localMessage("could not read the password from standard input")
		}
		return strings.TrimRight(text, "\r\n"), nil
	}
	input, ok := runner.Input.(*os.File)
	if !ok || !term.IsTerminal(int(input.Fd())) {
		return "", usageError{message: "Account: use --password-stdin when input is redirected"}
	}
	if runner.Output == nil {
		return "", localMessage(command.ErrOutputUnavailable.Error())
	}
	secret, err := commandinput.ReadTerminalPassword(ctx, input, func() error {
		return runner.Output.WritePrompt(ctx, "Password:")
	})
	defer clear(secret)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", localMessage(err.Error())
	}
	return string(secret), nil
}
func (runner Runner) refresh(ctx context.Context) error {
	runner.writeLines(Describe(account.Snapshot{State: account.Refreshing}))
	outcome, err := runner.Service.RefreshOnce(ctx)
	if err != nil {
		return err
	}
	switch outcome {
	case account.RefreshSucceeded:
		return nil
	case account.RefreshNeedsRegistration:
		return localMessage(Describe(account.Snapshot{State: account.RegistrationRequired}))
	case account.RefreshNeedsEmail:
		return localMessage(recoveryMessages[account.RequestEmailCode])
	case account.RefreshNeedsEmailCode:
		return localMessage(recoveryMessages[account.EnterEmailCode])
	default:
		return localMessage("account refresh did not complete")
	}
}
