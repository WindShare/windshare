// Package configcommand imports persistent frontend and relay choices.
package configcommand

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/engine/relayconfig"
)

var (
	verboseOption  = command.Option{Name: "verbose", Aliases: []string{"v"}}
	frontURLOption = command.Option{Name: "front-url", Placeholder: "url"}
)

func Synopsis() string {
	return command.Name + " config import <file|-> [" + frontURLOption.Syntax() + "] [" + verboseOption.Syntax() + "]"
}

func importUsage() string {
	return "Usage: " + Synopsis() + "\n" +
		"  Replace sharing defaults; --front-url saves the website address; '-' reads JSON from stdin.\n"
}

// Runner keeps the destination authority injected so embedded callers cannot
// accidentally modify the developer's personal configuration.
type Runner struct {
	Input        io.Reader
	Output       command.LineOutput
	TraceHandler slog.Handler
	Save         func(relayconfig.Config) error
}

// Command returns the config command node sharing execution dispatch and help
// routing without touching input streams or saved storage on help requests.
func (runner Runner) Command() command.Node {
	return command.Group(command.GroupSpec{
		Name:        "config",
		UnknownNoun: "action",
		Output:      runner.Output,
		Usage:       func() { command.WriteLines(runner.Output, importUsage()) },
		Subcommands: []command.Node{
			command.Leaf(command.LeafSpec{Name: "import", Run: runner.runImport}),
		},
	})
}

func (runner Runner) Run(ctx context.Context, args []string) command.ExitCode {
	return runner.Command().Execute(ctx, args)
}

func (runner Runner) runImport(ctx context.Context, args []string) command.ExitCode {
	request, err := parseImport(args)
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
	decoded, err := commandinput.Read(ctx, func() (relayconfig.DecodeResult, error) {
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
		decoded.Config.FrontURL = request.frontURL
	}
	config := decoded.Config
	if len(decoded.AmbiguousSelectionIndices) > 0 {
		log = log.With("ambiguous_selection_count", len(decoded.AmbiguousSelectionIndices))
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
	err = runner.Save(config)
	switch {
	case err == nil:
		log.Info("committed", "candidate_count", len(config.Profiles), "frontend_configured", config.FrontURL != "")
		runner.writeLine("Saved sharing configuration with %d relay candidate(s).", len(config.Profiles))
		if config.FrontURL == "" {
			runner.writeLine("Sharing uses the built-in receiver website.")
		} else {
			runner.writeLine("Frontend: %s. Future shares use these defaults.", config.FrontURL)
		}
	case errors.Is(err, relayconfig.ErrCommitPending):
		// Re-importing creates a new approval revision. Scripts must not retry
		// a configuration that is already active.
		log.Warn("committed", "recovery_pending", true, "candidate_count", len(config.Profiles))
		runner.writeLine("%s", relayconfig.FormatSaveError(err))
	case errors.Is(err, relayconfig.ErrCommitUnknown):
		log.Warn("commit_unknown", "stage", "save")
		runner.writeLine("config import: %s", relayconfig.FormatSaveError(err))
		return command.ExitFailure
	default:
		return runner.reportSaveError(log, err)
	}
	runner.reportSkippedSelections(decoded)
	return command.ExitOK
}

func (runner Runner) reportSkippedSelections(decoded relayconfig.DecodeResult) {
	indices := decoded.AmbiguousSelectionIndices
	if len(indices) == 0 {
		return
	}
	fields := make([]string, len(indices))
	for i, index := range indices {
		fields[i] = fmt.Sprintf("active_relays[%d]", index)
	}
	if len(fields) == 1 {
		runner.writeLine("Warning: Skipped 1 relay selection from the input (%s) due to an ambiguous path.", fields[0])
	} else {
		runner.writeLine("Warning: Skipped %d relay selections from the input (%s) due to ambiguous paths.", len(fields), strings.Join(fields, ", "))
	}
	if decoded.Config.ConfiguredOnly && len(decoded.Config.ActiveRelays) == 0 {
		runner.writeLine("No relay is enabled, so shares cannot start with the saved defaults.")
	}
	runner.writeLine("Run %s relay list to review your settings.", command.Name)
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
	runner.writeLine("This import did not change your sharing configuration.")
	return command.ExitFailure
}

func (runner Runner) reportParseError(err error) command.ExitCode {
	if errors.Is(err, command.ErrHelp) {
		runner.writeLine("%s", importUsage())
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
		runner.writeLine("%s", importUsage())
	}
	return command.ParseExitCode(err)
}

func (runner Runner) writeLine(format string, args ...any) {
	command.WriteLinef(runner.Output, format, args...)
}

func (runner Runner) read(source string) (relayconfig.DecodeResult, error) {
	if source == "-" {
		if runner.Input == nil {
			return relayconfig.DecodeResult{}, io.ErrUnexpectedEOF
		}
		return relayconfig.DecodeWithReport(runner.Input)
	}
	file, err := os.Open(source)
	if err != nil {
		return relayconfig.DecodeResult{}, err
	}
	decoded, decodeErr := relayconfig.DecodeWithReport(file)
	// Close the source before replacement so importing the saved file itself
	// also works on hosts that deny renaming an open destination.
	return decoded, errors.Join(decodeErr, file.Close())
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

func parseImport(args []string) (importRequest, error) {
	var request importRequest
	flags := command.NewFlagSet("config import")
	flags.BoolVar(&request.verbose, false, verboseOption)
	flags.StringVar(&request.frontURL, "", frontURLOption)
	paths, err := command.ParseInterleaved(flags, args)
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
	if flags.WasSet(frontURLOption.Name) {
		if err := relayconfig.ValidateFrontURL(request.frontURL); err != nil {
			return importRequest{}, configParseError{label: "config import", cause: err}
		}
	}
	request.source = paths[0]
	return request, nil
}
