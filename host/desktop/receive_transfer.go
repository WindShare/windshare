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
	id                       string
	hasRequestDigest         bool
	requestDigest            downloadDigest
	sessionID                string
	shareInstance            catalog.ShareInstance
	singleFileShare          bool
	capability               link.Link
	connectivity             engine.ConnectivityPolicy
	only                     []string
	selection                *transfer.SelectionRules
	selectionRules           transfer.SelectionRules
	displayName              string
	displayKind              string
	destinationRoot          string
	destination              string
	destinationAdjusted      bool
	createdAt                time.Time
	receiveOpID              receivecontract.OperationID
	originalScope            receivecontract.RecoveryScope
	pendingStops             []engine.ReceiveStopEvidence
	state                    ReceiveTransferState
	contentPath              engine.ContentPath
	discoveredFiles          uint64
	discoveredBytes          uint64
	publishedFiles           uint64
	publishedBytes           uint64
	completedBytes           uint64
	restartReusableBytes     uint64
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
	hasRetainedCheckpoint    bool
	// retainedOrigin marks rows materialized from cross-restart checkpoints that
	// were never resumed in this session (e.g. auto-retired on ShareStopped) so
	// they stay in Transfers without attaching to the live Receive stage.
	retainedOrigin       bool
	discardKind          receiveDiscardKind
	pauseRequested       bool
	err                  *Failure
	cleanupErr           *Failure
	cleanupScope         engine.ReceiveCleanupScope
	itemFailures         []ReceiveItemFailureView
	omittedItemFailures  uint64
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
		if ret := a.findRetainedByViewIDLocked(request.OperationID); ret != nil {
			return a.promoteRetainedTransferLocked(ret, overrideConn, hasOverride)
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
	if tr.needsInspection && !tr.hasRetainedCheckpoint && tr.hasOutputNeedsAttentionError() {
		return receiveNeedsAttentionError()
	}
	if !tr.canRetry {
		return errors.New("receive transfer cannot be resumed")
	}
	if hasOverride {
		tr.connectivity = overrideConn
	}
	admission := engine.ReceiveCreateOrResume
	if tr.hasRetainedCheckpoint && !tr.receiveOpID.IsZero() {
		admission = engine.ReceiveResumeExisting
	}
	candidate := a.findAttachableSessionLocked(tr.sessionID, tr.shareInstance, tr.connectivity)
	if candidate != nil {
		tr.sessionID = candidate.id
	}
	a.resetReceiveForRestartLocked(tr)
	a.launchReceiveTransferLocked(tr, admission, candidate)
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
	if tr.needsInspection && !tr.hasRetainedCheckpoint {
		if tr.hasOutputNeedsAttentionError() {
			return receiveNeedsAttentionError()
		}
		return errors.New("receive transfer requires inspection before redownloading")
	}
	if hasOverride {
		tr.connectivity = overrideConn
	}
	oldOpID := tr.receiveOpID
	oldRoot := tr.destinationRoot
	needsDiscard := tr.hasRetainedCheckpoint && !oldOpID.IsZero() && a.deps.discardReceive != nil
	if needsDiscard {
		// Retire the replaced unresumable scratch operation before starting a
		// fresh redownload so temporary files are never silently stranded.
		prevState := tr.state
		tr.discardKind = receiveDiscardForRedownload
		tr.clearErrors()
		tr.state = ReceiveTransferPreparing
		a.work.Go(func() {
			report, discardErr := a.deps.discardReceive(a.lifetime, oldRoot, oldOpID)
			a.mu.Lock()
			defer a.mu.Unlock()
			a.settleRedownloadDiscardLocked(tr, oldOpID, prevState, report, discardErr)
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

func (tr *receiveTransferRecord) markCompleted(runtimeCleanupErr *Failure) {
	tr.state = ReceiveTransferCompleted
	tr.continuation = ReceiveContinuationReady
	tr.err = nil
	if runtimeCleanupErr != nil {
		tr.setCleanupError(runtimeCleanupErr, engine.ReceiveCleanupRuntime)
	} else {
		tr.clearCleanupError()
	}
	tr.canRetry = false
	tr.retryableAfterInspection = false
	tr.needsInspection = false
	tr.attention = ""
	tr.hasRetainedCheckpoint = false
	tr.restartReusableBytes = 0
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
	prevState ReceiveTransferState,
	report recovery.DiscardReport,
	discardErr error,
) {
	tr.discardKind = receiveDiscardNone
	if a.closing || a.receives[tr.id] != tr {
		return
	}
	switch classifyReceiveDiscard(report, discardErr) {
	case receiveDiscardIncomplete:
		a.refreshLinkExhaustedContinuationLocked(tr)
		a.applyReceiveDiscardIncompleteLocked(tr, report)
		if tr.state == ReceiveTransferPreparing {
			tr.state = ReceiveTransferFailed
		}
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
		return
	case receiveDiscardFailed:
		a.refreshLinkExhaustedContinuationLocked(tr)
		f := engineFailure(receiveDiscardFailedCode, discardErr)
		tr.setCleanupError(f, engine.ReceiveCleanupOutput)
		tr.state = restoredRedownloadFailureState(tr, prevState)
		a.logReceiveRedownloadDiscardFailed(tr.id, oldOpID, f)
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
		return
	case receiveDiscardRetired:
		if discardErr != nil {
			a.logDiscardSettledWithError(tr.id, oldOpID, report.Status, discardErr)
		}
		tr.receiveOpID = receivecontract.OperationID{}
		tr.hasRetainedCheckpoint = false
		tr.restartReusableBytes = 0
		a.removeRetainedByOpIDLocked(oldOpID)
		// Invalidate any pre-discard in-flight retained scan before releasing
		// tr.receiveOpID ownership so oldOpID cannot resurrect as a ghost row.
		a.scheduleRetainedRefreshLocked()
	}
	a.refreshLinkExhaustedContinuationLocked(tr)
	if tr.continuation.cannotContinueOnLink() {
		tr.completedBytes = tr.publishedBytes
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
	tr.hasRetainedCheckpoint = false
	tr.restartReusableBytes = 0
	tr.completedBytes = 0
	tr.publishedFiles = 0
	tr.publishedBytes = 0
	a.resetReceiveForRestartLocked(tr)
	candidate := a.findAttachableSessionLocked(tr.sessionID, tr.shareInstance, tr.connectivity)
	if candidate != nil {
		tr.sessionID = candidate.id
	}
	a.launchReceiveTransferLocked(tr, engine.ReceiveRedownload, candidate)
}

func (a *Application) resetReceiveForRestartLocked(tr *receiveTransferRecord) {
	tr.pauseRequested = false
	tr.clearErrors()
	tr.itemFailures = nil
	tr.omittedItemFailures = 0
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
	admission engine.ReceiveOutputAdmission,
	candidateSession *receiveSessionRecord,
) {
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
	tr.admitting = true
	tr.activeAdmission = admission
	tr.admitCancel = admitCancel
	tr.attachedSession = attached

	req := engine.ReceiveRequest{
		Admission:    admission,
		Capability:   tr.capability,
		Only:         append([]string(nil), tr.only...),
		Connectivity: tr.connectivity,
		Destination:  tr.destinationRoot,
		Diagnostics:  a.receiveDiagnosticsSink(),
	}
	if admission == engine.ReceiveResumeExisting {
		req.OperationID = tr.receiveOpID
	}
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
	tr.activeAdmission = 0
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
	a.settlePendingStopsLocked(tr)
	if pending := tr.restartOnSettle; pending != nil {
		tr.restartOnSettle = nil
		if !a.closing && !tr.continuation.cannotContinueOnLink() {
			a.restartReceiveTransferLocked(tr, pending.sessionID, pending.capability, pending.connectivity)
		}
	}
}

func (a *Application) observeReceiveTask(tr *receiveTransferRecord, handle receiveTaskHandle) {
	defer a.readers.Done()
	events := handle.Observations()
	changed := handle.Changes()
	snap := handle.Snapshot()
	a.mu.Lock()
	a.applyReceiveTaskSnapshotLocked(tr, handle, snap)
	a.snapshotLocked()
	a.mu.Unlock()

	for snap.Result == nil || events != nil {
		if snap.Result != nil {
			changed = nil
		}
		select {
		case <-changed:
			changed = handle.Changes()
			snap = handle.Snapshot()
			a.mu.Lock()
			a.applyReceiveTaskSnapshotLocked(tr, handle, snap)
			a.snapshotLocked()
			a.mu.Unlock()
		case record, ok := <-events:
			if !ok {
				events = nil
			} else {
				a.logObservation(tr.id, record)
			}
		}
	}
	if a.deps.addDropped != nil && snap.Result != nil {
		a.deps.addDropped(snap.Result.Observations.CapacityDropped)
	}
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

	a.settleReceiveTaskLocked(tr, snap.Result)
}

func (tr *receiveTransferRecord) applyOutputSnapshot(snap engine.ReceiveSnapshot) {
	// Until a resume opens the selected operation, zero counters describe only
	// this attempt. Even when retry is impossible, the previous checkpoint
	// still needs inspection or cleanup unless lookup found no match.
	if tr.activeAdmission == engine.ReceiveResumeExisting && tr.hasRetainedCheckpoint && snap.Operation.IsZero() {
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
		tr.originalScope = snap.Result.Value.OriginalScope
		tr.hasRetainedCheckpoint = !tr.receiveOpID.IsZero() && snap.Result.Value.Recovery.Retention.HasRetainedOutput()
	}
	if snap.Destination != "" {
		tr.destination = snap.Destination
		tr.destinationAdjusted = snap.DestinationAdjusted
	}
	p := snap.Progress
	tr.discoveredFiles = p.DiscoveredFiles
	tr.discoveredBytes = p.DiscoveredBytes
	tr.publishedFiles = p.PublishedFiles
	tr.publishedBytes = p.PublishedBytes
	tr.completedBytes = p.CompletedBytes()
	tr.restartReusableBytes = p.RestartReusableBytes
	tr.discoveryComplete = p.Discovery == transfer.DiscoveryComplete
	tr.countersExact = p.CountersExact
	tr.sourceOmittedEntries = p.SourceOmittedEntries
}

func (a *Application) settleReceiveTaskLocked(tr *receiveTransferRecord, result *engine.TaskResult[engine.ReceiveResult]) {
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
	if stop.Source == engine.ReceiveShareStopRelays && tr.hasRetainedCheckpoint && !tr.needsInspection &&
		!rec.SourceExhausted() && !a.isShareInstanceStoppedLocked(tr.shareInstance) && !assessment.Covered() {
		tr.continuation = ReceiveContinuationReopenNeeded
	}
	tr.retryableAfterInspection = rec.RetryableAfterInspection()
	tr.nameAdjustmentsCount = result.Value.NameAdjustments.Count
	tr.itemFailures, tr.omittedItemFailures = projectReceiveItemFailures(result.Value.ItemFailures)
	if rec.Retention == engine.ReceiveRetentionDiscarded {
		// Discarded scratch .part files no longer exist on disk; report only
		// durable published bytes consistently with host-side auto-retire.
		tr.completedBytes = tr.publishedBytes
	}
	if tr.continuation.cannotContinueOnLink() || rec.CleanupPending() {
		tr.restartReusableBytes = 0
	}

	// Project primary business failure and teardown cleanup failure
	// independently so neither masks the other across Desktop views.
	primaryErr := receivePrimaryFailure(result)
	cleanupErr := receiveCleanupFailure(result)

	a.applyReceiveOutcomeLocked(tr, result, primaryErr, cleanupErr)
	tr.task = nil
	tr.activeAdmission = 0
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
	if rec.ShareStopped() && result.Value.Operation.IsZero() && tr.hasRetainedCheckpoint {
		a.applyCheckpointStopLocked(tr, stop)
	}
	if tr.continuation == ReceiveContinuationReopenNeeded {
		a.requireReopenedLinkLocked(tr)
	}
	a.settlePendingStopsLocked(tr)
	a.scheduleRetainedRefreshLocked()
	if pending := tr.restartOnSettle; pending != nil {
		tr.restartOnSettle = nil
		if !a.closing && tr.state != ReceiveTransferCompleted && !tr.continuation.cannotContinueOnLink() && tr.canRetry {
			a.restartReceiveTransferLocked(tr, pending.sessionID, pending.capability, pending.connectivity)
		}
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
	case rec.CleanupPending():
		// Pending scratch cleanup is authoritative even if pause was requested
		// or FinalizeTree(Success) settled as Paused: project cleanup_pending
		// directly instead of waiting for an async retained scan.
		a.markReceiveAttentionLocked(tr, receiveAttentionCleanupPending, nil)
		tr.hasRetainedCheckpoint = !tr.receiveOpID.IsZero()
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
		tr.markCompleted(cleanupErr)
	case cleanPause:
		tr.state = ReceiveTransferCancelled
		if tr.pauseRequested {
			tr.state = pausedOrStoppedState(tr, tr.attention != "")
		}
		tr.err = nil
		tr.setCleanupError(cleanupErr, result.Value.CleanupScope)
		tr.itemFailures = nil
		tr.omittedItemFailures = 0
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
