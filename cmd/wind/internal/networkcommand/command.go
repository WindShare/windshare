// Package networkcommand owns explicit setup and read-only network diagnostics.
// It has no transfer engine authority: changing a host rule cannot change a task's
// selected connectivity mode or its retry behavior.
package networkcommand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/engine/networkdoctor"
	"github.com/windshare/windshare/internal/firewall"
	"github.com/windshare/windshare/internal/platformsetup"
)

type SetupService interface {
	Setup(context.Context, platformsetup.RuleAction, bool) (platformsetup.Operation, platformsetup.Report)
	Skip() error
	// SupportsSetup reports whether this host can apply executable firewall
	// rules. Explicit setup prints the Windows consent preamble only when true.
	SupportsSetup() bool
}

type Runner struct {
	Setup           SetupService
	InspectRules    func(context.Context) *platformsetup.Report
	InspectManagers func(context.Context) []firewall.Manager
	Diagnose        func(context.Context, bool) networkdoctor.Report
	Output          command.LineOutput
	JSONOutput      io.Writer
	Interactive     func() bool
}

var (
	probeOption          = command.Option{Name: "probe"}
	redactOption         = command.Option{Name: "redact"}
	jsonOption           = command.Option{Name: "json"}
	skipOption           = command.Option{Name: "skip"}
	removeOption         = command.Option{Name: "remove"}
	nonInteractiveOption = command.Option{Name: "non-interactive"}
)

func DoctorSynopsis() string {
	return command.Name + " doctor network [" + probeOption.Syntax() + "] [" + redactOption.Syntax() + "] [" + jsonOption.Syntax() + "]"
}

func SetupSynopsis() string {
	return command.Name + " setup network [" + skipOption.Syntax() + "|" + removeOption.Syntax() +
		"] [" + nonInteractiveOption.Syntax() + "] [" + jsonOption.Syntax() + "]"
}

func networkUsage(cmd string) string {
	switch cmd {
	case "doctor":
		return "Usage: " + DoctorSynopsis()
	case "setup":
		return "Usage: " + SetupSynopsis()
	default:
		return "Usage:\n  " + DoctorSynopsis() + "\n  " + SetupSynopsis()
	}
}

// DoctorCommand returns the doctor command node sharing execution dispatch and
// help routing without inspecting host firewall state on help requests.
func (runner Runner) DoctorCommand() command.Node {
	return runner.command("doctor")
}

// SetupCommand returns the setup command node sharing execution dispatch and
// help routing without mutating host firewall state on help requests.
func (runner Runner) SetupCommand() command.Node {
	return runner.command("setup")
}

func (runner Runner) command(cmd string) command.Node {
	return command.Group(command.GroupSpec{
		Name:        cmd,
		UnknownNoun: "target",
		Output:      runner.Output,
		Usage:       func() { runner.writeUsage(cmd) },
		Subcommands: []command.Node{
			command.Leaf(command.LeafSpec{
				Name: "network",
				Run: func(ctx context.Context, args []string) command.ExitCode {
					return runner.runNetworkTarget(ctx, cmd, args)
				},
			}),
		},
	})
}

func (runner Runner) Run(ctx context.Context, cmd string, args []string) command.ExitCode {
	switch cmd {
	case "doctor":
		return runner.DoctorCommand().Execute(ctx, args)
	case "setup":
		return runner.SetupCommand().Execute(ctx, args)
	default:
		return runner.reportParseError(cmd, networkParseError{
			label: command.Name,
			cause: fmt.Errorf("unknown command %q", command.RedactCommandToken(cmd)),
		})
	}
}

func (runner Runner) runNetworkTarget(ctx context.Context, cmd string, args []string) command.ExitCode {
	options, err := parseNetworkTargetArgs(cmd, args)
	if err != nil {
		return runner.reportParseError(cmd, err)
	}
	// Fail before inspecting or mutating host state when a caller requested JSON
	// without wiring a primary output stream.
	if options.jsonOutput && runner.JSONOutput == nil {
		runner.writeLine("%s network: %v", cmd, command.ErrOutputUnavailable)
		return command.ExitFailure
	}
	if cmd == "doctor" {
		return runner.runDoctor(ctx, options)
	}
	if runner.Setup == nil {
		runner.Setup = platformsetup.New()
	}
	if options.skip {
		return runner.runSkip(cmd, options.jsonOutput)
	}
	return runner.runSetup(ctx, cmd, options)
}

func (runner Runner) runSkip(cmd string, jsonOutput bool) command.ExitCode {
	if err := runner.Setup.Skip(); err != nil {
		runner.writeLine("Network preference: %v", err)
		return command.ExitFailure
	}
	if !jsonOutput {
		runner.writeLine("Network setup reminders disabled.")
		return command.ExitOK
	}
	if err := command.WriteJSON(runner.JSONOutput, jsonSkipChoice{Choice: "skip"}); err != nil {
		runner.writeLine("%s network: %v", cmd, err)
		return command.ExitFailure
	}
	return command.ExitOK
}

func (runner Runner) runSetup(ctx context.Context, cmd string, options networkOptions) command.ExitCode {
	action := platformsetup.RestoreRules
	if options.remove {
		action = platformsetup.RemoveRules
	}
	// Explicit setup is the authorization to request UAC. Scope is printed before
	// Windows asks for consent, and redirected/CI execution never opens a prompt.
	// Unsupported platforms cannot apply rules, so the Windows-specific consent
	// text would only confuse the later OperationUnsupported result.
	if !options.jsonOutput && runner.Setup.SupportsSetup() {
		if options.remove {
			runner.writeLine("Remove this executable's WindShare firewall rules.")
		} else {
			runner.writeLine("Restore this executable's WindShare rules, replacing any custom restrictions.")
			runner.writeLine("Allow inbound UDP/TCP for this executable on domain, private, and public networks (all ports and remote addresses).")
		}
	}
	// Elevation depends on the host's raw terminal handles, not its line sink.
	allowElevation := !options.noninteractive && !options.jsonOutput && runner.Interactive != nil && runner.Interactive()
	operation, report := runner.Setup.Setup(ctx, action, allowElevation)
	if err := runner.report(cmd, report, &operation, options.jsonOutput); err != nil {
		return command.ExitFailure
	}
	if !operation.Succeeded() || report.PreferenceError != "" {
		return command.ExitFailure
	}
	return command.ExitOK
}

type networkOptions struct{ probe, redact, skip, remove, noninteractive, jsonOutput bool }

type networkParseError struct {
	label string
	cause error
}

func (err networkParseError) Error() string {
	if err.cause == nil {
		return "network usage"
	}
	if err.label == "" {
		return err.cause.Error()
	}
	return err.label + ": " + err.cause.Error()
}

func (err networkParseError) Unwrap() error { return err.cause }

func (runner Runner) writeUsage(cmd string) {
	command.WriteLines(runner.Output, networkUsage(cmd))
	if cmd == "doctor" {
		runner.writeLine("%s", DoctorHelp)
	}
}

func (runner Runner) reportParseError(cmd string, err error) command.ExitCode {
	if errors.Is(err, command.ErrHelp) {
		runner.writeUsage(cmd)
		return command.ExitOK
	}
	if parsed, ok := errors.AsType[networkParseError](err); ok {
		if parsed.cause != nil {
			runner.writeLine("%s", parsed.Error())
		}
	} else {
		runner.writeLine("%s: %v", cmd, err)
	}
	runner.writeLine("%s", networkUsage(cmd))
	return command.ParseExitCode(err)
}

func parseNetworkTargetArgs(cmd string, args []string) (networkOptions, error) {
	var options networkOptions
	label := cmd + " network"
	flags := command.NewFlagSet(label)
	flags.BoolVar(&options.jsonOutput, false, jsonOption)
	if cmd == "doctor" {
		flags.BoolVar(&options.probe, false, probeOption)
		flags.BoolVar(&options.redact, false, redactOption)
	}
	if cmd == "setup" {
		flags.BoolVar(&options.skip, false, skipOption)
		flags.BoolVar(&options.remove, false, removeOption)
		flags.BoolVar(&options.noninteractive, false, nonInteractiveOption)
	}
	if err := command.ParseNoPositionals(flags, args); err != nil {
		if errors.Is(err, command.ErrHelp) {
			return options, command.ErrHelp
		}
		return options, networkParseError{label: label, cause: err}
	}
	if options.skip && options.remove {
		return options, networkParseError{
			label: label,
			cause: errors.New("--skip and --remove cannot be used together"),
		}
	}
	return options, nil
}

func IsInteractive(input io.Reader, output io.Writer) bool {
	if value := strings.ToLower(os.Getenv("CI")); value != "" && value != "false" && value != "0" {
		return false
	}
	in, inputOK := input.(interface{ Fd() uintptr })
	out, outputOK := output.(interface{ Fd() uintptr })
	return inputOK && outputOK && term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd()))
}

func (runner Runner) report(cmd string, report platformsetup.Report, operation *platformsetup.Operation, jsonOutput bool) error {
	if jsonOutput {
		if err := command.WriteJSON(runner.JSONOutput, newJSONReport(report, operation)); err != nil {
			runner.writeLine("%s network: %v", cmd, err)
			return err
		}
		return nil
	}
	if operation != nil {
		runner.writeLine("Rule operation: %s%s", operation.State, parenthesized(operation.Detail))
	}
	runner.displayRules(report)
	return nil
}

func (runner Runner) displayRules(report platformsetup.Report) {
	runner.writeLine("Executable: %s\nSetup choice: %s\nConfigured executable: %s\nScope: %s\nGlobal rules: not evaluated", report.Executable, report.Preference.Choice, report.Preference.Executable, platformsetup.InspectionScope)
	if report.PreferenceError != "" {
		runner.writeLine("Preference: unknown (%s)", report.PreferenceError)
	}
	if report.InspectionError != "" {
		runner.writeLine("Inspection: unknown (%s)", report.InspectionError)
	}
	for _, finding := range report.Findings {
		runner.writeLine("%s", formatFindingLine(finding))
		for _, rule := range finding.Rules {
			runner.writeLine("  %s: %s%s", rule.Name, rule.Action, parenthesized(rule.Restrictions))
		}
	}
	if report.SuggestSetup() {
		runner.writeLine("Configure: %s setup network", command.Name)
	}
}

func (runner Runner) writeLine(format string, args ...any) {
	command.WriteLinef(runner.Output, format, args...)
}

func parenthesized(detail string) string {
	if detail == "" {
		return ""
	}
	return " (" + detail + ")"
}

// formatFindingLine omits an empty interface so unsupported-platform findings
// read as "UDP: unknown (unsupported-platform)" instead of a leading space.
func formatFindingLine(finding platformsetup.Finding) string {
	parts := make([]string, 0, 5)
	if finding.Network.Interface != "" {
		parts = append(parts, finding.Network.Interface, finding.Network.Profile.String())
	} else if finding.Network.Profile != platformsetup.UnknownProfile {
		parts = append(parts, finding.Network.Profile.String())
	}
	parts = append(parts, finding.Protocol.String()+":", finding.Status.String(), "("+finding.Reason.String()+")")
	return strings.Join(parts, " ")
}
