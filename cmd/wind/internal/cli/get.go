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
	"github.com/windshare/windshare/cmd/wind/internal/resumecommand"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/networkdirectory"
)

type receiveCommand string

const (
	receiveGet                    receiveCommand = "get"
	receiveResumeRetry            receiveCommand = "resume retry"
	defaultReceiveOutputDirectory                = "."
)

type receiveRequest struct {
	admission         engine.ReceiveOutputAdmission
	operationID       receivecontract.OperationID
	restartCheckpoint string
	outDir            string
	selection         receiveSelection
	source            receiveSource
	connectivity      engine.ConnectivityPolicy
	observation       observationOptions
	waitTimeout       time.Duration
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
	policy, acquire := request.source.prepare(request.connectivity)
	closeApp, err := a.ensureApplication(runtime.diagnosticSink(), policy)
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
			RootPath:          destination,
			CreateRoot:        request.admission != engine.ReceiveResumeExisting,
			RestartCheckpoint: request.restartCheckpoint,
		}
	}
	capability, err := acquire(ctx, a.application, factory)
	if err != nil {
		return runtime.failPickup(err)
	}
	defer clear(capability.ReadSecret)
	pause := a.interactiveReceivePause()
	_, fromPickup := request.source.(pickupSource)
	task, err := a.application.StartReceive(ctx, engine.ReceiveRequest{
		Admission:    request.admission,
		OperationID:  request.operationID,
		Capability:   capability,
		Only:         request.selection.paths,
		Connectivity: request.connectivity,
		WaitTimeout:  request.waitTimeout,
		Output:       factory,
		Destination:  destination,
		Diagnostics:  runtime.diagnosticSink(),
		OnPause:      receivePauseHandler(pause, fromPickup, request.waitTimeout),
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
		fromPickup:      fromPickup,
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

func receiveHelpSynopsis(cmd receiveCommand) string {
	if cmd == receiveGet {
		return "get [options] <link>\n       " + command.Name + " get [options] --code [<digits>] [--front-url <url>]"
	}
	return string(cmd) + " [options] <link>"
}

type receiveFlagValues struct {
	admission         engine.ReceiveOutputAdmission
	redownload        bool
	operation         string
	restartCheckpoint string
	outDir            string
	waitTimeout       time.Duration
	keyString         string
	code              command.OptionalValue
	frontURL          string
	connectivityName  string
	only              command.RepeatedFlag
	observation       observationOptions
}

// newReceiveFlagSet builds the receive FlagSet shared by argument parsing and
// "wind help get" / "wind help resume retry" so help rendering never depends on
// a context or interactive key prompting.
func newReceiveFlagSet(cmd receiveCommand) (*command.FlagSet, *receiveFlagValues, error) {
	name := string(cmd)
	flags := command.NewFlagSet(name)
	values := &receiveFlagValues{admission: engine.ReceiveCreateOrResume}
	// The commands share transfer options, but expose only the operation choices
	// their contracts allow. Retry can never silently become a new download.
	switch cmd {
	case receiveGet:
		flags.Var(&values.code, command.Option{Name: "code", Placeholder: "digits", Usage: "use a 9-digit pickup code. Omit the digits for hidden input to avoid shell history"})
		flags.StringVar(&values.frontURL, "", command.Option{Name: "front-url", Placeholder: "url", Usage: "frontend base URL for --code (defaults to the saved or built-in website)"})
		flags.BoolVar(&values.redownload, false, command.Option{Name: "redownload", Usage: "start a separate download in a new reserved destination; retain the original task"})
	case receiveResumeRetry:
		values.admission = engine.ReceiveResumeExisting
		flags.StringVar(&values.restartCheckpoint, "", command.Option{
			Name: "restart-file", Placeholder: "checkpoint-id", Usage: "replace only the selected incompatible checkpoint on retry (requires --operation, use restart_id from wind resume list)",
		})
		flags.StringVar(&values.operation, "", command.Option{
			Name: "operation", Placeholder: "id", Usage: "use operation_id from " + resumecommand.ListSynopsis(),
		})
	default:
		return nil, nil, command.ErrInternal
	}
	if err := bindObservationOptions(flags, &values.observation); err != nil {
		return nil, nil, err
	}
	outputHelp := "output directory"
	if cmd == receiveResumeRetry {
		outputHelp = "directory to search for saved downloads"
	}
	flags.StringVar(&values.outDir, defaultReceiveOutputDirectory, command.Option{
		Name: "o", Placeholder: "directory", Usage: outputHelp,
	})
	flags.Func(command.Option{
		Name: "wait-timeout", Placeholder: "duration",
		Usage: "maximum duration to wait for initial connection or each reconnection; 0 uses the default (initial 10s, reconnection unlimited), and a bare integer is seconds",
	}, func(value string) error {
		parsed, err := parseWaitTimeout(value)
		if err != nil {
			return err
		}
		values.waitTimeout = parsed
		return nil
	})
	flags.StringVar(&values.keyString, "", command.Option{
		Name: "key", Placeholder: "key-string", Usage: "separate key string for a link without a fragment",
	})
	flags.StringVar(&values.connectivityName, engine.ConnectivityAuto.String(), command.Option{
		Name: "connectivity", Placeholder: "policy", Usage: "content connectivity policy: auto, relay-only, or p2p-only",
	})
	flags.Var(&values.only, command.Option{
		Name: "only", Placeholder: "path", Usage: "download only this catalog path; repeatable, directories include descendants",
	})
	return flags, values, nil
}

func (a *App) writeReceiveHelp(cmd receiveCommand) {
	flags, _, err := newReceiveFlagSet(cmd)
	if err != nil {
		return
	}
	command.WriteFlagHelp(a.stderrLines(), flags, receiveHelpSynopsis(cmd))
}

func (a *App) parseReceiveRequest(ctx context.Context, cmd receiveCommand, args []string) (receiveRequest, requestParseOutcome) {
	name := string(cmd)
	flags, values, err := newReceiveFlagSet(cmd)
	if err != nil {
		if errors.Is(err, errObservationOptionsUnavailable) {
			a.writeCompleteLine("%s: observation options are unavailable", name)
		}
		return receiveRequest{}, requestParseInternalFailure
	}
	positional, err := command.ParseInterleaved(flags, args)
	if parse := a.projectFlagParse(flags, receiveHelpSynopsis(cmd), err); parse != requestParseReady {
		return receiveRequest{}, parse
	}
	if err := values.observation.validate(); err != nil {
		a.writeCompleteLine("%s: %s", name, observationOptionDiagnostic(err))
		return receiveRequest{}, requestParseUsageFailure
	}
	if values.outDir == "" {
		a.writeCompleteLine("%s: -o must name an output directory", name)
		return receiveRequest{}, requestParseUsageFailure
	}
	selection, err := normalizeReceiveSelection(values.only)
	if err != nil {
		a.writeCompleteLine("%s: %v", name, err)
		return receiveRequest{}, requestParseUsageFailure
	}
	var operationID receivecontract.OperationID
	if values.operation != "" {
		raw, err := hex.DecodeString(values.operation)
		if err == nil {
			operationID, err = receivecontract.OperationIDFromBytes(raw)
		}
		if err != nil {
			a.writeCompleteLine("%s: invalid operation ID", name)
			return receiveRequest{}, requestParseUsageFailure
		}
	}
	if values.restartCheckpoint != "" {
		if operationID.IsZero() || !filesystem.ValidRestartID(values.restartCheckpoint) {
			a.writeCompleteLine("%s: --restart-file requires --operation and a restart_id from wind resume list", name)
			return receiveRequest{}, requestParseUsageFailure
		}
	}
	connectivity, err := engine.ParseConnectivityPolicy(values.connectivityName)
	if err != nil {
		a.writeCompleteLine("%s: invalid value %q for --connectivity: must be auto, relay-only, or p2p-only", name, command.RedactToken(values.connectivityName))
		return receiveRequest{}, requestParseUsageFailure
	}
	source, outcome := a.parseReceiveSource(ctx, flags, values, positional)
	if outcome != requestParseReady {
		return receiveRequest{}, outcome
	}
	admission := values.admission
	if values.redownload {
		admission = engine.ReceiveRedownload
	}
	return receiveRequest{
		admission: admission, operationID: operationID, restartCheckpoint: values.restartCheckpoint,
		outDir: values.outDir, selection: selection, source: source, connectivity: connectivity,
		observation: values.observation, waitTimeout: values.waitTimeout,
	}, requestParseReady
}

// Resolve local options first so an invalid download never prompts for a secret.
func (a *App) parseReceiveSource(ctx context.Context, flags *command.FlagSet, values *receiveFlagValues, positional []string) (receiveSource, requestParseOutcome) {
	switch {
	case flags.WasSet("code"):
		if flags.WasSet("key") || !acceptPickupGroups(&values.code, positional) {
			a.writeCompleteLine("%s: use --code without a link or --key", flags.Name())
			return nil, requestParseUsageFailure
		}
		return a.parsePickup(ctx, flags, values)
	case flags.WasSet("front-url"):
		a.writeCompleteLine("%s: --front-url requires --code", flags.Name())
		return nil, requestParseUsageFailure
	case len(positional) != 1:
		a.writeCompleteLine("%s: exactly one link argument is required", flags.Name())
		return nil, requestParseUsageFailure
	}
	capability, err := a.resolveLink(ctx, positional[0], values.keyString)
	if ctx.Err() != nil {
		a.writeCompleteLine("%s: cancelled", flags.Name())
		return nil, requestParseCancelled
	}
	if err != nil {
		a.writeCompleteLine("%s: %s", flags.Name(), receiveLinkDiagnostic(err))
		return nil, requestParseUsageFailure
	}
	return linkSource{capability}, requestParseReady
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
		// Accept one trailing directory slash (e.g. "photos/"), but leave a
		// bare "/" intact so it diagnoses as a leading "/" rather than empty.
		candidate := raw
		if len(candidate) > 1 {
			candidate = strings.TrimSuffix(candidate, "/")
		}
		path, err := catalog.CanonicalPath(candidate)
		if err != nil {
			return receiveSelection{}, selectionPathError{typed: command.RedactToken(raw), cause: err}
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

// selectionPathHint is the --only path shape shared by syntax and not-found diagnostics.
const selectionPathHint = "--only paths start with the shared file or folder name (<name>/...)"

// selectionPathError renders structured catalog.InvalidPathError causes in CLI
// terms while keeping the underlying catalog cause for errors.Is/errors.As callers.
type selectionPathError struct {
	typed string
	cause error
}

func (err selectionPathError) Error() string {
	return fmt.Sprintf("--only %q: %s", err.typed, selectionPathDiagnostic(err.cause))
}

func (err selectionPathError) Unwrap() error { return err.cause }

func selectionPathDiagnostic(cause error) string {
	pathErr, ok := errors.AsType[*catalog.InvalidPathError](cause)
	if !ok || pathErr == nil {
		if cause == nil {
			return ""
		}
		return cause.Error()
	}
	switch pathErr.Reason {
	case catalog.InvalidPathEmpty:
		return "path cannot be empty; " + selectionPathHint
	case catalog.InvalidPathLeadingSlash:
		return `must not start with "/"; ` + selectionPathHint
	case catalog.InvalidPathBackslash:
		return `must use "/" instead of "\"; ` + selectionPathHint
	case catalog.InvalidPathCurrentDir:
		return `contains a "." segment; ` + selectionPathHint + ` without "." or ".." segments`
	case catalog.InvalidPathParentDir:
		return `contains a ".." segment; ` + selectionPathHint + ` without "." or ".." segments`
	case catalog.InvalidPathEmptyComponent, catalog.InvalidPathTrailingSlash:
		// normalizeReceiveSelection already trims one trailing "/", so any
		// remaining trailing slash means the typed value ended with "//".
		return `contains an empty segment (repeated "/"); ` + selectionPathHint + ` using a single "/" between names`
	case catalog.InvalidPathInvalidUTF8:
		return "must be valid UTF-8"
	case catalog.InvalidPathTooLong:
		if pathErr.ByteLength > 0 {
			return fmt.Sprintf("path is %d UTF-8 bytes; limit is %d", pathErr.ByteLength, catalog.MaxPathBytes)
		}
		return fmt.Sprintf("path exceeds the %d-byte UTF-8 limit", catalog.MaxPathBytes)
	case catalog.InvalidPathTooDeep:
		if pathErr.Depth > 0 {
			return fmt.Sprintf("path has %d segments; limit is %d", pathErr.Depth, catalog.MaxPathDepth)
		}
		return fmt.Sprintf("path exceeds the %d-segment depth limit", catalog.MaxPathDepth)
	case catalog.InvalidPathInvalidName:
		return selectionNameDiagnostic(pathErr.NameError)
	default:
		return pathErr.Error()
	}
}

func selectionNameDiagnostic(nameErr *catalog.InvalidNameError) string {
	if nameErr == nil {
		return "contains an invalid path segment"
	}
	switch nameErr.Reason {
	case catalog.InvalidNameControlOrFormat:
		if nameErr.HasCharacter {
			return fmt.Sprintf("contains an unsupported control or format character %U", nameErr.Character)
		}
		return "contains an unsupported control or format character"
	case catalog.InvalidNameTooLong:
		if nameErr.ByteLength > 0 {
			return fmt.Sprintf("segment is %d UTF-8 bytes; limit is %d", nameErr.ByteLength, catalog.MaxNameBytes)
		}
		return fmt.Sprintf("segment exceeds the %d-byte UTF-8 limit", catalog.MaxNameBytes)
	default:
		return "contains an invalid path segment"
	}
}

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

// receiveNetworkPolicy declares command-scoped network policy overrides for
// wind get and wind resume retry. Receive commands never format share links or
// use community nodes as relays, so built-in frontend HEAD probes and the
// community subsystem are always disabled. Alias-bearing links keep periodic
// directory refresh so emergency directory updates apply immediately; direct
// relay links stay quiet while local trust is fresh and refresh on expiry so
// ICE keeps signed STUN endpoints, while relay-only direct links disable
// background polling completely because they create no ICE connections.
func receiveNetworkPolicy(capability link.Link, connectivity engine.ConnectivityPolicy) networkPolicy {
	policy := networkPolicy{
		skipFrontendProbes: true,
		disableCommunity:   true,
	}
	if len(capability.NodeAliases) > 0 {
		return policy
	}
	if connectivity == engine.ConnectivityRelayOnly {
		policy.directoryRefresh = networkdirectory.RefreshManual
		return policy
	}
	policy.directoryRefresh = networkdirectory.RefreshWhenExpired
	return policy
}
