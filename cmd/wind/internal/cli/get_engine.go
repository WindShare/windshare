package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"sync"

	"golang.org/x/term"

	"github.com/windshare/windshare/cmd/wind/internal/commandinput"
	"github.com/windshare/windshare/cmd/wind/internal/humanoutput"
	"github.com/windshare/windshare/cmd/wind/internal/resumecommand"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
)

// receiveReportContext carries CLI-owned invocation details that stay outside
// the platform-neutral engine result: typed --only spellings and the resolved
// absolute -o directory for printed recovery commands.
type receiveReportContext struct {
	selection       receiveSelection
	outputDirectory string
	taskID          engine.TaskID
}

func (a *App) receiveDependencies() engine.ReceiveDependencies {
	dependencies := a.engineConfig.Receive
	if a.clock != nil {
		dependencies.Clock = engineCommandClock{a.clock}
	}
	if a.receiverDial != nil {
		dependencies.ReceiverDial = a.receiverDial
	}
	if a.receiverPeerFactory != nil {
		dependencies.PeerFactory = a.receiverPeerFactory
	}
	// The legacy injection has no zero-comparable representation because it owns
	// clock and jitter functions. Nonzero options are used only by focused tests.
	if a.receiverRecoveryOptions.Clock != nil || a.receiverRecoveryOptions.TimeoutContext != nil || a.receiverRecoveryOptions.Jitter != nil || a.receiverRecoveryOptions.InitialWait != 0 || a.receiverRecoveryOptions.FastWindow != 0 || a.receiverRecoveryOptions.WaitTimeout != 0 {
		dependencies.Recovery = a.receiverRecoveryOptions
	}
	return dependencies
}

func (a *App) reportEngineReceive(result engine.TaskCompletion[engine.ReceiveResult], report receiveReportContext, runtime *commandRuntime, closeErr error) int {
	code := receiveExitCode(result)
	primaryErr := result.Err
	if code == ExitOK && closeErr != nil && !isNonGatingReceiveCleanupCloseErr(closeErr, report.taskID, result) {
		code = ExitFailure
		primaryErr = unreportedReceiveCloseErr(closeErr, report.taskID, result)
	}
	failure, hasFailure := engine.DescribeFailure(primaryErr)
	if !hasFailure && result.Outcome == engine.OutcomeCancelled {
		failure, hasFailure = engine.Failure{Code: engine.FailureCanceled}, true
	}
	cleanupFailure, cleanupScope := receiveCleanupFailure(result)
	if result.Outcome != engine.OutcomeSuccess {
		a.reportBlockedReceiveItems(result.Value.ItemFailures)
	}
	if hasFailure && failure.Code == engine.FailureRetainedOutputMissing {
		a.writeCompleteLine("Searched output directory: %q. Check -o, --only, and --operation, or use wind get to start a download.", result.Value.Destination)
	}
	a.reportReceiveRecovery(result.Value, report)
	if result.Value.Job.IsZero() {
		if hasFailure {
			var detail string
			if failure.Code == engine.FailureDeadline && engine.IsReceiveWaitExpired(primaryErr) {
				detail = humanoutput.ReceiveWaitTimeoutMessage(result.Value.Recovery)
			}
			runtime.stageCommandFailure(code, failure, detail, cleanupFailure, cleanupScope)
			return code
		}
		if cleanupFailure != nil {
			// command_failed traces require a primary failure object; carry a
			// sole gating cleanup failure there while rendering cleanup-scoped
			// copy once without a duplicate secondary line.
			runtime.stageCommandFailure(code, *cleanupFailure, humanoutput.CleanupFailureReason(*cleanupFailure, cleanupScope), nil, engine.ReceiveCleanupNone)
			return code
		}
		runtime.stageCommandFailure(code, engine.Failure{Code: engine.FailureUnexpected}, "", nil, engine.ReceiveCleanupNone)
		return code
	}
	transferResult := buildTransferResult(result, failure, hasFailure, cleanupFailure, cleanupScope)
	if code != ExitOK && transferResult.Status == humanoutput.ResultSuccess {
		// Preserve published destination, file counts, and connectivity metrics
		// while refusing to report a green completion when engine close or
		// inspection gating failed.
		transferResult.Status = humanoutput.ResultFailed
		if hasFailure {
			transferResult.Failure = &failure
		} else if transferResult.CleanupFailure == nil {
			fallback := engine.Failure{Code: engine.FailureUnexpected}
			transferResult.Failure = &fallback
		}
	}
	finalProgress := engine.TransferProgress{
		Operation:           result.Value.Operation,
		Job:                 result.Value.Job,
		Snapshot:            result.Value.Transfer.Progress,
		CapacityWaitVisible: false,
	}
	runtime.StageTransferResult(finalProgress, code, transferResult, result.Value.Connectivity)
	return code
}

func receiveExitCode(result engine.TaskCompletion[engine.ReceiveResult]) int {
	code := exitCodeForClass(result.FailureClass)
	// Only a completed receive task may exit 0; non-success outcomes such as
	// OutcomeCancelled carry FailureNone yet must never tell scripts the
	// download succeeded.
	if code == ExitOK && result.Outcome != engine.OutcomeSuccess {
		code = ExitFailure
	}
	// Inspection-gated outcomes forbid blind script retries or ignoring retained
	// local output state, so fail closed as ExitFailure while preserving the
	// primary failure in human output. Runtime-only cleanup failures leave
	// on-disk checkpoints intact and preserve primary exit codes.
	if result.Value.Recovery.NeedsInspection() {
		code = ExitFailure
	}
	return code
}

// isAlreadyReportedReceiveCleanupCloseErr reports whether Engine.Close returned
// solely this receive task's own TaskCleanupError, which reportEngineReceive
// already presents via Completion.CleanupError.
func isAlreadyReportedReceiveCleanupCloseErr(
	closeErr error,
	taskID engine.TaskID,
	result engine.TaskCompletion[engine.ReceiveResult],
) bool {
	if closeErr == nil || taskID == "" || result.CleanupError == nil {
		return false
	}
	return engine.IsOnlyTaskCleanupError(closeErr, taskID)
}

// unreportedReceiveCloseErr removes this receive task's own already-reported
// *TaskCleanupError from closeErr before primary failure classification so a
// structural engine close failure or another task's cleanup failure is never
// disguised as this task's cleanup error. Falls back to the full closeErr if
// stripping would leave nothing to classify.
func unreportedReceiveCloseErr(
	closeErr error,
	taskID engine.TaskID,
	result engine.TaskCompletion[engine.ReceiveResult],
) error {
	if closeErr == nil || taskID == "" || result.CleanupError == nil {
		return closeErr
	}
	if remaining := engine.WithoutTaskCleanupError(closeErr, taskID); remaining != nil {
		return remaining
	}
	return closeErr
}

// isNonGatingReceiveCleanupCloseErr reports whether closeErr only re-surfaces a
// non-inspection runtime/post-retirement cleanup warning already carried on
// result, so ExitOK and green completion remain intact while any engine-level
// structural close error still fails closed.
func isNonGatingReceiveCleanupCloseErr(
	closeErr error,
	taskID engine.TaskID,
	result engine.TaskCompletion[engine.ReceiveResult],
) bool {
	return isAlreadyReportedReceiveCleanupCloseErr(closeErr, taskID, result) &&
		!result.Value.Recovery.NeedsInspection() &&
		result.Value.CleanupScope == engine.ReceiveCleanupRuntime
}

// receiveCleanupFailure projects Completion.CleanupError alongside its
// teardown scope, failing closed to ReceiveCleanupOutput when a receive
// cleanup error lacks an explicit Runtime classification.
func receiveCleanupFailure(result engine.TaskCompletion[engine.ReceiveResult]) (*engine.Failure, engine.ReceiveCleanupScope) {
	if result.CleanupError == nil {
		return nil, engine.ReceiveCleanupNone
	}
	failure, ok := engine.DescribeFailure(result.CleanupError)
	if !ok {
		return nil, engine.ReceiveCleanupNone
	}
	if result.Value.CleanupScope == engine.ReceiveCleanupRuntime {
		return &failure, engine.ReceiveCleanupRuntime
	}
	return &failure, engine.ReceiveCleanupOutput
}

// secondaryCleanupFailure returns the independent teardown failure when a
// primary error already owns the main Reason line; cleanup-only failures are
// rendered as the primary cause via PrimaryOrCleanupError instead.
func secondaryCleanupFailure(primaryErr, cleanupErr error) *engine.Failure {
	if primaryErr == nil || cleanupErr == nil {
		return nil
	}
	failure, ok := engine.DescribeFailure(cleanupErr)
	if !ok {
		return nil
	}
	return &failure
}

func buildTransferResult(
	input engine.TaskCompletion[engine.ReceiveResult],
	failure engine.Failure,
	hasFailure bool,
	cleanupFailure *engine.Failure,
	cleanupScope engine.ReceiveCleanupScope,
) humanoutput.TransferResult {
	status := humanoutput.ResultFailed
	switch input.Outcome {
	case engine.OutcomeSuccess:
		status = humanoutput.ResultSuccess
	case engine.OutcomePartial:
		status = humanoutput.ResultPartial
	case engine.OutcomePaused:
		status = humanoutput.ResultPaused
	}
	if input.Outcome != engine.OutcomeSuccess && input.Value.Recovery.NeedsNewLink() {
		status = humanoutput.ResultStopped
	}
	r := input.Value.Transfer
	res := humanoutput.TransferResult{
		Status:               status,
		SourceDrift:          input.Value.Recovery.HasSourceDrift() || input.FailureClass == engine.FailureSourceDrift,
		Elapsed:              input.Value.Elapsed,
		Destination:          input.Value.Destination,
		DestinationAdjusted:  input.Value.DestinationAdjusted,
		NameAdjustments:      input.Value.NameAdjustments.Clone(),
		Files:                r.Progress.FileOutcomes,
		SourceOmittedEntries: r.Progress.SourceOmittedEntries,
		DirectoryFailures:    saturatingCount(len(r.Directories), r.OmittedDirectoryFailures),
		OmittedDiagnostics:   saturatingAddUint64(r.OmittedDirectoryFailures, r.OmittedFileFailures),
		PublishedBytes:       r.Progress.PublishedBytes,
		CountersExact:        r.Progress.CountersExact,
		CleanupFailure:       cleanupFailure,
		CleanupScope:         cleanupScope,
	}
	if input.Outcome != engine.OutcomeSuccess {
		if hasFailure {
			res.Failure = &failure
		} else if cleanupFailure == nil {
			fallback := engine.Failure{Code: engine.FailureUnexpected}
			res.Failure = &fallback
		}
	}
	return res
}

func saturatingCount(retained int, omitted uint64) uint64 {
	if retained < 0 || uint64(retained) > math.MaxUint64-omitted {
		return math.MaxUint64
	}
	return uint64(retained) + omitted
}

func saturatingAddUint64(left, right uint64) uint64 {
	if right > math.MaxUint64-left {
		return math.MaxUint64
	}
	return left + right
}

func (a *App) reportReceiveTask(result engine.TaskResult[engine.ReceiveResult], report receiveReportContext, runtime *commandRuntime, closeErr error) int {
	runtime.AddDropped(result.Observations.CapacityDropped)
	return a.reportEngineReceive(result.Completion, report, runtime, closeErr)
}

func (a *App) reportReceiveRetention(result engine.ReceiveResult) {
	removed := result.StoppedCheckpointsRemoved
	switch {
	case removed == 1:
		a.writeCompleteLine("Cleared local progress for one unfinished download. Completed files were kept.")
	case removed > 1:
		a.writeCompleteLine("Cleared local progress for %d unfinished downloads. Completed files were kept.", removed)
	case result.Recovery.Retention == engine.ReceiveRetentionDiscarded:
		a.writeCompleteLine("Unfinished owned output was discarded; completed files were kept.")
	case hasReusableCheckpoints(result.Recovery):
		if line, ok := humanoutput.FormatRetainedProgress(result.Transfer.Progress); ok {
			a.writeCompleteLine("%s", line)
		}
	}
}

func (a *App) reportReceiveRecovery(result engine.ReceiveResult, report receiveReportContext) {
	outputDir := recoveryOutputDirectoryArg(report.outputDirectory, hostShellIsWindows())
	recovery := result.Recovery
	a.reportReceiveRetention(result)
	if recovery.Retention == engine.ReceiveRetentionCleanupReview {
		a.writeCompleteLine("%s", resumecommand.CleanupReviewMessage(result.Operation))
	}
	selectionPossiblySkipped := a.reportMissingSelection(result.MissingSelections, report.selection)
	if recovery.ShareStopped() {
		a.reportStoppedReceiveRecovery(result, outputDir)
		return
	}
	if recovery.SourceExhausted() {
		a.writeCompleteLine(changedSourceGuidance)
		if recovery.NeedsInspection() {
			if recovery.Retention.HasRetainedOutput() {
				a.writeCompleteLine("Inspect the reported failure before removing saved progress.")
			} else {
				a.writeCompleteLine("Inspect the reported failure.")
			}
		}
		a.reportRetainedOperationCleanup(result, outputDir)
		return
	}
	// SourceDriftPartial is orthogonal to local inspection, cleanup, and
	// selection outcomes; emit its new-link note before early returns.
	if recovery.HasSourceDrift() {
		a.writeCompleteLine(partialSourceChangeNote)
	}
	if recovery.CleanupPending() {
		if recovery.Retention == engine.ReceiveRetentionCleanupReview {
			a.reportRetainedOperationCleanup(result, outputDir)
			return
		}
		if retainsOnlyScratchDirectory(result) {
			a.writeCompleteLine("Scratch directory cleanup did not finish. Inspect the reported failure before removing it.")
		} else {
			a.writeCompleteLine("Unfinished output cleanup did not finish. Inspect the reported failure before removing saved progress.")
		}
		a.reportRetainedOperationCleanup(result, outputDir)
		return
	}
	if recovery.NeedsInspection() {
		a.reportInspectionReceiveRecovery(result, outputDir)
		return
	}
	switch recovery.Reason {
	case engine.ReceiveRecoverySelectionMissing:
		if selectionPossiblySkipped {
			a.writeCompleteLine("If you find a typo, correct --only and run wind get again.")
			a.writeCompleteLine("If a path is correct, ask the sender to check for a skipped item or parent folder and share again.")
		} else {
			a.writeCompleteLine("Correct --only and run wind get with the intended selection.")
		}
		a.reportRetainedOperationCleanup(result, outputDir)
	case engine.ReceiveRecoveryInvalidRequest:
		a.writeCompleteLine("Correct the request before starting another download.")
		a.reportRetainedOperationCleanup(result, outputDir)
	default:
		if recovery.Retention == engine.ReceiveRetentionCheckpoints && recovery.Retryable() {
			a.reportRetryInstructions(result, outputDir)
		} else {
			a.reportRetainedOperationCleanup(result, outputDir)
		}
	}
}

func (a *App) reportRetryInstructions(result engine.ReceiveResult, outputDir shellArgument) {
	if f := result.Transfer.Progress.FileOutcomes; f.CollisionFiles != 0 || f.RevisionConflictFiles != 0 ||
		f.CheckpointInvalidFiles != 0 || f.OwnedObjectUnknownFiles != 0 {
		a.writeCompleteLine("Other files keep their saved progress. Run wind resume list -o %s to locate blocked files.", outputDir)
		if f.RevisionConflictFiles != 0 {
			a.writeCompleteLine("To replace only the older file version, add --restart-file <restart_id> to the retry command.")
		}
		if f.CheckpointInvalidFiles != 0 || f.OwnedObjectUnknownFiles != 0 {
			a.writeCompleteLine("Restore the original temporary file or move the disputed file aside before retrying.")
		}
	}
	a.writeCompleteLine("Retry with wind resume retry -o %s --operation %x and the same link and selection.", outputDir, result.Operation.Bytes())
}

func (a *App) reportInspectionReceiveRecovery(result engine.ReceiveResult, outputDir shellArgument) {
	recovery := result.Recovery
	switch {
	case recovery.RetryableAfterInspection() && hasOwnedRetainedOutput(result):
		// Keep NeedsInspection from advising an unconditional wind resume retry
		// while bridging saved-partials recovery and optional discard cleanup.
		a.writeCompleteLine("Inspect the reported failure before retrying or removing saved progress.")
	case recovery.RetryableAfterInspection():
		a.writeCompleteLine("Inspect the reported failure before retrying.")
	default:
		a.writeCompleteLine("Inspect the reported failure.")
	}
	if !result.BlockingOperation.IsZero() && recovery.Retention == engine.ReceiveRetentionNone {
		a.writeCompleteLine("Look for operation ID %x in: wind resume list -o %s", result.BlockingOperation.Bytes(), outputDir)
		return
	}
	a.reportRetainedOperationCleanup(result, outputDir)
}

func (a *App) reportStoppedReceiveRecovery(result engine.ReceiveResult, outputDir shellArgument) {
	if result.Recovery.NeedsInspection() {
		if result.Recovery.Retention.HasRetainedOutput() {
			a.writeCompleteLine("The share has stopped. Inspect the reported failure before removing saved progress.")
		} else {
			a.writeCompleteLine("The share has stopped. Inspect the reported failure.")
		}
	}
	a.reportRetainedOperationCleanup(result, outputDir)
}

const (
	changedSourceLabel      = "changed at the source"
	changedSourceStopped    = "The changed items cannot be finished from this link."
	changedSourceGuidance   = changedSourceStopped + " Ask the sender to share again and download the new link."
	partialSourceChangeNote = "Items " + changedSourceLabel + " need a new link from the sender."
)

// hasReusableCheckpoints reports whether retained checkpoints belong to a
// request that can still resume (immediately or after inspecting a local
// failure), distinguishing reusable RestartReusableBytes from terminal scratch
// state that can only be discarded.
func hasReusableCheckpoints(recovery engine.ReceiveRecoveryOutcome) bool {
	return recovery.Retention == engine.ReceiveRetentionCheckpoints && recovery.RetryableAfterInspection()
}

func hasOwnedRetainedOutput(result engine.ReceiveResult) bool {
	return result.Recovery.Retention.HasRetainedOutput() && !result.Operation.IsZero()
}

// retainsOnlyScratchDirectory reports whether every discovered or matched file
// is already published, leaving only a leftover scratch directory to remove.
func retainsOnlyScratchDirectory(result engine.ReceiveResult) bool {
	switch result.Recovery.Reason {
	case engine.ReceiveRecoveryTransferCompleted, engine.ReceiveRecoverySourceOmitted:
		return true
	case engine.ReceiveRecoverySelectionMissing:
		return result.Transfer.OnlyMissingSelectionTargets()
	default:
		return false
	}
}

func (a *App) reportRetainedOperationCleanup(result engine.ReceiveResult, outputDir shellArgument) {
	if !hasOwnedRetainedOutput(result) {
		return
	}
	a.writeCompleteLine("Look for operation ID %x in: wind resume list -o %s", result.Operation.Bytes(), outputDir)
	if retainsOnlyScratchDirectory(result) {
		a.writeCompleteLine("To remove its scratch directory, run wind resume discard -o %s --item <N> in an interactive terminal.", outputDir)
		return
	}
	a.writeCompleteLine("To remove its unfinished output, run wind resume discard -o %s --item <N> in an interactive terminal.", outputDir)
}

// maxReportedMissingSelections keeps a long mistyped selection from flooding
// the terminal; the first lines are enough to show the shared mistake.
const maxReportedMissingSelections = 20

// Keep the first spelling and argument order even when the catalog uses a
// normalized path. Only the directory count is known, never the skipped names.
func (a *App) reportMissingSelection(missing []transfer.MissingSelection, selection receiveSelection) bool {
	if len(missing) == 0 {
		return false
	}
	absent := make(map[string]transfer.DirectoryOmission, len(missing))
	for _, item := range missing {
		absent[item.Path] = item.PossibleOmission
	}
	a.writeCompleteLine("Not found in this share:")
	shown := 0
	var directories []transfer.DirectoryOmission
	hiddenSkip := false
	report := func(path, typed string) {
		omission, found := absent[path]
		if !found {
			return
		}
		delete(absent, path)
		if shown == maxReportedMissingSelections {
			hiddenSkip = hiddenSkip || omission.OmittedChildren != 0
			return
		}
		shown++
		if omission.OmittedChildren == 0 {
			a.writeCompleteLine("  --only %q", typed)
			return
		}
		a.writeCompleteLine("  --only %q (possibly skipped)", typed)
		// Several paths can point into one skipped directory. Its count belongs
		// to the listing, so report it once, in first-visible-path order.
		if !slices.Contains(directories, omission) {
			directories = append(directories, omission)
		}
	}
	for i, path := range selection.paths {
		report(path, selection.typed[i])
	}
	// A recovered operation can lack the original command-line spelling.
	for _, item := range missing {
		report(item.Path, item.Path)
	}
	if omitted := len(missing) - shown; omitted > 0 {
		a.writeCompleteLine("  %d more omitted.", omitted)
		if hiddenSkip {
			a.writeCompleteLine("Some paths not shown may be affected by skipped items.")
		}
	}
	for _, directory := range directories {
		a.writeCompleteLine("%s", humanoutput.FormatSkippedChildren(directory.DirectoryPath, directory.OmittedChildren))
	}
	a.writeCompleteLine("%s and are case-sensitive.", selectionPathHint)
	return len(directories) != 0 || hiddenSkip
}

func receiveRecoveryChoices(pause engine.ReceivePause) (string, string) {
	var choices, keys []string
	for _, option := range []struct {
		action     engine.ReceiveRecoveryAction
		label, key string
	}{
		{engine.ReceiveRecoveryRetry, "retry", "r"},
		{engine.ReceiveRecoveryDiscard, "discard unfinished output", "d"},
		{engine.ReceiveRecoveryExit, "exit", "e"},
	} {
		if pause.Allows(option.action) {
			choices, keys = append(choices, option.label), append(keys, option.key)
		}
	}
	return strings.Join(choices, ", "), strings.Join(keys, "/")
}

func parseReceiveRecoveryAction(pause engine.ReceivePause, input string) (engine.ReceiveRecoveryAction, bool) {
	var action engine.ReceiveRecoveryAction
	switch strings.ToLower(strings.TrimSpace(input)) {
	case "r", "retry":
		action = engine.ReceiveRecoveryRetry
	case "d", "discard":
		action = engine.ReceiveRecoveryDiscard
	case "e", "exit", "":
		action = engine.ReceiveRecoveryExit
	default:
		return 0, false
	}
	return action, pause.Allows(action)
}

type receivePausePrompt func(context.Context, engine.ReceivePause) (engine.ReceiveRecoveryAction, error)

type receivePauseDecision struct {
	action engine.ReceiveRecoveryAction
	err    error
}

type receivePauseRequest struct {
	ctx   context.Context
	pause engine.ReceivePause
	reply chan receivePauseDecision
}

// receivePauseCoordinator keeps terminal ownership on the observation loop
// goroutine. The engine invokes OnPause from its task worker while observations
// may still sit buffered in the stream; marshaling prompts onto the consumer
// loop guarantees pending progress drains and FinishProgress runs before stdin
// interaction begins.
type receivePauseCoordinator struct {
	requests  chan receivePauseRequest
	done      chan struct{}
	closeOnce sync.Once
	prompt    receivePausePrompt
}

func newReceivePauseCoordinator(prompt receivePausePrompt) *receivePauseCoordinator {
	if prompt == nil {
		return nil
	}
	return &receivePauseCoordinator{
		requests: make(chan receivePauseRequest),
		done:     make(chan struct{}),
		prompt:   prompt,
	}
}

func (c *receivePauseCoordinator) handler() receivePausePrompt {
	if c == nil {
		return nil
	}
	return c.requestPause
}

func (c *receivePauseCoordinator) close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() { close(c.done) })
}

func (c *receivePauseCoordinator) requestPause(ctx context.Context, pause engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
	if err := ctx.Err(); err != nil {
		return engine.ReceiveRecoveryExit, err
	}
	req := receivePauseRequest{
		ctx:   ctx,
		pause: pause,
		reply: make(chan receivePauseDecision, 1),
	}
	select {
	case c.requests <- req:
	case <-ctx.Done():
		return engine.ReceiveRecoveryExit, ctx.Err()
	case <-c.done:
		return engine.ReceiveRecoveryExit, nil
	}
	select {
	case decision := <-req.reply:
		return decision.action, decision.err
	case <-ctx.Done():
		return engine.ReceiveRecoveryExit, ctx.Err()
	case <-c.done:
		return engine.ReceiveRecoveryExit, nil
	}
}

func observeReceive(observations <-chan engine.Observation, runtime *commandRuntime, pause *receivePauseCoordinator) {
	var requests <-chan receivePauseRequest
	if pause != nil {
		defer pause.close()
		requests = pause.requests
	}
	for observations != nil {
		select {
		case value, ok := <-observations:
			if !ok {
				observations = nil
				continue
			}
			runtime.ObserveEngine(value)
		case req := <-requests:
			observations = drainPendingObservations(observations, runtime)
			runtime.FinishProgress()
			if err := req.ctx.Err(); err != nil {
				req.reply <- receivePauseDecision{action: engine.ReceiveRecoveryExit, err: err}
				continue
			}
			action, err := pause.prompt(req.ctx, req.pause)
			req.reply <- receivePauseDecision{action: action, err: err}
		}
	}
}

func drainPendingObservations(observations <-chan engine.Observation, runtime *commandRuntime) <-chan engine.Observation {
	for observations != nil {
		select {
		case value, ok := <-observations:
			if !ok {
				return nil
			}
			runtime.ObserveEngine(value)
		default:
			return observations
		}
	}
	return nil
}

func (a *App) interactiveReceivePause() *receivePauseCoordinator {
	input, inputOK := a.Stdin.(interface{ Fd() uintptr })
	output, outputOK := a.Stderr.(interface{ Fd() uintptr })
	if !inputOK || !outputOK || !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(output.Fd())) {
		return nil
	}
	reader := bufio.NewReader(a.Stdin)
	return newReceivePauseCoordinator(func(ctx context.Context, pause engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
		return a.promptReceiveRecovery(ctx, reader, pause)
	})
}

func (a *App) promptReceiveRecovery(ctx context.Context, reader *bufio.Reader, pause engine.ReceivePause) (engine.ReceiveRecoveryAction, error) {
	if err := ctx.Err(); err != nil {
		return engine.ReceiveRecoveryExit, err
	}
	retained, ok := humanoutput.FormatRetainedProgress(pause.Transfer.Progress)
	if !ok && pause.Allows(engine.ReceiveRecoveryDiscard) {
		// A pre-transfer failure can still leave the previous operation at risk.
		retained = humanoutput.UncheckedProgress
	}
	if retained != "" {
		a.writeCompleteLine("Download paused: %s. %s", receivePauseReason(pause), retained)
	} else {
		a.writeCompleteLine("Download paused: %s.", receivePauseReason(pause))
	}
	a.reportBlockedReceiveItems(pause.ItemFailures)
	if message := humanoutput.RelayCooldownMessage(pause.RelayRetryAfter); message != "" {
		a.writeCompleteLine("%s", message)
	}
	if pause.Allows(engine.ReceiveRecoveryRetry) && pause.Recovery.HasSourceDrift() {
		a.writeCompleteLine("%s Retry can finish the rest.", partialSourceChangeNote)
	}
	for {
		if err := ctx.Err(); err != nil {
			return engine.ReceiveRecoveryExit, err
		}
		choices, keys := receiveRecoveryChoices(pause)
		a.writeCompleteLine("Choose %s [%s]:", choices, keys)
		line, err := commandinput.ReadLine(ctx, reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return engine.ReceiveRecoveryExit, nil
			}
			return engine.ReceiveRecoveryExit, err
		}
		if action, allowed := parseReceiveRecoveryAction(pause, line); allowed {
			return action, nil
		}
	}
}

func receivePauseReason(pause engine.ReceivePause) string {
	switch pause.Recovery.Reason {
	case engine.ReceiveRecoveryCollision:
		return "a destination collision. Check the existing file before retrying"
	case engine.ReceiveRecoveryOwnershipUnknown:
		return "blocked output ownership; unknown objects will remain untouched"
	case engine.ReceiveRecoveryCheckpointRevisionConflict:
		return "a checkpoint revision conflict; prior verified progress remains isolated"
	}
	if pause.Failure.Valid() {
		return strings.TrimSuffix(humanoutput.FailureReason(pause.Failure), ".")
	}
	return "the transfer could not finish"
}

const (
	unknownFileFailureReason    = "failed"
	outputFailureFileReason     = "output failure"
	transferFailureFileReason   = "transfer failure"
	sourceUnavailableFileReason = "source unavailable"
	shareStoppedFileReason      = "share stopped"
	directoryUnavailableReason  = "directory unavailable"
)

func receiveFileFailureLabel(item engine.ReceiveFileFailure) string {
	switch item.Kind {
	case engine.ReceiveFileFailureItemBlocked:
		if !item.ItemBlock.Valid() {
			return unknownFileFailureReason
		}
		switch item.ItemBlock {
		case transfer.ItemBlockOwnedObjectUnknown, transfer.ItemBlockOwnershipUnknown:
			return "staged data could not be verified for resume"
		default:
			return item.ItemBlock.DiagnosticName()
		}
	case engine.ReceiveFileFailureCollision:
		return "destination collision"
	case engine.ReceiveFileFailureOutput:
		return outputFailureFileReason
	case engine.ReceiveFileFailureSourceChanged:
		return changedSourceLabel
	case engine.ReceiveFileFailureSourceUnavailable:
		return sourceUnavailableFileReason
	case engine.ReceiveFileFailureShareStopped:
		return shareStoppedFileReason
	case engine.ReceiveFileFailureTimedOut:
		return "timed out"
	case engine.ReceiveFileFailureInterrupted:
		return "interrupted"
	case engine.ReceiveFileFailureTransfer:
		return transferFailureFileReason
	default:
		return unknownFileFailureReason
	}
}

func receiveDirectoryFailureLabel(item engine.ReceiveDirectoryFailure) string {
	switch item.Kind {
	case engine.ReceiveDirectoryFailureSourceChanged:
		return changedSourceLabel
	case engine.ReceiveDirectoryFailureOutput:
		return outputFailureFileReason
	default:
		return directoryUnavailableReason
	}
}

// Job diagnostics are already bounded by the transfer; never rebuild a manifest
// merely to explain why a user needs to intervene.
func (a *App) reportBlockedReceiveItems(items engine.ReceiveItemFailures) {
	for _, item := range items.Files {
		a.writeCompleteLine("  %q: %s", item.Path, receiveFileFailureLabel(item))
	}
	for _, item := range items.Directories {
		a.writeCompleteLine("  %q: %s", item.Path, receiveDirectoryFailureLabel(item))
	}
	if items.Omitted != 0 {
		a.writeCompleteLine("  %d additional affected items omitted; inspect the recovery inventory.", items.Omitted)
	}
}
