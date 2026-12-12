package cli

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/cmd/wind/internal/networkcommand"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
)

type receiveCommand string

const (
	receiveGet                    receiveCommand = "get"
	receiveResumeRetry            receiveCommand = "resume retry"
	defaultReceiveOutputDirectory                = "."
)

type receiveRequest struct {
	admission    engine.ReceiveOutputAdmission
	operationID  receivecontract.OperationID
	outDir       string
	selection    receiveSelection
	link         link.Link
	connectivity engine.ConnectivityPolicy
	observation  observationOptions
	waitTimeout  time.Duration
}

func (a *App) runGet(ctx context.Context, args []string) int {
	return a.runReceive(ctx, receiveGet, args)
}

func (a *App) runReceive(ctx context.Context, command receiveCommand, args []string) int {
	request, parsed := a.parseReceiveRequest(ctx, command, args)
	if parsed != requestParseReady {
		return parsed.exitCode()
	}
	runtimeCommand := commandGet
	if command == receiveResumeRetry {
		runtimeCommand = commandResumeRetry
	}
	runtime, err := a.newCommandRuntime(runtimeCommand, request.observation)
	if err != nil {
		if !errors.Is(err, errUserTraceOpen) {
			a.writeCompleteLine("%s: command observation could not start", command)
		}
		return ExitFailure
	}
	defer runtime.Close()
	closeApp, err := a.ensureApplication(runtime.diagnosticSink())
	if err != nil {
		runtime.StageCommandFailure(ExitFailure, classifyFailure(err))
		return ExitFailure
	}
	closeEngine := a.newObservedApplicationClose(closeApp)
	defer func() { _ = closeEngine.Close() }()
	destination, err := filepath.Abs(request.outDir)
	if err != nil {
		runtime.StageCommandFailure(ExitFailure, classifyFailure(err))
		return ExitFailure
	}
	factory := a.getOutputFactory
	if factory == nil {
		// resume retry only reopens an existing directory and must never create
		// an empty orphan directory on a mistyped -o path.
		factory = filesystem.FilesystemOutput{
			RootPath:   destination,
			CreateRoot: request.admission != engine.ReceiveResumeExisting,
		}
	}
	pause := a.interactiveReceivePause()
	task, err := a.application.StartReceive(ctx, engine.ReceiveRequest{
		Admission:    request.admission,
		OperationID:  request.operationID,
		Capability:   request.link,
		Only:         request.selection.paths,
		Connectivity: request.connectivity,
		WaitTimeout:  request.waitTimeout,
		Output:       factory,
		Destination:  destination,
		Diagnostics:  runtime.diagnosticSink(),
		OnPause:      pause.handler(),
	})
	if err != nil {
		return runtime.failToStart(err)
	}
	if a.networkSetup != nil && request.connectivity != engine.ConnectivityRelayOnly {
		networkcommand.ObserveStartup(a.networkSetup, runtime.ObserveNetworkSetup)
	}
	observeReceive(task.Observations(), runtime, pause)
	result, err := task.Wait(context.Background())
	if err != nil {
		runtime.StageCommandFailure(ExitFailure, classifyFailure(err))
		return ExitFailure
	}
	// Close the engine before staging the final transfer outcome so shutdown
	// failures align across exit code, trace, and human summary without erasing
	// published transfer facts. Suppress duplicate close lines when Engine.Close
	// only re-surfaces this receive task's own already-reported cleanup error.
	closeErr := closeEngine.CloseFiltered(func(err error) bool {
		return isAlreadyReportedReceiveCleanupCloseErr(err, task.ID(), result.Completion)
	})
	return a.reportReceiveTask(result, receiveReportContext{
		selection:       request.selection,
		outputDirectory: destination,
		taskID:          task.ID(),
	}, runtime, closeErr)
}

const (
	invalidCapabilityDiagnostic        = "invalid capability link"
	missingCapabilityKeyDiagnostic     = "key string is required"
	invalidCapabilityKeyDiagnostic     = "invalid key string"
	mismatchedCapabilityKeyDiagnostic  = "key string does not match this link"
	conflictingCapabilityKeyDiagnostic = "link already includes a key that does not match --key"
)

// receiveLinkDiagnostic maps engine receive-link resolution failures to
// user-facing copy without echoing rejected links or key material.
func receiveLinkDiagnostic(err error) string {
	switch {
	case errors.Is(err, engine.ErrReceiveKeyRequired):
		return missingCapabilityKeyDiagnostic
	case errors.Is(err, engine.ErrInvalidReceiveKey):
		return invalidCapabilityKeyDiagnostic
	case errors.Is(err, engine.ErrReceiveKeyMismatch):
		return mismatchedCapabilityKeyDiagnostic
	case errors.Is(err, engine.ErrReceiveKeyConflict):
		return conflictingCapabilityKeyDiagnostic
	default:
		return invalidCapabilityDiagnostic
	}
}

func (a *App) parseReceiveRequest(ctx context.Context, cmd receiveCommand, args []string) (receiveRequest, requestParseOutcome) {
	name := string(cmd)
	flags := command.NewFlagSet(name)
	admission := engine.ReceiveCreateOrResume
	var redownload bool
	var operation string
	// The commands share transfer options, but expose only the operation choices
	// their contracts allow. Retry can never silently become a new download.
	switch cmd {
	case receiveGet:
		flags.BoolVar(&redownload, "redownload", false, "start a separate download in a new reserved destination; retain the original task")
	case receiveResumeRetry:
		admission = engine.ReceiveResumeExisting
		flags.StringVar(&operation, "operation", "", "retained operation ID")
	default:
		return receiveRequest{}, requestParseInternalFailure
	}
	var observation observationOptions
	if err := bindObservationOptions(flags, &observation); err != nil {
		a.writeCompleteLine("%s: observation options are unavailable", name)
		return receiveRequest{}, requestParseInternalFailure
	}
	outputHelp := "output directory"
	if cmd == receiveResumeRetry {
		outputHelp = "directory to search for saved downloads"
	}
	outDir := flags.String("o", defaultReceiveOutputDirectory, outputHelp)
	var waitTimeout time.Duration
	flags.Func("wait-timeout", "maximum `duration` to wait for initial connection or each reconnection; 0 uses the default (initial 10s, reconnection unlimited), and a bare integer is seconds", func(value string) error {
		parsed, err := parseWaitTimeout(value)
		if err != nil {
			return err
		}
		waitTimeout = parsed
		return nil
	})
	keyString := flags.String("key", "", "separate key string when the link has no fragment")
	connectivityName := flags.String(
		"connectivity",
		engine.ConnectivityAuto.String(),
		"content connectivity policy: auto, relay-only, or p2p-only",
	)
	var only command.RepeatedFlag
	flags.Var(&only, "only", "download only this catalog path; repeatable, directories include descendants")
	positional, err := command.ParseInterleaved(flags, args)
	if parse := a.projectFlagParse(name, flags, name+" [options] <link>", err); parse != requestParseReady {
		return receiveRequest{}, parse
	}
	if err := observation.validate(); err != nil {
		a.writeCompleteLine("%s: %s", name, observationOptionDiagnostic(err))
		return receiveRequest{}, requestParseUsageFailure
	}
	if *outDir == "" {
		a.writeCompleteLine("%s: -o must name an output directory", name)
		return receiveRequest{}, requestParseUsageFailure
	}
	if len(positional) != 1 {
		a.writeCompleteLine("%s: exactly one link argument is required", name)
		return receiveRequest{}, requestParseUsageFailure
	}
	selection, err := normalizeReceiveSelection(only)
	if err != nil {
		a.writeCompleteLine("%s: %v", name, err)
		return receiveRequest{}, requestParseUsageFailure
	}
	var operationID receivecontract.OperationID
	if operation != "" {
		raw, err := hex.DecodeString(operation)
		if err == nil {
			operationID, err = receivecontract.OperationIDFromBytes(raw)
		}
		if err != nil {
			a.writeCompleteLine("%s: invalid operation ID", name)
			return receiveRequest{}, requestParseUsageFailure
		}
	}
	connectivity, err := engine.ParseConnectivityPolicy(*connectivityName)
	if err != nil {
		a.writeCompleteLine("%s: invalid value %q for --connectivity: must be auto, relay-only, or p2p-only", name, command.RedactToken(*connectivityName))
		return receiveRequest{}, requestParseUsageFailure
	}
	capability, err := a.resolveLink(ctx, positional[0], *keyString)
	if ctx.Err() != nil {
		a.writeCompleteLine("%s: cancelled", name)
		return receiveRequest{}, requestParseCancelled
	}
	if err != nil {
		a.writeCompleteLine("%s: %s", name, receiveLinkDiagnostic(err))
		return receiveRequest{}, requestParseUsageFailure
	}
	if redownload {
		admission = engine.ReceiveRedownload
	}
	return receiveRequest{
		admission: admission, operationID: operationID,
		outDir: *outDir, selection: selection, link: capability, connectivity: connectivity,
		observation: observation, waitTimeout: waitTimeout,
	}, requestParseReady
}

// receiveSelection pairs each canonical --only target with the spelling the
// user typed first, so reports can echo command-line input instead of claiming
// that normalized catalog identity is what the user wrote.
type receiveSelection struct {
	// paths are canonical, deduplicated, and in command-line order.
	paths []string
	// typed[i] is the first command-line spelling of paths[i].
	typed []string
}

// CLI spellings may be equivalent even though core selection identity must be
// canonical. Keep catalog paths independent of the host filesystem's path rules.
func normalizeReceiveSelection(requested []string) (receiveSelection, error) {
	if len(requested) == 0 {
		return receiveSelection{}, nil
	}
	seen := make(map[string]struct{}, min(len(requested), transfer.MaxSelectionPathTargets))
	paths := make([]string, 0, min(len(requested), transfer.MaxSelectionPathTargets))
	typed := make([]string, 0, cap(paths))
	var totalBytes uint64
	for _, raw := range requested {
		trimmed := strings.TrimSuffix(raw, "/")
		path, err := catalog.CanonicalPath(trimmed)
		if err != nil {
			if problem := selectionComponentProblem(trimmed); problem != "" {
				return receiveSelection{}, selectionSpellingError{typed: command.RedactToken(raw), problem: problem, cause: err}
			}
			return receiveSelection{}, fmt.Errorf("--only %q: %w", command.RedactToken(raw), err)
		}
		if _, duplicate := seen[path]; duplicate {
			continue
		}
		if len(paths) == transfer.MaxSelectionPathTargets {
			return receiveSelection{}, fmt.Errorf("--only: select at most %d distinct catalog paths", transfer.MaxSelectionPathTargets)
		}
		totalBytes += uint64(len(path))
		if totalBytes > transfer.MaxSelectionPathTargetBytes {
			return receiveSelection{}, fmt.Errorf("--only: catalog paths exceed the %d-byte total limit", transfer.MaxSelectionPathTargetBytes)
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
		typed = append(typed, raw)
	}
	return receiveSelection{paths: paths, typed: typed}, nil
}

// selectionPathHint is the --only path shape shared by the spelling and
// not-found diagnostics.
const selectionPathHint = "--only paths start with the shared file or folder name (<name>/...)"

// selectionComponentProblem names the first "." / ".." / empty segment of the
// typed spelling, but only when removing those segments would make catalog
// accept the path. Otherwise catalog's own diagnosis (backslash, leading "/",
// invalid UTF-8, control characters, length or depth) is the more important
// one and the caller keeps it verbatim. Dot and empty segments are invariant
// under NFC, so scanning the typed text agrees with what CanonicalPath sees.
// A trailing "/" beyond the one already trimmed is reported by catalog as
// "path must be relative and slash-separated", and is covered here as an empty
// segment. ".." is repaired with a placeholder name rather than dropped, so a
// parent reference alone does not make the rest of the path look valid or
// invalid by accident.
func selectionComponentProblem(path string) string {
	if path == "" || strings.HasPrefix(path, "/") {
		return ""
	}
	var problem string
	repaired := make([]string, 0, strings.Count(path, "/")+1)
	for component := range strings.SplitSeq(path, "/") {
		switch component {
		case "":
			if problem == "" {
				problem = `contains an empty component (repeated "/")`
			}
		case ".":
			if problem == "" {
				problem = `contains a "." component`
			}
		case "..":
			if problem == "" {
				problem = `contains a ".." component`
			}
			repaired = append(repaired, "x")
		default:
			repaired = append(repaired, component)
		}
	}
	if problem == "" {
		return ""
	}
	if len(repaired) == 0 {
		repaired = append(repaired, "x")
	}
	if _, err := catalog.CanonicalPath(strings.Join(repaired, "/")); err != nil {
		return ""
	}
	return problem
}

// selectionSpellingError keeps the catalog cause for errors.Is callers while
// rendering the repair in the same terms as the not-found --only guidance.
type selectionSpellingError struct {
	typed, problem string
	cause          error
}

func (err selectionSpellingError) Error() string {
	return fmt.Sprintf(`--only %q: %s; %s and use a single "/" between names, without "." or ".." segments`, err.typed, err.problem, selectionPathHint)
}

func (err selectionSpellingError) Unwrap() error { return err.cause }

func (a *App) resolveLink(ctx context.Context, raw, keyString string) (link.Link, error) {
	input := engine.ReceiveLinkInput{URL: raw, SeparateKey: keyString}
	capability, err := engine.ResolveReceiveLink(input)
	if !errors.Is(err, engine.ErrReceiveKeyRequired) {
		return capability, err
	}
	if err := ctx.Err(); err != nil {
		return link.Link{}, err
	}
	// Guard Stdin before prompting or constructing bufio.NewReader(nil), which
	// would otherwise dereference a nil reader inside commandinput.Read's worker
	// goroutine where caller recover() cannot intercept it.
	if a.Stdin == nil {
		return link.Link{}, fmt.Errorf("%w: %w", engine.ErrReceiveKeyRequired, commandinput.ErrInputUnavailable)
	}
	a.stderrLines().WriteLines("Link has no key; enter the key string: ")
	line, readErr := commandinput.ReadLine(ctx, bufio.NewReader(a.Stdin))
	// Use the same trimming as --key and the browser key box.
	line = link.TrimCopiedText(line)
	if line == "" {
		if readErr != nil {
			return link.Link{}, fmt.Errorf("%w: read key string: %w", engine.ErrReceiveKeyRequired, readErr)
		}
		return link.Link{}, engine.ErrReceiveKeyRequired
	}
	input.SeparateKey = line
	return engine.ResolveReceiveLink(input)
}

var (
	errInvalidWaitTimeout  = errors.New("must be a duration such as 10s or 1m; a bare integer is seconds")
	errNegativeWaitTimeout = errors.New("must not be negative")
	errWaitTimeoutOverflow = errors.New("exceeds maximum duration")
)

// parseWaitTimeout accepts non-negative Go duration spellings (10s, 1m, 0, 0s)
// and bare decimal integers as seconds. Returning plain errors lets
// command.ParseInterleaved own the uniform option wrapper and fragment
// redaction instead of duplicating them here.
func parseWaitTimeout(value string) (time.Duration, error) {
	if parsed, err := time.ParseDuration(value); err == nil {
		if parsed < 0 {
			return 0, errNegativeWaitTimeout
		}
		return parsed, nil
	}
	return parseBareTimeoutSeconds(value)
}

func parseBareTimeoutSeconds(value string) (time.Duration, error) {
	digits := value
	negative := false
	switch {
	case strings.HasPrefix(digits, "+"):
		digits = digits[1:]
	case strings.HasPrefix(digits, "-"):
		negative = true
		digits = digits[1:]
	}
	if digits == "" {
		return 0, errInvalidWaitTimeout
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, errInvalidWaitTimeout
		}
	}
	const maxSeconds = math.MaxInt64 / int64(time.Second)
	seconds, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || seconds > maxSeconds {
		if negative {
			return 0, errNegativeWaitTimeout
		}
		return 0, errWaitTimeoutOverflow
	}
	if negative {
		if seconds == 0 {
			return 0, nil
		}
		return 0, errNegativeWaitTimeout
	}
	return time.Duration(seconds) * time.Second, nil
}
