package desktop

import (
	"context"
	"errors"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/host/desktop/internal/filereview"
)

type receiveTaskHandle interface {
	ID() engine.TaskID
	Snapshot() engine.ReceiveSnapshot
	Changes() <-chan struct{}
	Done() <-chan struct{}
	Observations() <-chan engine.Observation
	Cancel()
}

type receiveRestartRequest struct {
	sessionID    string
	capability   link.Link
	connectivity engine.ConnectivityPolicy
}

type receiveTransferRecord struct {
	id                  string
	attempt             uint64
	startedAttempt      uint64
	hasRequestDigest    bool
	requestDigest       downloadDigest
	sessionID           string
	shareInstance       catalog.ShareInstance
	singleFileShare     bool
	capability          link.Link
	connectivity        engine.ConnectivityPolicy
	only                []string
	selection           *transfer.SelectionRules
	selectionRules      transfer.SelectionRules
	displayName         string
	displayKind         string
	destinationRoot     string
	destination         string
	destinationAdjusted bool
	createdAt           time.Time
	receiveOpID         receivecontract.OperationID
	recoveryVersion     uint64
	originalScope       receivecontract.RecoveryScope
	pendingStops        []engine.ReceiveStopEvidence
	state               ReceiveTransferState
	contentPath         engine.ContentPath
	discoveredFiles     uint64
	discoveredBytes     uint64
	receiveProgress
	bytesPerSecond           uint64
	discoveryComplete        bool
	countersExact            bool
	sourceOmittedEntries     uint64
	continuation             ReceiveContinuation
	attention                string
	hasSourceDrift           bool
	canRetry                 bool
	retryableAfterInspection bool
	needsInspection          bool
	retention                engine.ReceiveProgressRetention
	// retainedOrigin marks rows materialized from cross-restart checkpoints that
	// were never resumed in this session (e.g. auto-retired on ShareStopped) so
	// they stay in Transfers without attaching to the live Receive stage.
	retainedOrigin       bool
	discardKind          receiveDiscardKind
	discardPrompt        *DiscardPrompt
	pauseRequested       bool
	err                  *Failure
	cleanupErr           *Failure
	cleanupScope         engine.ReceiveCleanupScope
	conflicts            filereview.Inventory
	itemFailures         receiveItemFailures
	nameAdjustmentsCount uint64

	admitting       bool
	activeAdmission engine.ReceiveOutputAdmission
	admitCancel     context.CancelFunc
	task            receiveTaskHandle
	attachedSession *receiveSessionRecord
	restartOnSettle *receiveRestartRequest
}

func (tr *receiveTransferRecord) running() bool {
	return tr.admitting || tr.task != nil
}

func (tr *receiveTransferRecord) discarding() bool {
	return tr.discardKind != receiveDiscardNone
}

func (tr *receiveTransferRecord) hasLocalFault() bool {
	return tr.err != nil || tr.hasOutputCleanupError() || tr.needsInspection || tr.attention != ""
}

func (tr *receiveTransferRecord) clearErrors() {
	tr.err = nil
	tr.clearCleanupError()
}

func (tr *receiveTransferRecord) clearCleanupError() {
	tr.cleanupErr = nil
	tr.cleanupScope = engine.ReceiveCleanupNone
}

func (tr *receiveTransferRecord) setCleanupError(f *Failure, scope engine.ReceiveCleanupScope) {
	if f == nil {
		tr.clearCleanupError()
		return
	}
	tr.cleanupErr = f
	if scope == engine.ReceiveCleanupRuntime {
		tr.cleanupScope = engine.ReceiveCleanupRuntime
		return
	}
	// Fail closed on unclassified cleanup errors so on-disk safety is preserved.
	tr.cleanupScope = engine.ReceiveCleanupOutput
}

func (tr *receiveTransferRecord) hasOutputCleanupError() bool {
	return tr.cleanupErr != nil && tr.cleanupScope != engine.ReceiveCleanupRuntime
}

func (tr *receiveTransferRecord) hasOutputNeedsAttentionError() bool {
	return (tr.err != nil && tr.err.EngineCode == string(engine.FailureOutputNeedsAttention)) ||
		(tr.cleanupErr != nil && tr.cleanupErr.EngineCode == string(engine.FailureOutputNeedsAttention))
}

func (a *Application) receivePauseLocked(request Request) error {
	tr, ok := a.receives[request.OperationID]
	if !ok {
		return errors.New("receive transfer not found")
	}
	if !tr.running() {
		a.logReceiveCommandIdempotent("receive_pause", request.OperationID, "already_inactive", tr.state)
		return nil
	}
	if tr.pauseRequested && tr.restartOnSettle == nil {
		a.logReceiveCommandIdempotent("receive_pause", request.OperationID, "already_pausing", tr.state)
		return nil
	}
	tr.pauseRequested = true
	tr.restartOnSettle = nil
	tr.state = ReceiveTransferPausing
	tr.bytesPerSecond = 0
	if tr.admitCancel != nil {
		tr.admitCancel()
	}
	if tr.task != nil {
		tr.task.Cancel()
	}
	return nil
}

func (a *Application) receiveResumeLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	overrideConn, hasOverride, err := parseOptionalConnectivity(request.Receive)
	if err != nil {
		return err
	}
	tr, ok := a.receives[request.OperationID]
	if !ok {
		if ret := a.retainedOps[request.OperationID]; ret != nil {
			return a.promoteRetainedTransferLocked(ret, overrideConn, hasOverride, request.RestartCheckpoint)
		}
		return errors.New("receive transfer not found")
	}
	if tr.running() && !tr.pauseRequested && (!hasOverride || tr.connectivity == overrideConn) {
		a.logReceiveCommandIdempotent("receive_resume", request.OperationID, "already_running", tr.state)
		return nil
	}
	if tr.state == ReceiveTransferCompleted {
		a.logReceiveCommandIdempotent("receive_resume", request.OperationID, "already_completed", tr.state)
		return nil
	}
	if err := a.checkReceiveRestartableLocked(tr, "receive transfer cannot be resumed because the share ended"); err != nil {
		return err
	}
	if tr.needsInspection && (request.RestartCheckpoint != "" || !tr.retention.HasRetainedOutput() && tr.hasOutputNeedsAttentionError()) {
		return receiveNeedsAttentionError()
	}
	if !tr.canRetry {
		return errors.New("receive transfer cannot be resumed")
	}
	if hasOverride {
		tr.connectivity = overrideConn
	}
	candidate := a.findAttachableSessionLocked(tr.sessionID, tr.shareInstance, tr.connectivity)
	if candidate != nil {
		tr.sessionID = candidate.id
	}
	a.resetReceiveForRestartLocked(tr)
	a.launchReceiveTransferLocked(tr, tr.resumeRequest(request.RestartCheckpoint), candidate)
	return nil
}

func (a *Application) admitReceiveRedownloadLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	overrideConn, hasOverride, err := parseOptionalConnectivity(request.Receive)
	if err != nil {
		return err
	}
	tr, ok := a.receives[request.OperationID]
	if !ok {
		return errors.New("receive transfer not found")
	}
	connectivityMatches := !hasOverride || tr.connectivity == overrideConn
	if tr.discardKind == receiveDiscardForRedownload && connectivityMatches {
		a.logReceiveCommandIdempotent("receive_redownload", request.OperationID, "already_discarding_for_redownload", tr.state)
		return nil
	}
	if tr.running() && !tr.pauseRequested && tr.activeAdmission == engine.ReceiveRedownload && connectivityMatches {
		a.logReceiveCommandIdempotent("receive_redownload", request.OperationID, "already_running_redownload", tr.state)
		return nil
	}
	if tr.state == ReceiveTransferCompleted {
		a.logReceiveCommandIdempotent("receive_redownload", request.OperationID, "already_completed", tr.state)
		return nil
	}
	if err := a.checkReceiveRestartableLocked(tr, "share has ended"); err != nil {
		return err
	}
	if tr.needsInspection && !tr.retention.HasRetainedOutput() {
		if tr.hasOutputNeedsAttentionError() {
			return receiveNeedsAttentionError()
		}
		return errors.New("receive transfer requires inspection before redownloading")
	}
	oldOpID := tr.receiveOpID
	policy, err := request.discardPolicy(oldOpID)
	if err != nil {
		return err
	}
	previousConnectivity := tr.connectivity
	if hasOverride {
		tr.connectivity = overrideConn
	}
	// A redownload can fail during cleanup, before the engine is started.
	tr.attempt++
	oldRoot := tr.destinationRoot
	needsDiscard := tr.retention.HasRetainedOutput() && !oldOpID.IsZero() && a.deps.discardReceive != nil
	if needsDiscard {
		// Retire the replaced unresumable scratch operation before starting a
		// fresh redownload so temporary files are never silently stranded.
		prevState := tr.state
		tr.discardKind = receiveDiscardForRedownload
		tr.discardPrompt = nil
		tr.state = ReceiveTransferPreparing
		a.work.Go(func() {
			report, discardErr := a.deps.discardReceive(a.lifetime, oldRoot, oldOpID, policy)
			a.mu.Lock()
			defer a.mu.Unlock()
			a.settleRedownloadDiscardLocked(tr, oldOpID, request.ID, prevState, previousConnectivity, report, discardErr)
		})
		return nil
	}
	a.startFreshRedownloadLocked(tr)
	return nil
}

func (a *Application) checkReceiveRestartableLocked(tr *receiveTransferRecord, stoppedMessage string) error {
	if tr.running() || tr.discarding() {
		return errors.New("receive transfer is busy")
	}
	if tr.continuation == ReceiveContinuationShareStopped || a.isShareInstanceStoppedLocked(tr.shareInstance) {
		return requestError{code: "share_stopped", err: errors.New(stoppedMessage)}
	}
	if tr.continuation == ReceiveContinuationSourceChanged || a.isSingleFileSourceChangedInstanceLocked(tr.shareInstance) {
		return receiveNeedsNewLinkError()
	}
	if tr.continuation == ReceiveContinuationReopenNeeded {
		return errors.New("reopen the matching share to continue this download")
	}
	if tr.attention != "" {
		return receiveNeedsAttentionError()
	}
	return nil
}

func (tr *receiveTransferRecord) disableContinuation(continuation ReceiveContinuation) {
	tr.continuation = continuation
	tr.canRetry = false
	tr.retryableAfterInspection = false
	tr.restartReusableBytes = 0
}

func (tr *receiveTransferRecord) clearRetainedProgress() {
	tr.conflicts = filereview.Inventory{}
	tr.retention = engine.ReceiveRetentionNone
	tr.keepDeliveries()
}

func (a *Application) refreshLinkExhaustedContinuationLocked(tr *receiveTransferRecord) {
	if tr.continuation == ReceiveContinuationShareStopped || a.isShareInstanceStoppedLocked(tr.shareInstance) {
		tr.disableContinuation(ReceiveContinuationShareStopped)
	} else if tr.continuation == ReceiveContinuationSourceChanged || a.isSingleFileSourceChangedInstanceLocked(tr.shareInstance) {
		tr.disableContinuation(ReceiveContinuationSourceChanged)
	}
}

func (a *Application) settleRedownloadDiscardLocked(
	tr *receiveTransferRecord,
	oldOpID receivecontract.OperationID,
	requestID string,
	prevState ReceiveTransferState,
	previousConnectivity engine.ConnectivityPolicy,
	report recovery.DiscardReport,
	discardErr error,
) {
	tr.discardKind = receiveDiscardNone
	if a.closing || a.receives[tr.id] != tr {
		return
	}
	// Supersede pre-discard scans before releasing ownership of oldOpID.
	// Otherwise a late result could resurrect the retired row.
	a.reconcileRetainedOperationsLocked(tr.destinationRoot, oldOpID)
	outcome := classifyReceiveDiscard(report, discardErr)
	if outcome != receiveDiscardConfirmationRequired {
		tr.clearErrors()
	}
	switch outcome {
	case receiveDiscardConfirmationRequired:
		tr.connectivity = previousConnectivity
		tr.discardPrompt = a.discardPrompt(requestID, "receive_redownload", tr.id, oldOpID)
		tr.state = prevState
		tr.checkpoint = checkpointPresent
		a.refreshLinkExhaustedContinuationLocked(tr)
		a.snapshotLocked()
		return
	case receiveDiscardIncomplete:
		a.refreshLinkExhaustedContinuationLocked(tr)
		a.applyReceiveDiscardIncompleteLocked(tr, report)
		if tr.state == ReceiveTransferPreparing {
			tr.state = ReceiveTransferFailed
		}
		a.snapshotLocked()
		return
	case receiveDiscardFailed:
		a.refreshLinkExhaustedContinuationLocked(tr)
		f := engineFailure(receiveDiscardFailedCode, discardErr)
		tr.setCleanupError(f, engine.ReceiveCleanupOutput)
		tr.state = restoredRedownloadFailureState(tr, prevState)
		a.logReceiveRedownloadDiscardFailed(tr.id, oldOpID, f)
		a.snapshotLocked()
		return
	case receiveDiscardRetired:
		if discardErr != nil {
			a.logDiscardSettledWithError(tr.id, oldOpID, report.Status, discardErr)
		}
		tr.receiveOpID = receivecontract.OperationID{}
		tr.clearRetainedProgress()
	}
	a.refreshLinkExhaustedContinuationLocked(tr)
	if tr.continuation.cannotContinueOnLink() {
		tr.state = ReceiveTransferFailed
		if tr.continuation == ReceiveContinuationShareStopped {
			tr.err = &Failure{
				Code:       "share_stopped",
				EngineCode: string(engine.FailureShareStopped),
				Message:    "share has ended",
			}
			tr.clearCleanupError()
		} else {
			tr.clearErrors()
		}
		a.snapshotLocked()
		return
	}
	a.startFreshRedownloadLocked(tr)
	a.snapshotLocked()
}

func restoredRedownloadFailureState(tr *receiveTransferRecord, prevState ReceiveTransferState) ReceiveTransferState {
	if tr.continuation.cannotContinueOnLink() {
		return stoppedPausedTransferState(tr.publishedFiles, true)
	}
	switch prevState {
	case ReceiveTransferPaused, ReceiveTransferPartial, ReceiveTransferFailed:
		return prevState
	default:
		return ReceiveTransferFailed
	}
}

func (a *Application) startFreshRedownloadLocked(tr *receiveTransferRecord) {
	tr.receiveOpID = receivecontract.OperationID{}
	tr.originalScope = receivecontract.RecoveryScope{}
	tr.clearRetainedProgress()
	tr.receiveProgress = receiveProgress{}
	a.resetReceiveForRestartLocked(tr)
	candidate := a.findAttachableSessionLocked(tr.sessionID, tr.shareInstance, tr.connectivity)
	if candidate != nil {
		tr.sessionID = candidate.id
	}
	a.startReceiveEngineLocked(tr, engine.ReceiveRequest{Admission: engine.ReceiveRedownload}, candidate)
}

func (a *Application) resetReceiveForRestartLocked(tr *receiveTransferRecord) {
	tr.pauseRequested = false
	tr.discardPrompt = nil
	tr.clearErrors()
	tr.itemFailures = receiveItemFailures{}
	tr.bytesPerSecond = 0
	tr.hasSourceDrift = false
	tr.retryableAfterInspection = false
	tr.needsInspection = false
	tr.attention = ""
	tr.retainedOrigin = false
	tr.continuation = ReceiveContinuationReady
	tr.state = ReceiveTransferPreparing
}

func (a *Application) launchReceiveTransferLocked(
	tr *receiveTransferRecord,
	req engine.ReceiveRequest,
	candidateSession *receiveSessionRecord,
) {
	// A replay or join never gets here. A real retry may settle within the
	// same clock tick and reuse both the row ID and its previous end state.
	tr.attempt++
	a.startReceiveEngineLocked(tr, req, candidateSession)
}

func (a *Application) startReceiveEngineLocked(
	tr *receiveTransferRecord,
	req engine.ReceiveRequest,
	candidateSession *receiveSessionRecord,
) {
	tr.startedAttempt = tr.attempt
	var attached *receiveSessionRecord
	var sessionHandle receiveSessionHandle
	// Only reuse an open session when its connectivity policy matches the transfer;
	// attached transfers lease the session's existing transport and ignore per-request policy.
	if candidateSession != nil && candidateSession.attachable() && candidateSession.connectivity == tr.connectivity {
		attached = candidateSession
		sessionHandle = candidateSession.handle
		attached.activeTransfers++
	}
	admitCtx, admitCancel := context.WithCancel(a.lifetime)
	// A failed admission can leave the same operation idle again. Reads
	// issued before this attempt must not restore its previous actions.
	tr.recoveryVersion++
	tr.conflicts = tr.conflicts.ReviewOnly()
	tr.admitting = true
	tr.activeAdmission = req.Admission
	tr.admitCancel = admitCancel
	tr.attachedSession = attached

	req.Capability = tr.capability
	req.Only = append([]string(nil), tr.only...)
	req.Connectivity = tr.connectivity
	req.Destination = tr.destinationRoot
	req.Diagnostics = a.receiveDiagnosticsSink()
	if tr.selection != nil {
		copied := *tr.selection
		req.Selection = &copied
	}

	a.work.Go(func() {
		taskHandle, startErr := a.deps.startReceive(admitCtx, req, sessionHandle)
		a.mu.Lock()
		tr.admitting = false
		tr.admitCancel = nil
		if startErr != nil {
			a.settleReceiveStartFailureLocked(tr, startErr)
			a.snapshotLocked()
			a.mu.Unlock()
			return
		}
		tr.task = taskHandle
		if a.closing || tr.pauseRequested {
			taskHandle.Cancel()
		}
		a.readers.Add(1)
		go a.observeReceiveTask(tr, taskHandle)
		a.snapshotLocked()
		a.mu.Unlock()
	})
}

func (a *Application) settleReceiveStartFailureLocked(tr *receiveTransferRecord, startErr error) {
	a.detachTransferSessionLocked(tr)
	tr.continuation = a.resolveTransferContinuationLocked(tr, isShareStoppedError(startErr), false)
	if tr.continuation.cannotContinueOnLink() {
		tr.restartReusableBytes = 0
	}
	switch {
	case tr.pauseRequested && !a.closing:
		tr.state = pausedOrStoppedState(tr, tr.needsInspection || tr.attention != "")
		tr.clearErrors()
	case isCancellationError(startErr) || a.closing:
		tr.state = ReceiveTransferCancelled
		tr.clearErrors()
	default:
		tr.state = ReceiveTransferFailed
		tr.err = engineFailure("receive_failed", startErr)
		tr.clearCleanupError()
	}
	tr.canRetry = !tr.continuation.cannotContinueOnLink()
	tr.retryableAfterInspection = false
	a.finishReceiveAttemptLocked(tr, nil)
}

func (a *Application) applyReceiveTaskSnapshotLocked(tr *receiveTransferRecord, handle receiveTaskHandle, snap engine.ReceiveSnapshot) {
	if tr.task != handle {
		return
	}
	if tr.shareInstance.IsZero() {
		shareInstance := snap.ShareInstance
		if shareInstance.IsZero() && snap.Result != nil {
			shareInstance = snap.Result.Value.ShareInstance
		}
		a.backfillTransferShareInstanceLocked(tr, shareInstance, "task_snapshot")
	}
	if !snap.Operation.IsZero() {
		if tr.receiveOpID != snap.Operation {
			delete(a.retainedOps, retainedViewID(tr.destinationRoot, snap.Operation))
			tr.clearRetainedProgress()
		}
		tr.receiveOpID = snap.Operation
		a.evictSupersededReceiveOpLocked(tr)
	}
	if snap.ContentPath != "" {
		tr.contentPath = snap.ContentPath
	}
	tr.applyOutputSnapshot(snap)

	if snap.Result == nil {
		tr.bytesPerSecond = snap.BytesPerSecond
		if tr.pauseRequested {
			tr.state = ReceiveTransferPausing
			tr.bytesPerSecond = 0
			return
		}
		switch snap.Phase {
		case engine.ReceiveRunning:
			tr.state = ReceiveTransferDownloading
		case engine.ReceiveReconnecting:
			tr.state = ReceiveTransferReconnecting
		case engine.ReceiveStopping:
			tr.state = ReceiveTransferPausing
		default:
			tr.state = ReceiveTransferPreparing
		}
		return
	}

	a.settleReceiveTaskLocked(tr, &snap)
}

func (tr *receiveTransferRecord) applyOutputSnapshot(snap engine.ReceiveSnapshot) {
	// Until a resume opens the selected operation, zero counters describe only
	// this attempt. Even when retry is impossible, the previous checkpoint
	// still needs inspection or cleanup unless lookup found no match.
	resuming := tr.activeAdmission == engine.ReceiveResumeExisting && tr.retention.HasRetainedOutput()
	if resuming && snap.Operation.IsZero() {
		if snap.Result == nil {
			return
		}
		rec := snap.Result.Value.Recovery
		failure, _ := errors.AsType[engine.ReceiveFailure](snap.Result.Err)
		if rec.Retention == engine.ReceiveRetentionNone && failure.Code != engine.ReceiveFailureRetainedOutputMissing {
			return
		}
	}
	if snap.Result != nil {
		// Only an output verdict can supersede the last idle inventory.
		// Starting a task alone says nothing about the checkpoint.
		tr.conflicts = filereview.Inventory{}
		tr.retention = snap.Result.Value.Recovery.Retention
		if tr.receiveOpID.IsZero() {
			tr.retention = engine.ReceiveRetentionNone
		}
		if !snap.Operation.IsZero() {
			tr.originalScope = snap.Result.Value.OriginalScope
		}
	}
	if snap.Destination != "" {
		tr.destination = snap.Destination
		tr.destinationAdjusted = snap.DestinationAdjusted
	}
	// Catalog discovery is independent of output admission. Only the selected
	// journal or actual transfer evidence can replace the last saved progress.
	if !resuming || tr.retention == engine.ReceiveRetentionNone || snap.Progress.HasOutputEvidence() {
		if snap.Result != nil && tr.retention != engine.ReceiveRetentionCheckpoints && tr.retention != engine.ReceiveRetentionDiscarded {
			snap.Progress.Resume.Pending = transfer.SavedProgress{}
		}
		tr.applyAttemptProgress(snap.Progress)
	}
	if snap.Result == nil {
		return
	}
	tr.checkpoint = checkpointUnknown
	switch tr.retention {
	case engine.ReceiveRetentionDiscarded:
		tr.keepDeliveries()
	case engine.ReceiveRetentionCheckpoints:
		if tr.hasProgressAtRisk() {
			tr.checkpoint = checkpointPresent
		}
	}
}

func (a *Application) settleReceiveTaskLocked(tr *receiveTransferRecord, snap *engine.ReceiveSnapshot) {
	result := snap.Result
	// Share-stop propagation retires idle checkpoints. Keep this task active
	// until its own inspection and cleanup verdicts are known.
	rec := result.Value.Recovery
	stop := result.Value.StopEvidence()
	var assessment engine.ReceiveStopAssessment
	if rec.ShareStopped() {
		assessment = stop.Assess(tr.shareInstance, tr.originalScope)
		if !result.Value.Operation.IsZero() {
			a.logEngineCheckpoint(tr, result, assessment)
		}
		a.applyReceiveStopLocked(stop, tr)
	}
	tr.hasSourceDrift = rec.HasSourceDrift()
	// Only output-scoped cleanup failures (or unclassified cleanup errors,
	// failing closed) taint on-disk checkpoints; non-output runtime teardown
	// failures keep healthy checkpoints resumable.
	tr.needsInspection = rec.NeedsInspection() ||
		(result.CleanupError != nil && result.Value.CleanupScope != engine.ReceiveCleanupRuntime)
	tr.continuation = a.resolveTransferContinuationLocked(tr, rec.ShareStopped(), rec.SourceExhausted())
	if stop.Source == engine.ReceiveShareStopRelays && tr.retention == engine.ReceiveRetentionCheckpoints && !tr.needsInspection &&
		!rec.SourceExhausted() && !a.isShareInstanceStoppedLocked(tr.shareInstance) && !assessment.Covered() {
		tr.continuation = ReceiveContinuationReopenNeeded
	}
	tr.retryableAfterInspection = rec.RetryableAfterInspection()
	tr.nameAdjustmentsCount = result.Value.NameAdjustments.Count
	tr.itemFailures = projectReceiveItemFailures(result.Value.ItemFailures)
	if tr.continuation.cannotContinueOnLink() || rec.CleanupPending() {
		tr.restartReusableBytes = 0
	}

	// Project primary business failure and teardown cleanup failure
	// independently so neither masks the other across Desktop views.
	primaryErr := receivePrimaryFailure(result)
	cleanupErr := receiveCleanupFailure(result)

	a.applyReceiveOutcomeLocked(tr, result, primaryErr, cleanupErr)
	tr.task = nil
	tr.bytesPerSecond = 0
	a.detachTransferSessionLocked(tr)

	if tr.continuation == ReceiveContinuationSourceChanged &&
		tr.state != ReceiveTransferCancelled &&
		tr.state != ReceiveTransferCompleted &&
		a.isSingleFileTransferLocked(tr) {
		a.markSingleFileSourceChangedLocked(tr.shareInstance, tr.sessionID, "transfer")
	}
	// An owned output has already been settled by the engine. A previous
	// checkpoint may still belong to this row when admission never ran.
	if rec.ShareStopped() && result.Value.Operation.IsZero() && tr.retention == engine.ReceiveRetentionCheckpoints {
		a.applyCheckpointStopLocked(tr, stop)
	}
	if tr.continuation == ReceiveContinuationReopenNeeded {
		a.requireReopenedLinkLocked(tr)
	}
	a.finishReceiveAttemptLocked(tr, snap)
}

// A rejected start has no task snapshot. A task that never opened its
// operation has the same recovery needs, even if it reached the network.
func (a *Application) finishReceiveAttemptLocked(tr *receiveTransferRecord, snap *engine.ReceiveSnapshot) {
	a.settlePendingStopsLocked(tr)
	interrupted := tr.activeAdmission == engine.ReceiveResumeExisting &&
		(snap == nil || snap.Operation.IsZero() && snap.Result.Value.BlockingOperation.IsZero())
	tr.activeAdmission = 0
	if snap != nil && !interrupted {
		a.reconcileRetainedOperationsLocked(tr.destinationRoot, tr.receiveOpID, snap.Result.Value.BlockingOperation)
	}
	if len(a.pendingRetainedStops) > 0 && (interrupted || !sameDestinationRoot(tr.destinationRoot, a.discoveryRoot)) {
		a.scheduleRetainedRefreshLocked()
	}
	pending := tr.restartOnSettle
	tr.restartOnSettle = nil
	if pending != nil && !a.closing && tr.state != ReceiveTransferCompleted && !tr.continuation.cannotContinueOnLink() && tr.canRetry {
		a.restartReceiveTransferLocked(tr, pending.sessionID, pending.capability, pending.connectivity)
	} else if interrupted {
		a.recheckInterruptedResumeLocked(tr)
	}
}

func (a *Application) applyReceiveOutcomeLocked(
	tr *receiveTransferRecord,
	result *engine.TaskResult[engine.ReceiveResult],
	primaryErr *Failure,
	cleanupErr *Failure,
) {
	rec := result.Value.Recovery
	cleanPause := isCleanPauseOrCancelSettlement(tr, result)
	switch {
	case rec.Retention == engine.ReceiveRetentionCleanupReview:
		if !tr.needsInspection && (result.Outcome == engine.OutcomeSuccess ||
			result.Outcome == engine.OutcomePartial && rec.Reason == engine.ReceiveRecoverySourceOmitted) {
			tr.markDeliveryReview(string(recovery.AttentionUnclaimed), cleanupErr)
		} else {
			a.markReceiveAttentionLocked(tr, string(recovery.AttentionUnclaimed), filereview.Inventory{})
		}
		tr.err = primaryErr
	case rec.CleanupPending():
		// Pending scratch cleanup is authoritative even if pause was requested
		// or FinalizeTree(Success) settled as Paused: project cleanup_pending
		// directly instead of waiting for an async retained scan.
		a.markReceiveAttentionLocked(tr, receiveAttentionCleanupPending, filereview.Inventory{})
		// Continuation already carries SourceChanged/ShareStopped; keep only
		// non-link-exhaustion primary errors (e.g. disk full) in tr.err so
		// cleanup_pending attention and CleanupError are never masked.
		if isLinkExhaustionPrimaryFailure(tr.continuation, primaryErr) {
			tr.err = nil
		} else {
			tr.err = primaryErr
		}
		if result.Value.CleanupScope == engine.ReceiveCleanupRuntime || cleanupErr == nil {
			tr.setCleanupError(discardReportFailure(recovery.DiscardReport{Status: recovery.DiscardCleanupPending}), engine.ReceiveCleanupOutput)
		} else {
			tr.setCleanupError(cleanupErr, engine.ReceiveCleanupOutput)
		}
	case result.Outcome == engine.OutcomeSuccess && !tr.needsInspection:
		// All files published and scratch retired cleanly; keep Completed state
		// with Open folder while surfacing any non-output runtime/post-retirement
		// teardown failure as a secondary note.
		tr.markDelivered(cleanupErr)
	case cleanPause:
		tr.state = ReceiveTransferCancelled
		if tr.pauseRequested {
			tr.state = pausedOrStoppedState(tr, tr.attention != "")
		}
		tr.err = nil
		tr.setCleanupError(cleanupErr, result.Value.CleanupScope)
		tr.itemFailures = receiveItemFailures{}
		tr.canRetry = !tr.continuation.cannotContinueOnLink()
		tr.retryableAfterInspection = false
	case result.Outcome == engine.OutcomePaused, result.Outcome == engine.OutcomePartial:
		tr.err = primaryErr
		tr.setCleanupError(cleanupErr, result.Value.CleanupScope)
		if result.Outcome == engine.OutcomePartial {
			tr.state = ReceiveTransferPartial
		} else {
			tr.state = pausedOrStoppedState(tr, tr.hasLocalFault())
		}
		tr.canRetry = !tr.continuation.cannotContinueOnLink() && !tr.needsInspection && rec.Retryable()
	default:
		tr.state = ReceiveTransferFailed
		if isPureShareStopFailure(tr, result, primaryErr) && tr.publishedFiles > 0 {
			tr.state = ReceiveTransferPartial
		}
		tr.err = primaryErr
		tr.setCleanupError(cleanupErr, result.Value.CleanupScope)
		tr.canRetry = !tr.continuation.cannotContinueOnLink() && !tr.needsInspection && rec.Retryable()
		if tr.receiveOpID.IsZero() && !result.Value.BlockingOperation.IsZero() {
			// Keep the rejected attempt honestly settled as Failed so the UI
			// always surfaces the exact failure cause in place while the
			// retained scan below loads the authoritative on-disk operation.
			tr.restartOnSettle = nil
			a.logReceiveBlockedAttemptSettled(tr, result.Value.BlockingOperation)
		}
	}
	if tr.pauseRequested && tr.state != ReceiveTransferCompleted && !cleanPause {
		a.logReceivePauseOverriddenLocked(tr, result)
	}
}
