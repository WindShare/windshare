// Package configcommand imports persistent frontend and relay choices.
package configcommand

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/engine/relayconfig"
)

// Synopsis is the single source of truth for config command lines shared
// between configcommand.Usage and top-level wind usage.
const Synopsis = command.Name + " config import <file|-> [--front-url <url>] [-v|--verbose]"

const Usage = "Usage: " + Synopsis + "\n" +
	"  Replace sharing defaults; --front-url saves the website address; '-' reads JSON from stdin.\n"

// Runner keeps the destination authority injected so embedded callers cannot
// accidentally modify the developer's personal configuration.
type Runner struct {
	Input        io.Reader
	Output       command.LineOutput
	TraceHandler slog.Handler
	Save         func(relayconfig.Config) error
}

func (runner Runner) Run(ctx context.Context, args []string) command.ExitCode {
	if len(args) > 0 && args[0] == "help" {
		return Help(command.HelpArgs{Args: args[1:]}, runner.Output)
	}
	request, err := parse(args)
	if err != nil {
		return runner.reportParseError(err)
	}
	traceHandler := slog.DiscardHandler
	if request.verbose && runner.TraceHandler != nil {
		traceHandler = runner.TraceHandler
	}
	sourceKind := "file"
	if request.source == "-" {
		sourceKind = "stdin"
	}
	log := slog.New(traceHandler).With(
		"operation", "config_import", "operation_id", rand.Text(), "source", sourceKind)
	log.Info("started")
	if err := ctx.Err(); err != nil {
		log.Info("failed", "stage", "read", "reason", "cancelled")
		runner.writeLine("config import: cancelled; saved configuration was not changed")
		return command.ExitFailure
	}
	config, err := commandinput.Read(ctx, func() (relayconfig.Config, error) {
		return runner.read(request.source)
	})
	if ctx.Err() != nil {
		log.Info("failed", "stage", "read", "reason", "cancelled")
		runner.writeLine("config import: cancelled; saved configuration was not changed")
		return command.ExitFailure
	}
	if err != nil {
		return runner.reportReadError(log, err)
	}
	if request.frontURL != "" {
		config.FrontURL = request.frontURL
	}
	log.Info("validated", "candidate_count", len(config.Profiles), "front_url", config.FrontURL, "frontend_override", request.frontURL != "")
	if ctx.Err() != nil {
		log.Info("failed", "stage", "save", "reason", "cancelled")
		runner.writeLine("config import: cancelled; saved configuration was not changed")
		return command.ExitFailure
	}
	if runner.Save == nil {
		log.Info("failed", "stage", "save", "reason", "destination_unavailable")
		runner.writeLine("config import: configuration storage is unavailable")
		return command.ExitFailure
	}
	if err := runner.Save(config); err != nil {
		return runner.reportSaveError(log, err)
	}
	log.Info("committed", "candidate_count", len(config.Profiles), "frontend_configured", config.FrontURL != "")
	runner.writeLine("Saved sharing configuration with %d relay candidate(s).", len(config.Profiles))
	if config.FrontURL == "" {
		runner.writeLine("Sharing uses the built-in receiver website.")
	} else {
		runner.writeLine("Frontend: %s. Future shares use these defaults.", config.FrontURL)
	}
	return command.ExitOK
}

func (runner Runner) reportReadError(log *slog.Logger, err error) command.ExitCode {
	switch {
	case errors.Is(err, relayconfig.ErrFrontURL):
		message := relayconfig.SafeValidationMessage(err)
		log.Info("failed", "stage", "validate", "reason", "invalid_frontend", "error", message)
		runner.writeLine("config import: %s", message)
		return command.ExitUsage
	// Name the member: common JSON checkers accept repetitions silently.
	case errors.Is(err, relayconfig.ErrRepeatedMember):
		message := relayconfig.SafeValidationMessage(err)
		log.Info("failed", "stage", "validate", "reason", "repeated_member", "error", message)
		runner.writeLine("config import: %s", message)
		return command.ExitUsage
	case errors.Is(err, relayconfig.ErrRelayURL):
		message := relayconfig.SafeValidationMessage(err)
		log.Info("failed", "stage", "validate", "reason", "invalid_relay", "error", message)
		runner.writeLine("config import: %s", message)
		return command.ExitUsage
	case errors.Is(err, relayconfig.ErrConfig):
		log.Info("failed", "stage", "validate", "reason", "invalid_configuration")
		if diagnostic, ok := relayconfig.ValidationDiagnostic(err); ok {
			runner.writeLine("config import: %s", diagnostic)
			return command.ExitUsage
		}
		runner.writeLine("config import: invalid sharing configuration. Provide a profiles array with up to %d entries. Optional fields include active_relays selected from those profiles, an HTTP(S) front_url, and up to %d turn_services.", relayconfig.MaximumProfiles, relayconfig.MaxTURNServices)
		return command.ExitUsage
	default:
		log.Info("failed", "stage", "read", "reason", "source_unreadable")
		runner.writeLine("config import: cannot read the input file or stdin; saved configuration was not changed")
		return command.ExitFailure
	}
}

func (runner Runner) reportSaveError(log *slog.Logger, err error) command.ExitCode {
	if errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) {
		log.Info("failed", "stage", "save", "reason", "empty_config_path")
		runner.writeLine("config import: %s", relayconfig.ErrEmptyConfigFileEnv)
		return command.ExitUsage
	}
	if _, isConfigErr := errors.AsType[*relayconfig.ConfigError](err); !isConfigErr {
		if diagnostic, ok := relayconfig.ValidationDiagnostic(err); ok {
			log.Info("failed", "stage", "save", "reason", "invalid_configuration")
			runner.writeLine("config import: %s", diagnostic)
			return command.ExitUsage
		}
	}
	usage := relayconfig.IsUsageError(err)
	reason := "write_failed"
	if usage {
		reason = "invalid_configuration"
	}
	log.Info("failed", "stage", "save", "reason", reason)
	runner.writeLine("config import: %s", relayconfig.FormatSaveError(err))
	if usage {
		return command.ExitUsage
	}
	return command.ExitFailure
}

func (runner Runner) reportParseError(err error) command.ExitCode {
	if errors.Is(err, command.ErrHelp) {
		runner.writeLine("%s", Usage)
		return command.ExitOK
	}
	parsed, ok := errors.AsType[configParseError](err)
	if !ok {
		runner.writeLine("config import: %v", err)
		return command.ParseExitCode(err)
	}
	if parsed.cause != nil {
		runner.writeLine("%s", parsed.Error())
	}
	if parsed.showUsage {
		runner.writeLine("%s", Usage)
	}
	return command.ParseExitCode(err)
}

func (runner Runner) writeLine(format string, args ...any) {
	command.WriteLinef(runner.Output, format, args...)
}

func (runner Runner) read(source string) (relayconfig.Config, error) {
	if source == "-" {
		if runner.Input == nil {
			return relayconfig.Config{}, io.ErrUnexpectedEOF
		}
		return relayconfig.Decode(runner.Input)
	}
	file, err := os.Open(source)
	if err != nil {
		return relayconfig.Config{}, err
	}
	candidates, decodeErr := relayconfig.Decode(file)
	// Close the source before replacement so importing the saved file itself
	// also works on hosts that deny renaming an open destination.
	return candidates, errors.Join(decodeErr, file.Close())
}

type importRequest struct {
	source   string
	verbose  bool
	frontURL string
}

type configParseError struct {
	label     string
	cause     error
	showUsage bool
}

func (err configParseError) Error() string {
	if err.cause == nil {
		return "config usage"
	}
	if err.label == "" {
		return err.cause.Error()
	}
	return err.label + ": " + err.cause.Error()
}

func (err configParseError) Unwrap() error { return err.cause }

func parse(args []string) (importRequest, error) {
	if len(args) == 0 {
		return importRequest{}, configParseError{showUsage: true}
	}
	if command.IsHelpFlag(args[0]) {
		return importRequest{}, command.ErrHelp
	}
	if !isConfigAction(args[0]) {
		return importRequest{}, configParseError{
			label:     "config",
			cause:     fmt.Errorf("unknown action %q", command.RedactCommandToken(args[0])),
			showUsage: true,
		}
	}
	var request importRequest
	flags := command.NewFlagSet("config import")
	flags.BoolVar(&request.verbose, "v", false, "emit structured import diagnostics")
	flags.BoolVar(&request.verbose, "verbose", false, "emit structured import diagnostics")
	flags.StringVar(&request.frontURL, "front-url", "", "save this frontend base URL for future shares")
	paths, err := command.ParseInterleaved(flags, args[1:])
	if err != nil {
		if errors.Is(err, command.ErrHelp) {
			return importRequest{}, command.ErrHelp
		}
		return importRequest{}, configParseError{label: "config import", cause: err}
	}
	if len(paths) != 1 || paths[0] == "" {
		return importRequest{}, configParseError{showUsage: true}
	}
	// Validate after flag parsing so --front-url preserves relayconfig.ErrFrontURL
	// while omitting the flag stays valid.
	var frontErr error
	flags.Visit(func(option *flag.Flag) {
		if option.Name == "front-url" {
			frontErr = relayconfig.ValidateFrontURL(request.frontURL)
		}
	})
	if frontErr != nil {
		return importRequest{}, configParseError{label: "config import", cause: frontErr}
	}
	request.source = paths[0]
	return request, nil
}

// Help answers "wind config help [action]" and "wind help config [action]"
// without touching input streams or saved configuration storage.
func Help(args command.HelpArgs, output command.LineOutput) command.ExitCode {
	return command.HelpGroup{
		Label:     "config help",
		WriteSelf: func() { command.WriteLines(output, Usage) },
		Lookup: func(topic string) (command.HelpTarget, bool) {
			return command.HelpTarget{}, isConfigAction(topic)
		},
		Unknown: func(topic string) {
			command.WriteLinef(output, "config: unknown action %q", command.RedactCommandToken(topic))
			command.WriteLines(output, Usage)
		},
		WriteError: func(message string) {
			command.WriteLines(output, message)
		},
	}.Resolve(args)
}

func isConfigAction(action string) bool {
	return action == "import"
}
