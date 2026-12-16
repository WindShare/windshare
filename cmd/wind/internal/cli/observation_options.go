package cli

import (
	"errors"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/internal/diaglog"
)

var (
	errObservationOptionsUnavailable = errors.New("observation options are unavailable")
	errTraceStandardOutput           = errors.New("trace output must be a file")
	errTraceTargetConflict           = errors.New("trace file and directory targets conflict")
)

// observationOptions belongs to the parsed command request. Keeping these
// values out of App prevents one invocation's verbose or trace policy from
// leaking into another invocation in in-process tests.
type observationOptions struct {
	verbose bool
	trace   observationTraceSelection
}

type observationTraceMode uint8

const (
	observationTraceUnset observationTraceMode = iota
	observationTraceExact
	observationTraceDirectory
)

// observationTraceSelection preserves one closed target from parsing through
// opening. Conflict is sticky so later repeated flags cannot erase the fact
// that both mutually exclusive spellings were supplied.
type observationTraceSelection struct {
	mode       observationTraceMode
	target     diaglog.Target
	targetErr  error
	conflicted bool
}

type observationTraceFlag struct {
	selection *observationTraceSelection
	mode      observationTraceMode
}

func (value observationTraceFlag) String() string { return "" }

func (value observationTraceFlag) Set(path string) error {
	if value.selection == nil {
		return errObservationOptionsUnavailable
	}
	value.selection.selectTarget(value.mode, path)
	return nil
}

func (selection *observationTraceSelection) selectTarget(mode observationTraceMode, path string) {
	if selection == nil {
		return
	}
	if selection.mode != observationTraceUnset && selection.mode != mode {
		selection.conflicted = true
		return
	}
	selection.mode = mode
	if path == "-" {
		selection.target = diaglog.Target{}
		selection.targetErr = errTraceStandardOutput
		return
	}
	var (
		target diaglog.Target
		err    error
	)
	switch mode {
	case observationTraceExact:
		target, err = diaglog.ExactFile(path)
	case observationTraceDirectory:
		target, err = diaglog.RunDirectory(path)
	default:
		err = diaglog.ErrInvalidTarget
	}
	selection.target = target
	selection.targetErr = err
}

func bindObservationOptions(flags *command.FlagSet, options *observationOptions) error {
	if flags == nil || options == nil {
		return errObservationOptionsUnavailable
	}
	flags.BoolVar(&options.verbose, false, command.Option{
		Name: "verbose", Aliases: []string{"v"}, Usage: "show diagnostic milestones",
	})
	flags.Var(observationTraceFlag{selection: &options.trace, mode: observationTraceExact}, command.Option{
		Name: "trace", Placeholder: "file", Usage: "write privacy-safe NDJSON trace to an exact new file",
	})
	flags.Var(observationTraceFlag{selection: &options.trace, mode: observationTraceDirectory}, command.Option{
		Name: "trace-dir", Placeholder: "directory",
		Usage: "write privacy-safe NDJSON trace to a generated file in this directory, creating it if needed",
	})
	return nil
}

func (options observationOptions) validate() error {
	if options.trace.conflicted {
		return errTraceTargetConflict
	}
	return options.trace.targetErr
}

func (options observationOptions) traceEnabled() bool {
	return options.trace.mode != observationTraceUnset
}

func (options observationOptions) traceTarget() (diaglog.Target, error) {
	if err := options.validate(); err != nil {
		return diaglog.Target{}, err
	}
	if !options.traceEnabled() {
		return diaglog.Target{}, diaglog.ErrInvalidTarget
	}
	return options.trace.target, nil
}

func (options observationOptions) traceDirectoryMode() bool {
	return options.trace.mode == observationTraceDirectory
}

func observationOptionDiagnostic(err error) string {
	switch {
	case errors.Is(err, errTraceTargetConflict):
		return "--trace and --trace-dir cannot be used together"
	case errors.Is(err, errTraceStandardOutput):
		return "trace output must be a file"
	default:
		return "trace target is invalid"
	}
}
