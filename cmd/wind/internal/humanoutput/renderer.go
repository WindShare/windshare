package humanoutput

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/terminalcanvas"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/serviceauthority"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/internal/platformsetup"
)

var ErrInvalidConfig = errors.New("human output configuration is invalid")

// Config keeps presentation policy independent from the Canvas that owns stderr.
// Capabilities are shared with Canvas so visibility, symbols, and width decisions
// describe the same terminal snapshot used for the eventual write.
type Config struct {
	Canvas       *terminalcanvas.Canvas
	Capabilities terminalcanvas.CapabilityProvider
	Clock        terminalcanvas.Clock
	CellWidth    terminalcanvas.CellWidthFunc
	Verbose      bool
}

// Renderer serializes command events into semantic terminal lines. Writer
// failures remain observable only through Canvas.Err and never become command
// failures.
type Renderer struct {
	mu           sync.Mutex
	canvas       *terminalcanvas.Canvas
	capabilities terminalcanvas.CapabilityProvider
	clock        terminalcanvas.Clock
	cellWidth    terminalcanvas.CellWidthFunc
	verbose      bool

	rate                    rateWindow
	receiveOperation        receivecontract.OperationID
	transferJob             transfer.TransferJobID
	hasProgressIdentity     bool
	redirectedDiscovery     transfer.DiscoveryStatus
	hasRedirectedDiscovery  bool
	lastProgress            transfer.ReceiveProgressSnapshot
	hasLastProgress         bool
	lastStartupAuth         serviceauthority.AdmissionState
	lastRecoveryAuth        serviceauthority.AdmissionState
	lastAvailabilityMessage string
}

func New(config Config) (*Renderer, error) {
	if config.Canvas == nil || config.Capabilities == nil || config.Clock == nil {
		return nil, ErrInvalidConfig
	}
	return &Renderer{
		canvas: config.Canvas, capabilities: config.Capabilities,
		clock: config.Clock, cellWidth: config.CellWidth, verbose: config.Verbose,
	}, nil
}

func (renderer *Renderer) insert(lines ...terminalcanvas.Line) {
	renderer.canvas.Insert(lines)
}

func (renderer *Renderer) finish(lines ...terminalcanvas.Line) {
	renderer.canvas.FinishProgress()
	renderer.insert(lines...)
	renderer.rate.reset()
	renderer.hasProgressIdentity = false
	renderer.hasRedirectedDiscovery = false
	renderer.hasLastProgress = false
	renderer.lastStartupAuth = 0
	renderer.lastRecoveryAuth = 0
	renderer.lastAvailabilityMessage = ""
}

func (renderer *Renderer) mainVisible(caps terminalcanvas.Capabilities) bool {
	return caps.Interactive || renderer.verbose
}

func (renderer *Renderer) RenderReady() {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	if !renderer.mainVisible(caps) {
		return
	}
	symbols := SelectSymbols(caps.Unicode)
	renderer.insert(
		terminalcanvas.Plain(""),
		statusLine(symbols.Ready, "WindShare is ready", terminalcanvas.StyleSuccess),
		terminalcanvas.Plain(""),
	)
}

func (renderer *Renderer) RenderSharingSubject(subject SharingSubject) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	if !renderer.mainVisible(caps) {
		return
	}
	renderer.insert(formatSharingSubject(subject, SelectSymbols(caps.Unicode)))
}

func (renderer *Renderer) RenderStartupRetry(at time.Time) {
	renderer.startupNotice("Relays busy. Automatic retry after " + at.Local().Format(time.DateTime))
}

func (renderer *Renderer) RenderOptionalLogin() {
	renderer.startupNotice("To use official relays instead, press Ctrl+C, run " + command.Name + " account login <username>, then share again.")
}

func (renderer *Renderer) startupNotice(message string) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	if renderer.mainVisible(renderer.capabilities.Snapshot()) {
		renderer.insert(statusLine("", message, terminalcanvas.StyleMuted))
	}
}

func (renderer *Renderer) RenderIdleTimeout(timeout time.Duration) {
	if renderer == nil || timeout <= 0 {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	if !renderer.mainVisible(renderer.capabilities.Snapshot()) {
		return
	}
	label := timeout.String()
	if timeout%time.Hour == 0 {
		label = strings.TrimSuffix(label, "0m0s")
	} else if timeout%time.Minute == 0 {
		label = strings.TrimSuffix(label, "0s")
	}
	renderer.insert(statusLine("", "Sharing stops after "+label+" without access", terminalcanvas.StyleMuted))
}

func (renderer *Renderer) RenderGroupedChildren(count uint64) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	symbols := SelectSymbols(renderer.capabilities.Snapshot().Unicode)
	message := formatCount(count) + " items were selected with their parent folders. Downloading everything may save some files twice."
	renderer.insert(statusLine(symbols.Warning, message, terminalcanvas.StyleWarning))
}

func (renderer *Renderer) RenderRelayConnected(isShare bool) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	symbols := SelectSymbols(caps.Unicode)
	if isShare && renderer.mainVisible(caps) {
		renderer.insert(
			statusLine(symbols.Arrow, "Relay: Connected", terminalcanvas.StyleAccent),
			terminalcanvas.Plain(""),
			statusLine("", "Waiting for receivers"+symbols.Separator+"Press Ctrl+C to stop", terminalcanvas.StyleMuted),
		)
	} else if !isShare && renderer.verbose {
		renderer.insert(statusLine(symbols.Relay, "Relay connected", terminalcanvas.StyleAccent))
	}
}

func isInternalRelayAuthorization(state serviceauthority.AdmissionState) bool {
	return state == serviceauthority.AdmissionPendingAttribution ||
		state == serviceauthority.AdmissionAnonymousDisallowed
}

func isSharedOfficialAuthorization(state serviceauthority.AdmissionState) bool {
	switch state {
	case serviceauthority.AdmissionPendingSetup,
		serviceauthority.AdmissionExpired,
		serviceauthority.AdmissionTemporaryFailure,
		serviceauthority.AdmissionUserActionRequired,
		serviceauthority.AdmissionDenied:
		return true
	default:
		return false
	}
}

func (renderer *Renderer) suppressRelayAuthorizationLocked(event engine.RelayAuthorization) bool {
	if renderer.verbose {
		return false
	}
	// Only the aggregate startup result can ask for action. A single official
	// route may still be waiting when an independent relay publishes the link.
	if event.State == serviceauthority.AdmissionTemporaryFailure && event.Failure != nil {
		return true
	}
	if event.Generation == 0 && (isInternalRelayAuthorization(event.State) || event.State == serviceauthority.AdmissionUserActionRequired) {
		return true
	}
	// Shared official-service states are observed once per relay goroutine;
	// deduplicate separately across initial startup (Generation == 0) and each
	// post-connection recovery episode (Generation > 0, reset on recovery success).
	if !isSharedOfficialAuthorization(event.State) {
		return false
	}
	if event.Generation == 0 {
		if renderer.lastStartupAuth == event.State {
			return true
		}
		renderer.lastStartupAuth = event.State
		if event.State == serviceauthority.AdmissionDenied {
			renderer.lastRecoveryAuth = event.State
		}
		return false
	}
	if renderer.lastRecoveryAuth == event.State {
		return true
	}
	renderer.lastRecoveryAuth = event.State
	if event.State == serviceauthority.AdmissionDenied {
		renderer.lastStartupAuth = event.State
	}
	return false
}

func (renderer *Renderer) RenderRelayAuthorization(event engine.RelayAuthorization) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	if renderer.suppressRelayAuthorizationLocked(event) {
		return
	}
	caps := renderer.capabilities.Snapshot()
	if line, ok := formatRelayAuthorization(event, SelectSymbols(caps.Unicode)); ok {
		renderer.insert(line)
	}
}

func (renderer *Renderer) RenderRelayRecovery(event engine.RelayRecovery, isShare bool) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	if event.State == engine.RelayRecoverySucceeded && (event.Generation > 1 || event.Resume) {
		renderer.lastRecoveryAuth = 0
	}
	if !renderer.verbose {
		if event.State == engine.RelayRecoveryStarted || event.State == engine.RelayRecoverySuperseded {
			return
		}
		// Only aggregate availability or the final startup result can tell
		// whether the proxy blocked every route.
		if isShare && event.Failure != nil && (event.State == engine.RelayRecoveryWaiting || event.Terminal && event.Generation == 0) {
			switch event.Failure.Code {
			case engine.FailureProxyUnavailable, engine.FailureProxyAuth, engine.FailureProxyCertificate, engine.FailureProxyConfig:
				return
			}
		}
		// Before a receiver establishes any session, per-relay terminal failures
		// belong to initial join admission rather than relay recovery. Suppressing
		// them in default mode avoids printing a contradictory "Relay recovery
		// needs attention ... The transfer session failed." right before the
		// authoritative share-wide error (such as invalid link/key).
		if !isShare && event.State == engine.RelayRecoveryFailed && event.Terminal &&
			event.Generation == 0 && !event.Resume && event.ProtocolSessionID == ([16]byte{}) {
			return
		}
		hasDetails := event.Generation > 0 || event.Slow || event.Resume || event.NextDelay > 0
		if event.State == engine.RelayRecoveryFailed && hasDetails && !event.Terminal &&
			event.WaitReason == engine.RelayWaitConnection &&
			(event.Failure == nil || event.Failure.Code != engine.FailureRelayStopped) {
			return
		}
	}
	caps := renderer.capabilities.Snapshot()
	renderer.insert(formatRelayRecovery(event, SelectSymbols(caps.Unicode)))
}

func (renderer *Renderer) RenderRelayAvailability(event engine.RelayAvailability) {
	// Before publication the startup failure owns the actionable diagnosis.
	if renderer == nil || (!event.EverReady && event.Total > 0 && event.Terminal == event.Total) {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	message, line := relayAvailabilityLine(event, SelectSymbols(caps.Unicode))
	if !renderer.verbose && message == renderer.lastAvailabilityMessage {
		return
	}
	renderer.lastAvailabilityMessage = message
	renderer.insert(line)
}

func (renderer *Renderer) RenderContentPath(path engine.ContentPath) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	if !renderer.mainVisible(caps) {
		return
	}
	renderer.insert(formatContentPath(path, SelectSymbols(caps.Unicode)))
}

func (renderer *Renderer) RenderFallback(event engine.Fallback) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	symbols := SelectSymbols(caps.Unicode)
	if renderer.verbose && event.From == engine.TransportWebRTC && event.To == engine.TransportRelay && event.Failure.Code == engine.FailureDirectUnavailable {
		renderer.insert(statusLine(symbols.Warning, "Direct transfer stopped. Data is continuing over a relay.", terminalcanvas.StyleWarning))
		return
	}
	renderer.insert(formatFallback(event, symbols))
}

func (renderer *Renderer) RenderProgress(event engine.TransferProgress) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	snapshot := event.Snapshot
	renderer.lastProgress = snapshot
	renderer.hasLastProgress = true
	if !renderer.hasProgressIdentity || renderer.receiveOperation != event.Operation ||
		renderer.transferJob != event.Job {
		renderer.rate.reset()
		renderer.receiveOperation = event.Operation
		renderer.transferJob = event.Job
		renderer.hasProgressIdentity = true
		renderer.hasRedirectedDiscovery = false
	}

	if !caps.Interactive {
		if !renderer.verbose || renderer.hasRedirectedDiscovery && renderer.redirectedDiscovery == snapshot.Discovery {
			return
		}
		renderer.redirectedDiscovery = snapshot.Discovery
		renderer.hasRedirectedDiscovery = true
		renderer.insert(formatDiscoveryMilestone(snapshot, SelectSymbols(caps.Unicode)))
		return
	}

	estimate := renderer.rate.observe(renderer.clock.Now(), snapshot)
	renderer.canvas.ReplaceProgress(FormatProgress(snapshot, event.CapacityWaitVisible, ProgressMetrics{
		RateBytesPerSecond: estimate.bytesPerSecond,
		RateValid:          estimate.valid,
		RateStable:         estimate.stable,
	}, ProgressLayout{
		Columns:   caps.Columns,
		Unicode:   caps.Unicode,
		CellWidth: renderer.cellWidth,
	}))
}

func (renderer *Renderer) RenderWarning(failure engine.Failure) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	renderer.insert(statusLine(SelectSymbols(caps.Unicode).Warning, "Warning: "+failureReason(failure), terminalcanvas.StyleWarning))
}

func (renderer *Renderer) RenderSourceOmissions(summary catalog.SourceOmissions) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	renderer.insert(formatSourceOmissions(summary, SelectSymbols(caps.Unicode))...)
}

func (renderer *Renderer) RenderLaneAdopted(event engine.LaneAdopted) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	if !renderer.verbose {
		return
	}
	caps := renderer.capabilities.Snapshot()
	renderer.insert(formatLaneAdopted(event, SelectSymbols(caps.Unicode)))
}

func (renderer *Renderer) RenderDiagnostic(record diagnostics.Record) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	if !renderer.verbose {
		return
	}
	symbols := SelectSymbols(renderer.capabilities.Snapshot().Unicode)
	switch record.Name() {
	case "receive_admission_decision", "native_connectivity":
		if line, ok := connectionEvidence(record, symbols); ok {
			renderer.insert(line)
		}
	case "peer_attempt":
		renderer.insert(formatPeerAttempt(record, symbols))
	case "receiver_termination":
		if line, ok := formatReceiverTermination(record, symbols); ok {
			renderer.insert(line)
		}
	case "protocol_operation":
		if record.Payload().Get("stage").Text() == "receiver_failed" {
			renderer.insert(formatProtocolOperationFailure(record, symbols))
		}
	}
}

func (renderer *Renderer) RenderNetworkSetup(report platformsetup.StartupReport) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	if report.Decision.SuggestSetup() {
		renderer.insert(terminalcanvas.Plain("Network setup: wind setup network; dismiss: wind setup network --skip"))
	} else if renderer.verbose {
		renderer.insert(terminalcanvas.Plain("Network setup: " + report.Decision.String()))
	}
}

// RenderTracePath reports only local human state. The generated path is escaped
// before layout and is never modeled as a trace event, avoiding self-disclosure
// in the NDJSON artifact.
func (renderer *Renderer) RenderTracePath(path string) {
	if renderer == nil || path == "" {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	renderer.insert(terminalcanvas.Plain("Trace: " + escapedDisplay(path)))
}

func (renderer *Renderer) RenderTraceIncomplete(writerFailed bool) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	reason := " Diagnostic records were dropped."
	if writerFailed {
		reason = " Writing the trace failed."
	}
	symbols := SelectSymbols(renderer.capabilities.Snapshot().Unicode)
	renderer.insert(statusLine(symbols.Warning, "Warning: Trace is incomplete."+reason, terminalcanvas.StyleWarning))
}

// TraceOpenFailure classifies why a user-requested trace could not be opened.
// Only owner-safe categories are carried so renderers never echo provider text
// or the requested path.
type TraceOpenFailure uint8

const (
	// TraceOpenFailed is any failure without a more specific owner-safe category.
	TraceOpenFailed TraceOpenFailure = iota
	// TraceOpenExists means the exact --trace path already exists.
	TraceOpenExists
	// TraceOpenDirectoryUnavailable means the --trace-dir directory could not be created or written.
	TraceOpenDirectoryUnavailable
	// TraceOpenFileUnavailable means the --trace file could not be created.
	TraceOpenFileUnavailable
)

func (failure TraceOpenFailure) message() string {
	switch failure {
	case TraceOpenExists:
		return "The trace path already exists; prior evidence was preserved and command/output state was untouched. Choose a new --trace path, use --trace-dir, or omit tracing."
	case TraceOpenDirectoryUnavailable:
		return "The trace directory could not be created or written; command/output state was untouched. Check the --trace-dir path and its permissions, or omit tracing."
	case TraceOpenFileUnavailable:
		return "The trace file could not be created; command/output state was untouched. Check the --trace path, parent directory, and permissions, or omit tracing."
	default:
		return "The trace could not be opened; command/output state was untouched. Retry or omit tracing."
	}
}

func (renderer *Renderer) RenderTraceOpenFailure(failure TraceOpenFailure) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	symbols := SelectSymbols(renderer.capabilities.Snapshot().Unicode)
	renderer.finish(statusLine(symbols.Failure, "Error: "+failure.message(), terminalcanvas.StyleError))
}

// CommandKind distinguishes CLI command contracts when rendering terminal
// failures so guidance matches what the command is allowed to do.
type CommandKind uint8

const (
	CommandGet CommandKind = iota
	CommandShare
	CommandResumeRetry
)

func (renderer *Renderer) RenderCommandFailed(command CommandKind, failure engine.Failure) {
	renderer.RenderCommandFailure(CommandFailure{
		Command: command,
		Failure: failure,
	})
}

// RenderCommandFailure renders a terminal command error line (using
// OverrideMessage when non-empty) followed by any orthogonal secondary
// cleanup failure.
func (renderer *Renderer) RenderCommandFailure(result CommandFailure) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	symbols := SelectSymbols(renderer.capabilities.Snapshot().Unicode)
	renderer.finish(formatCommandFailure(result, symbols)...)
}

func (renderer *Renderer) RenderTransferResult(result TransferResult) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	last := renderer.lastProgress
	if caps.Interactive && result.Status == ResultSuccess &&
		renderer.hasLastProgress && last.Discovery == transfer.DiscoveryComplete &&
		last.CountersExact && last.DiscoveredBytes == 0 &&
		terminalFileOutcomes(last.FileOutcomes) >= last.DiscoveredFiles {
		renderer.canvas.ReplaceProgress(FormatProgress(
			last,
			false,
			ProgressMetrics{SuccessfulSettlement: true},
			ProgressLayout{
				Columns:   caps.Columns,
				Unicode:   caps.Unicode,
				CellWidth: renderer.cellWidth,
			},
		))
	}
	renderer.finish(formatTransferResult(result, SelectSymbols(caps.Unicode))...)
}

func (renderer *Renderer) RenderShareResult(result ShareResult) {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	caps := renderer.capabilities.Snapshot()
	renderer.finish(formatShareResult(result, SelectSymbols(caps.Unicode))...)
}

func (renderer *Renderer) FinishProgress() {
	if renderer == nil {
		return
	}
	renderer.mu.Lock()
	defer renderer.mu.Unlock()
	renderer.finish()
}
