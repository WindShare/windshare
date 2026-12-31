package cli

import (
	"errors"
	"strconv"
	"sync"

	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/diaglog"
	"github.com/windshare/windshare/internal/platformsetup"
)

const (
	commandShare              = "share"
	commandGet                = "get"
	commandResumeRetry        = "resume retry"
	defaultDiagnosticCapacity = 256
)

var (
	errCommandRuntimeConfig = errors.New("command observation runtime configuration is invalid")
	errUserTraceOpen        = errors.New("user trace could not be opened")
)

type runTraceRecorder interface {
	RecordRun(diaglog.RunRecord) bool
	AddDropped(uint64)
	CloseRun() diaglog.RunStatus
	Path() string
}

type userTraceOpener func(
	target diaglog.Target,
	command string,
	opts diaglog.RunOptions,
) (runTraceRecorder, error)

type terminalOutcome struct {
	event       string
	level       string
	payload     any
	renderHuman func(*humanoutput.Renderer)
}

type commandRuntime struct {
	commandKind         humanoutput.CommandKind
	clock               commandClock
	human               *humanoutput.Renderer
	trace               runTraceRecorder
	canvas              canvasHealth
	detailedDiagnostics bool

	diagnosticStream *diagnostics.Stream
	diagDone         chan struct{}

	mu                  sync.Mutex
	stagedFinalProgress *engine.TransferProgress
	stagedTerminal      *terminalOutcome
	closeOnce           sync.Once
}

// canvasHealth is deliberately narrower than TerminalCanvas. Runtime users can
// observe presentation health but cannot turn a writer failure into authority.
type canvasHealth interface {
	Err() error
	FinishProgress()
}

func (a *App) newCommandRuntime(
	command string,
	options observationOptions,
) (*commandRuntime, error) {
	var (
		traceCommand string
		commandKind  humanoutput.CommandKind
	)
	switch command {
	case commandShare:
		traceCommand, commandKind = commandShare, humanoutput.CommandShare
	case commandGet:
		traceCommand, commandKind = commandGet, humanoutput.CommandGet
	case commandResumeRetry:
		traceCommand, commandKind = commandGet, humanoutput.CommandResumeRetry
	default:
		return nil, errCommandRuntimeConfig
	}
	if err := options.validate(); err != nil {
		return nil, err
	}
	terminal := a.terminalOutput()
	renderer, err := humanoutput.New(humanoutput.Config{
		Canvas:       terminal.canvas,
		Capabilities: terminal.caps,
		Clock:        terminal.clock,
		CellWidth:    terminal.width,
		Verbose:      options.verbose,
	})
	if err != nil {
		return nil, errCommandRuntimeConfig
	}

	recorder, err := a.openCommandTrace(traceCommand, options, terminal, renderer)
	if err != nil {
		return nil, err
	}

	runtime := &commandRuntime{
		commandKind:         commandKind,
		clock:               terminal.clock,
		human:               renderer,
		trace:               recorder,
		canvas:              terminal.canvas,
		detailedDiagnostics: options.verbose || options.traceEnabled(),
	}
	if runtime.detailedDiagnostics {
		runtime.diagnosticStream, err = diagnostics.NewStream(defaultDiagnosticCapacity, terminal.clock.Now)
		if err != nil {
			if recorder != nil {
				recorder.CloseRun()
			}
			return nil, err
		}
		runtime.diagDone = make(chan struct{})
		go runtime.drainDiagnostics()
	}
	return runtime, nil
}

func (a *App) openCommandTrace(
	command string,
	options observationOptions,
	terminal *terminalOutputState,
	renderer *humanoutput.Renderer,
) (runTraceRecorder, error) {
	if !options.traceEnabled() {
		return nil, nil
	}
	opener := a.openUserTrace
	if opener == nil {
		opener = openNativeUserTrace
	}
	target, targetErr := options.traceTarget()
	if targetErr != nil {
		renderer.RenderTraceOpenFailure(humanoutput.TraceOpenFailed)
		return nil, errUserTraceOpen
	}
	recorder, err := opener(target, command, diaglog.RunOptions{Now: terminal.clock.Now})
	if err == nil && recorder != nil {
		if options.traceDirectoryMode() {
			renderer.RenderTracePath(recorder.Path())
		}
		return recorder, nil
	}
	if recorder != nil {
		recorder.CloseRun()
	}
	failure := traceOpenFailure(err, options.trace.mode)
	renderer.RenderTraceOpenFailure(failure)
	return nil, errUserTraceOpen
}

// traceOpenFailure maps recorder-open errors to owner-safe categories so
// renderers never echo provider text or paths. In --trace-dir mode, creating a
// run file inside an existing unwritable or full directory raises
// ErrTraceFileUnavailable, so directory mode projects it to the --trace-dir
// category rather than giving misleading --trace guidance. Non-owner-fixable
// sentinels (ErrTraceNameUnavailable, ErrRunIDUnavailable) stay generic.
func traceOpenFailure(err error, mode observationTraceMode) humanoutput.TraceOpenFailure {
	switch {
	case errors.Is(err, diaglog.ErrTraceExists):
		return humanoutput.TraceOpenExists
	case errors.Is(err, diaglog.ErrTraceDirectoryUnavailable):
		return humanoutput.TraceOpenDirectoryUnavailable
	case errors.Is(err, diaglog.ErrTraceFileUnavailable):
		if mode == observationTraceDirectory {
			return humanoutput.TraceOpenDirectoryUnavailable
		}
		return humanoutput.TraceOpenFileUnavailable
	default:
		return humanoutput.TraceOpenFailed
	}
}

func openNativeUserTrace(
	target diaglog.Target,
	command string,
	opts diaglog.RunOptions,
) (runTraceRecorder, error) {
	recorder, err := diaglog.OpenRun(target, command, opts)
	if err != nil {
		// Returning a typed-nil *diaglog.Recorder would present as non-nil interface.
		return nil, err
	}
	return recorder, nil
}

func (runtime *commandRuntime) drainDiagnostics() {
	defer close(runtime.diagDone)
	for rec := range runtime.diagnosticStream.Records() {
		runtime.observeDiagnostic(rec)
	}
}

func (runtime *commandRuntime) observeDiagnostic(rec diagnostics.Record) {
	runtime.human.RenderDiagnostic(rec)
	if runtime.trace == nil || !rec.Valid() {
		return
	}
	scope := rec.Scope()
	entry := diaglog.RunRecord{
		Level:      "debug",
		Event:      rec.Name(),
		Scope:      &scope,
		SourceTime: rec.ObservedAt(),
		Payload:    rec.Payload(),
	}
	if corr := rec.Correlation(); corr.Present() {
		entry.Correlation = corr
	}
	runtime.trace.RecordRun(entry)
}

func (runtime *commandRuntime) ObserveEngine(obs engine.Observation) {
	if runtime == nil || obs.Event == nil {
		return
	}
	isShare := runtime.commandKind == humanoutput.CommandShare
	switch value := obs.Event.(type) {
	case engine.RelayAvailability:
		runtime.human.RenderRelayAvailability(value)
	case engine.RelayAuthorization:
		runtime.human.RenderRelayAuthorization(value)
	case engine.RelayConnected:
		runtime.human.RenderRelayConnected(isShare)
	case engine.RelayRecovery:
		runtime.human.RenderRelayRecovery(value, isShare)
	case engine.SourceOmissions:
		runtime.human.RenderSourceOmissions(value.Summary)
	case engine.ContentPathSelected:
		runtime.human.RenderContentPath(value.Path)
	case engine.Fallback:
		runtime.human.RenderFallback(value)
	case engine.Warning:
		runtime.human.RenderWarning(value.Failure)
	case engine.TransferProgress:
		runtime.human.RenderProgress(value)
	case engine.LaneAdopted:
		runtime.human.RenderLaneAdopted(value)
	case engine.TaskLifecycle:
		// Task lifecycle milestones belong to diagnostic traces, not human stderr.
	}
	if source, ok := obs.Event.(diagnostics.Source); ok {
		runtime.recordSource(source)
	}
}

func (runtime *commandRuntime) PublishShareReady(summary liveshare.SelectedRootSummary, origin engine.RelayOrigin) {
	if runtime == nil {
		return
	}
	subject := humanoutput.SharingSubjectFromSummary(summary)
	runtime.human.RenderReady()
	runtime.human.RenderSharingSubject(subject)
	runtime.human.RenderRelayConnected(true)
	if summary.GroupedChildCount() > 0 {
		runtime.human.RenderGroupedChildren(summary.GroupedChildCount())
	}
	if runtime.trace == nil {
		return
	}
	runtime.trace.RecordRun(diaglog.RunRecord{Level: "info", Event: "ready"})
	runtime.trace.RecordRun(diaglog.RunRecord{
		Level:   "info",
		Event:   "sharing_subject_selected",
		Payload: sharingSubjectTracePayload(subject),
	})
	runtime.recordSource(engine.RelayConnected{Origin: origin})
	if count := summary.GroupedChildCount(); count > 0 {
		runtime.trace.RecordRun(diaglog.RunRecord{
			Level: "info", Event: "share_children_selected_with_parent",
			Payload: diagnostics.Object(diagnostics.Fields{"child_count": diagnostics.Uint(count)}),
		})
	}
}

func (runtime *commandRuntime) ObserveNetworkSetup(report platformsetup.StartupReport) {
	if runtime == nil {
		return
	}
	runtime.human.RenderNetworkSetup(report)
	if runtime.trace == nil {
		return
	}
	level := "debug"
	if report.Decision.SuggestSetup() {
		level = "info"
	}
	runtime.trace.RecordRun(diaglog.RunRecord{
		Level: level,
		Event: "network_setup",
		Payload: networkSetupTracePayload{
			Decision:             report.Decision.String(),
			Executable:           report.Executable,
			ConfiguredExecutable: report.ConfiguredExecutable,
			Error:                report.Error,
			SuggestSetup:         report.Decision.SuggestSetup(),
		},
	})
}

func (runtime *commandRuntime) AddDropped(count uint64) {
	if runtime == nil || runtime.trace == nil || count == 0 {
		return
	}
	runtime.trace.AddDropped(count)
}

func (runtime *commandRuntime) FinishProgress() {
	if runtime == nil {
		return
	}
	runtime.human.FinishProgress()
}

// failToStart handles failures before a task exists. Derive both exit code and
// terminal presentation from one classification so share and get stay aligned.
func (runtime *commandRuntime) failToStart(cause error) int {
	failure := classifyFailure(cause)
	exit := ExitFailure
	switch failure.Code {
	case engine.FailureNetworkUnavailable, engine.FailureProxyAuth, engine.FailureProxyCertificate, engine.FailureProxyConfig, engine.FailureProxyUnavailable:
		exit = ExitNetwork
	case engine.FailureInvalidInput, engine.FailureCapabilityInvalid:
		exit = ExitUsage
	}
	runtime.StageCommandFailure(exit, failure)
	return exit
}

func (runtime *commandRuntime) StageCommandFailure(exit int, failure engine.Failure) {
	runtime.stageCommandFailure(exit, failure, "", nil, engine.ReceiveCleanupNone)
}

func (runtime *commandRuntime) StageCommandFailureWithOverride(exit int, failure engine.Failure, overrideMessage string) {
	runtime.stageCommandFailure(exit, failure, overrideMessage, nil, engine.ReceiveCleanupNone)
}

func (runtime *commandRuntime) stageCommandFailure(
	exit int,
	failure engine.Failure,
	overrideMessage string,
	cleanupFailure *engine.Failure,
	cleanupScope engine.ReceiveCleanupScope,
) {
	if runtime == nil {
		return
	}
	if !failure.Valid() {
		failure = engine.Failure{Code: engine.FailureUnexpected}
	}
	payload := commandFailedTracePayload{
		ExitCode: exit,
		Failure:  failure.DiagnosticValue(),
	}
	var secondary *engine.Failure
	var secondaryScope engine.ReceiveCleanupScope
	if cleanupFailure != nil && cleanupFailure.Valid() {
		cloned := *cleanupFailure
		secondary = &cloned
		secondaryScope = cleanupScope
		payload.CleanupFailure = diagnosticFailureValue(secondary)
	}
	result := humanoutput.CommandFailure{
		Command:         runtime.commandKind,
		Failure:         failure,
		OverrideMessage: overrideMessage,
		CleanupFailure:  secondary,
		CleanupScope:    secondaryScope,
	}
	runtime.stageTerminal(nil, terminalOutcome{
		event:   "command_failed",
		level:   "error",
		payload: payload,
		renderHuman: func(h *humanoutput.Renderer) {
			h.RenderCommandFailure(result)
		},
	})
}

func (runtime *commandRuntime) StageShareResult(exit int, result humanoutput.ShareResult) {
	if runtime == nil {
		return
	}
	level := "info"
	if !result.StoppedCleanly {
		level = "error"
	}
	publication := "unpublished"
	if result.Published {
		publication = "published"
	}
	payload := sharingStoppedTracePayload{
		Publication:     publication,
		ExitCode:        exit,
		ResultElapsedMS: strconv.FormatInt(max(result.Elapsed.Milliseconds(), 0), 10),
		StoppedCleanly:  result.StoppedCleanly,
	}
	payload.Failure = diagnosticFailureValue(result.Failure)
	if !result.StoppedCleanly {
		payload.CleanupFailure = diagnosticFailureValue(result.CleanupFailure)
	}
	runtime.stageTerminal(nil, terminalOutcome{
		event:   "sharing_stopped",
		level:   level,
		payload: payload,
		renderHuman: func(h *humanoutput.Renderer) {
			h.RenderShareResult(result)
		},
	})
}

func (runtime *commandRuntime) StageTransferResult(
	finalProgress engine.TransferProgress,
	exit int,
	result humanoutput.TransferResult,
	connectivity downloadmetrics.Snapshot,
) {
	if runtime == nil {
		return
	}
	level := "info"
	switch result.Status {
	case humanoutput.ResultPartial, humanoutput.ResultPaused, humanoutput.ResultStopped:
		level = "warn"
	case humanoutput.ResultFailed:
		level = "error"
	}
	if level == "info" && result.CleanupFailure != nil && result.CleanupFailure.Valid() {
		level = "warn"
	}
	drift := "none"
	if result.SourceDrift {
		drift = "source"
	}
	payload := transferSettledTracePayload{
		SourceOmittedEntries: strconv.FormatUint(result.SourceOmittedEntries, 10),
		ResultStatus:         string(result.Status),
		ExitCode:             exit,
		Drift:                drift,
		ResultElapsedMS:      strconv.FormatInt(max(result.Elapsed.Milliseconds(), 0), 10),
		DestinationAdjusted:  result.DestinationAdjusted,
		FileOutcomes:         fileOutcomesTracePayload(result.Files),
		DirectoryFailures:    strconv.FormatUint(result.DirectoryFailures, 10),
		OmittedDiagnostics:   strconv.FormatUint(result.OmittedDiagnostics, 10),
		PublishedBytes:       strconv.FormatUint(result.PublishedBytes, 10),
		CountersExact:        result.CountersExact,
	}
	if result.NameAdjustments.Count != 0 {
		payload.NameAdjustments = strconv.FormatUint(result.NameAdjustments.Count, 10)
	}
	if connectivity.DownloadID != "" {
		payload.DownloadConnectivity = buildDownloadConnectivityPayload(connectivity)
	}
	payload.Failure = diagnosticFailureValue(result.Failure)
	payload.CleanupFailure = diagnosticFailureValue(result.CleanupFailure)
	progressCopy := finalProgress
	runtime.stageTerminal(&progressCopy, terminalOutcome{
		event:   "transfer_settled",
		level:   level,
		payload: payload,
		renderHuman: func(h *humanoutput.Renderer) {
			h.RenderTransferResult(result)
		},
	})
}

func (runtime *commandRuntime) stageTerminal(finalProgress *engine.TransferProgress, outcome terminalOutcome) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.stagedTerminal != nil {
		return
	}
	runtime.stagedFinalProgress = finalProgress
	runtime.stagedTerminal = &outcome
}

// Close flushes producer diagnostics before recording the staged terminal
// event, seals the trace, reports incomplete tracing at most once, and renders
// the terminal human summary last so it is always the semantic suffix.
func (runtime *commandRuntime) Close() {
	if runtime == nil {
		return
	}
	runtime.closeOnce.Do(func() {
		if runtime.diagnosticStream != nil {
			completion := runtime.diagnosticStream.Close()
			runtime.AddDropped(completion.CapacityDropped)
			<-runtime.diagDone
		}
		runtime.mu.Lock()
		finalProgress := runtime.stagedFinalProgress
		terminal := runtime.stagedTerminal
		runtime.mu.Unlock()

		if finalProgress != nil {
			runtime.human.RenderProgress(*finalProgress)
			runtime.recordSource(*finalProgress)
		}
		if terminal != nil && runtime.trace != nil {
			runtime.trace.RecordRun(diaglog.RunRecord{
				Level:   terminal.level,
				Event:   terminal.event,
				Payload: terminal.payload,
			})
		}
		if runtime.trace != nil {
			status := runtime.trace.CloseRun()
			if !status.Complete() {
				runtime.human.RenderTraceIncomplete(status.WriterFailed)
			}
		}
		if terminal != nil {
			terminal.renderHuman(runtime.human)
			return
		}
		runtime.human.FinishProgress()
	})
}

func (runtime *commandRuntime) recordSource(source diagnostics.Source) {
	if runtime == nil || runtime.trace == nil || source == nil {
		return
	}
	rec := source.DiagnosticRecord()
	if !rec.Valid() {
		return
	}
	entry := diaglog.RunRecord{
		Level:   sourceRecordLevel(rec),
		Event:   rec.Name(),
		Payload: rec.Payload(),
	}
	if corr := rec.Correlation(); corr.Present() {
		entry.Correlation = corr
	}
	runtime.trace.RecordRun(entry)
}

func sourceRecordLevel(rec diagnostics.Record) string {
	switch rec.Name() {
	case "warning", "fallback", "source_omissions":
		return "warn"
	case "relay_authorization", "relay_recovering":
		if rec.Payload().Get("failure").Present() {
			return "warn"
		}
		return "info"
	case "transfer_progress", "lane_adopted", "engine_task_observed":
		return "debug"
	default:
		return "info"
	}
}

func (runtime *commandRuntime) Clock() commandClock {
	if runtime == nil {
		return nil
	}
	return runtime.clock
}

func (runtime *commandRuntime) HumanOutputError() error {
	if runtime == nil || runtime.canvas == nil {
		return nil
	}
	return runtime.canvas.Err()
}

func (runtime *commandRuntime) detailedDiagnosticsEnabled() bool {
	return runtime != nil && runtime.detailedDiagnostics
}

func (runtime *commandRuntime) traceRecordingEnabled() bool {
	return runtime != nil && runtime.trace != nil
}

func (runtime *commandRuntime) diagnosticSink() diagnostics.Sink {
	if runtime == nil || runtime.diagnosticStream == nil {
		return diagnostics.Sink{}
	}
	return runtime.diagnosticStream.Sink()
}

func classifyFailure(cause error) engine.Failure {
	if f, ok := engine.DescribeFailure(cause); ok {
		return f
	}
	return engine.Failure{Code: engine.FailureUnexpected}
}

func diagnosticFailureValue(failure *engine.Failure) *diagnostics.Value {
	if failure == nil || !failure.Valid() {
		return nil
	}
	val := failure.DiagnosticValue()
	return &val
}

func exitCodeForClass(class engine.FailureClass) int {
	switch class {
	case engine.FailureNone:
		return ExitOK
	case engine.FailureUsage:
		return ExitUsage
	case engine.FailureNetwork:
		return ExitNetwork
	case engine.FailureSourceDrift:
		return ExitDrift
	default:
		return ExitFailure
	}
}
