package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

const maxReceiveItemFailureViews = 8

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
	id                    string
	sessionID             string
	shareInstance         catalog.ShareInstance
	capability            link.Link
	connectivity          engine.ConnectivityPolicy
	only                  []string
	selection             *transfer.SelectionRules
	selectionRules        transfer.SelectionRules
	displayName           string
	displayKind           string
	destinationRoot       string
	destination           string
	destinationAdjusted   bool
	createdAt             time.Time
	receiveOpID           receivecontract.OperationID
	state                 ReceiveTransferState
	contentPath           engine.ContentPath
	discoveredFiles       uint64
	discoveredBytes       uint64
	publishedFiles        uint64
	publishedBytes        uint64
	completedBytes        uint64
	restartReusableBytes  uint64
	bytesPerSecond        uint64
	discoveryComplete     bool
	countersExact         bool
	sourceOmittedEntries  uint64
	continuation          ReceiveContinuation
	attention             string
	hasSourceDrift        bool
	canRetry              bool
	needsInspection       bool
	hasRetainedCheckpoint bool
	// retainedOrigin marks rows materialized from cross-restart checkpoints that
	// were never resumed in this session (e.g. auto-retired on ShareStopped) so
	// they stay in Transfers without attaching to the live Receive stage.
	retainedOrigin       bool
	discarding           bool
	pauseRequested       bool
	err                  *Failure
	itemFailures         []ReceiveItemFailureView
	omittedItemFailures  uint64
	nameAdjustmentsCount uint64

	admitting       bool
	admitCancel     context.CancelFunc
	task            receiveTaskHandle
	attachedSession *receiveSessionRecord
	restartOnSettle *receiveRestartRequest
}

func (tr *receiveTransferRecord) running() bool {
	return tr.admitting || tr.task != nil
}

func (a *Application) receiveDownloadLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if !validOperation(request.OperationID) {
		return errors.New("operation_id must contain 1–128 bytes")
	}
	if _, exists := a.receives[request.OperationID]; exists {
		return errors.New("receive operation_id already exists")
	}
	if request.Receive == nil {
		return errors.New("receive payload is required")
	}
	if a.deps.startReceive == nil {
		return errors.New("receive is unavailable in this host")
	}
	input := request.Receive
	dest := strings.TrimSpace(input.Destination)
	if dest == "" {
		return requestError{code: "invalid_destination", err: errors.New("destination folder is required")}
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return requestError{code: "invalid_destination", err: err}
	}
	absDest = filepath.Clean(absDest)

	sessionRec, capability, connectivity, err := a.resolveDownloadSourceLocked(input)
	if err != nil {
		return err
	}

	only, selection, err := buildReceiveSelection(input)
	if err != nil {
		return requestError{code: "invalid_selection", err: err}
	}
	rules := canonicalReceiveSelection(only, selection)

	var shareInstance catalog.ShareInstance
	if sessionRec != nil {
		shareInstance = sessionRec.shareInstance
	}
	if handled, dedupErr := a.deduplicateReceiveDownloadLocked(
		request.OperationID, input.SessionID, sessionRec, shareInstance, capability, connectivity, absDest, rules,
	); handled {
		return dedupErr
	}
	if len(a.receives) >= maximumOperations {
		return errors.New("application operation limit reached")
	}

	name, kind := resolveReceiveDisplayMeta(input, sessionRec, only)
	tr := &receiveTransferRecord{
		id:              request.OperationID,
		sessionID:       input.SessionID,
		shareInstance:   shareInstance,
		capability:      capability,
		connectivity:    connectivity,
		only:            only,
		selection:       selection,
		selectionRules:  rules,
		displayName:     name,
		displayKind:     kind,
		destinationRoot: absDest,
		createdAt:       time.Now(),
		state:           ReceiveTransferPreparing,
	}
	a.receives[tr.id] = tr
	a.launchReceiveTransferLocked(tr, engine.ReceiveCreateOrResume, sessionRec)
	return nil
}

func (a *Application) receivePauseLocked(request Request) error {
	tr, ok := a.receives[request.OperationID]
	if !ok {
		return errors.New("receive transfer not found")
	}
	if !tr.running() {
		return errors.New("receive transfer is not active")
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
	if tr.running() || tr.discarding {
		return errors.New("receive transfer is busy")
	}
	if tr.continuation == ReceiveContinuationShareStopped || a.isShareInstanceStoppedLocked(tr.shareInstance) {
		return requestError{
			code: "share_stopped",
			err:  errors.New("receive transfer cannot be resumed because the share ended"),
		}
	}
	if tr.continuation == ReceiveContinuationSourceChanged {
		return receiveNeedsNewLinkError()
	}
	if tr.attention != "" {
		return receiveNeedsAttentionError()
	}
	if tr.needsInspection && !tr.hasRetainedCheckpoint &&
		tr.err != nil && tr.err.EngineCode == string(engine.FailureOutputNeedsAttention) {
		return receiveNeedsAttentionError()
	}
	if tr.state == ReceiveTransferCompleted {
		return errors.New("receive transfer is already completed")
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

func (a *Application) receiveRedownloadLocked(request Request) error {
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
	if tr.running() || tr.discarding {
		return errors.New("receive transfer is busy")
	}
	if tr.continuation == ReceiveContinuationShareStopped || a.isShareInstanceStoppedLocked(tr.shareInstance) {
		return requestError{code: "share_stopped", err: errors.New("share has ended")}
	}
	if tr.continuation == ReceiveContinuationSourceChanged {
		return receiveNeedsNewLinkError()
	}
	if tr.attention != "" {
		return receiveNeedsAttentionError()
	}
	if tr.needsInspection && !tr.hasRetainedCheckpoint {
		if tr.err != nil && tr.err.EngineCode == string(engine.FailureOutputNeedsAttention) {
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
		tr.discarding = true
		tr.err = nil
		tr.state = ReceiveTransferPreparing
		a.work.Go(func() {
			report, discardErr := a.deps.discardReceive(a.lifetime, oldRoot, oldOpID)
			a.mu.Lock()
			defer a.mu.Unlock()
			a.settleRedownloadDiscardLocked(tr, oldOpID, report, discardErr)
		})
		return nil
	}
	a.startFreshRedownloadLocked(tr)
	return nil
}

func (a *Application) settleRedownloadDiscardLocked(
	tr *receiveTransferRecord,
	oldOpID receivecontract.OperationID,
	report recovery.DiscardReport,
	discardErr error,
) {
	tr.discarding = false
	if a.closing || a.receives[tr.id] != tr {
		return
	}
	if report.Status == recovery.DiscardCleanupPending || report.Status == recovery.DiscardNeedsAttention {
		if a.isShareInstanceStoppedLocked(tr.shareInstance) {
			tr.continuation = ReceiveContinuationShareStopped
		}
		a.applyReceiveDiscardIncompleteLocked(tr, report, false)
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
		return
	}
	if discardErr == nil && report.Status == recovery.Discarded {
		a.removeRetainedByOpIDLocked(oldOpID)
	} else {
		a.scheduleRetainedRefreshLocked()
	}
	if tr.continuation == ReceiveContinuationShareStopped || a.isShareInstanceStoppedLocked(tr.shareInstance) {
		tr.continuation = ReceiveContinuationShareStopped
		tr.canRetry = false
		tr.restartReusableBytes = 0
		tr.state = ReceiveTransferFailed
		tr.err = &Failure{
			Code:       "share_stopped",
			EngineCode: string(engine.FailureShareStopped),
			Message:    "share has ended",
		}
		a.snapshotLocked()
		return
	}
	a.startFreshRedownloadLocked(tr)
	a.snapshotLocked()
}

func (a *Application) startFreshRedownloadLocked(tr *receiveTransferRecord) {
	tr.receiveOpID = receivecontract.OperationID{}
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

func (a *Application) receiveDiscardLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	tr, ok := a.receives[request.OperationID]
	if !ok {
		if ret := a.findRetainedByViewIDLocked(request.OperationID); ret != nil {
			return a.discardRetainedLocked(ret)
		}
		return errors.New("receive transfer not found")
	}
	if tr.running() || tr.discarding {
		return errors.New("receive transfer is busy")
	}
	if !tr.hasRetainedCheckpoint || tr.receiveOpID.IsZero() {
		return errors.New("receive transfer has no retained partial data to discard")
	}
	if a.deps.discardReceive == nil {
		return errors.New("receive discard is unavailable in this host")
	}
	tr.discarding = true
	tr.err = nil
	root := tr.destinationRoot
	opID := tr.receiveOpID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID)
		a.mu.Lock()
		defer a.mu.Unlock()
		tr.discarding = false
		if a.closing || a.receives[tr.id] != tr {
			return
		}
		// Evaluate structured cleanup/attention reports before generic errors:
		// native discard returns both DiscardCleanupPending and the OS removal error.
		switch {
		case report.Status == recovery.DiscardCleanupPending, report.Status == recovery.DiscardNeedsAttention:
			a.applyReceiveDiscardIncompleteLocked(tr, report, false)
		case err != nil:
			tr.err = engineFailure("discard_failed", err)
		case report.Status == recovery.Discarded:
			a.removeRetainedByOpIDLocked(opID)
			delete(a.receives, tr.id)
		default:
			a.applyReceiveDiscardIncompleteLocked(tr, report, false)
		}
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
	})
	return nil
}

func (a *Application) receiveDismissLocked(request Request) error {
	tr, ok := a.receives[request.OperationID]
	if !ok {
		return errors.New("receive transfer not found")
	}
	if tr.running() || tr.discarding {
		return errors.New("active receive transfer cannot be dismissed")
	}
	if tr.hasRetainedCheckpoint {
		return errors.New("transfer with retained partial data must be discarded instead of dismissed")
	}
	delete(a.receives, tr.id)
	return nil
}

func (a *Application) receiveClearCompletedLocked() error {
	for id, tr := range a.receives {
		if tr.state == ReceiveTransferCompleted && !tr.running() && !tr.discarding && !tr.hasRetainedCheckpoint {
			delete(a.receives, id)
		}
	}
	return nil
}

func (a *Application) resetReceiveForRestartLocked(tr *receiveTransferRecord) {
	tr.pauseRequested = false
	tr.err = nil
	tr.itemFailures = nil
	tr.omittedItemFailures = 0
	tr.bytesPerSecond = 0
	tr.hasSourceDrift = false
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
	a.detachTransferSessionLocked(tr)
	tr.continuation = a.resolveTransferContinuationLocked(tr, isShareStoppedError(startErr), false)
	if tr.continuation.cannotContinueOnLink() {
		tr.restartReusableBytes = 0
	}
	switch {
	case tr.pauseRequested && !a.closing:
		tr.state = ReceiveTransferPaused
		tr.err = nil
	case isCancellationError(startErr) || a.closing:
		tr.state = ReceiveTransferCancelled
		tr.err = nil
	default:
		tr.state = ReceiveTransferFailed
		tr.err = engineFailure("receive_failed", startErr)
	}
	tr.canRetry = !tr.continuation.cannotContinueOnLink()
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
	if !snap.Operation.IsZero() {
		tr.receiveOpID = snap.Operation
		a.evictSupersededReceiveOpLocked(tr)
	}
	if snap.Destination != "" {
		tr.destination = snap.Destination
		tr.destinationAdjusted = snap.DestinationAdjusted
	}
	if snap.ContentPath != "" {
		tr.contentPath = snap.ContentPath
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

func (a *Application) settleReceiveTaskLocked(tr *receiveTransferRecord, result *engine.TaskResult[engine.ReceiveResult]) {
	// Terminal settlement: detach from session exactly once and freeze terminal flags.
	tr.task = nil
	tr.bytesPerSecond = 0
	a.detachTransferSessionLocked(tr)

	rec := result.Value.Recovery
	tr.continuation = a.resolveTransferContinuationLocked(tr, rec.ShareStopped(), rec.Reason == engine.ReceiveRecoverySourceChanged)
	tr.hasSourceDrift = rec.HasSourceDrift
	tr.needsInspection = rec.Reason == engine.ReceiveRecoveryNeedsInspection
	tr.nameAdjustmentsCount = result.Value.NameAdjustments.Count
	tr.hasRetainedCheckpoint = !tr.receiveOpID.IsZero() && rec.Retention == engine.ReceiveRetentionCheckpoints
	tr.itemFailures, tr.omittedItemFailures = projectReceiveItemFailures(result.Value.ItemFailures)
	if tr.continuation.cannotContinueOnLink() {
		tr.restartReusableBytes = 0
	}

	// Pure source-changed exhaustion is projected via Continuation so later
	// ShareStopped transitions or cleanup errors never clash with a duplicated
	// error field.
	terminalFailure := func() *Failure {
		if rec.Reason == engine.ReceiveRecoverySourceChanged {
			return nil
		}
		return receiveTerminalFailure(result)
	}

	switch {
	case result.Outcome == engine.OutcomeSuccess:
		tr.state = ReceiveTransferCompleted
		tr.continuation = ReceiveContinuationReady
		tr.err = nil
		tr.canRetry = false
		tr.needsInspection = false
		tr.attention = ""
		tr.hasRetainedCheckpoint = false
		tr.restartReusableBytes = 0
	case tr.pauseRequested:
		tr.state = ReceiveTransferPaused
		tr.err = nil
		tr.itemFailures = nil
		tr.omittedItemFailures = 0
		tr.canRetry = !tr.continuation.cannotContinueOnLink()
	case result.Outcome == engine.OutcomeCancelled:
		tr.state = ReceiveTransferCancelled
		tr.err = nil
		tr.itemFailures = nil
		tr.omittedItemFailures = 0
		tr.canRetry = !tr.continuation.cannotContinueOnLink()
	case result.Outcome == engine.OutcomePaused:
		tr.state = ReceiveTransferPaused
		tr.err = terminalFailure()
		tr.canRetry = !tr.continuation.cannotContinueOnLink() && rec.Retryable()
	case result.Outcome == engine.OutcomePartial:
		tr.state = ReceiveTransferPartial
		tr.err = terminalFailure()
		tr.canRetry = !tr.continuation.cannotContinueOnLink() && rec.Retryable()
	default:
		tr.state = ReceiveTransferFailed
		tr.err = terminalFailure()
		tr.canRetry = !tr.continuation.cannotContinueOnLink() && (rec.Retryable() || (!tr.hasRetainedCheckpoint && !tr.needsInspection))
		if tr.receiveOpID.IsZero() && !result.Value.BlockingOperation.IsZero() {
			// Keep the rejected attempt honestly settled as Failed so the UI
			// always surfaces the exact failure cause in place while the
			// retained scan below loads the authoritative on-disk operation.
			tr.restartOnSettle = nil
			a.deps.log("host.receive_blocked_attempt_settled", map[string]any{
				"operation_id":          tr.id,
				"blocking_operation_id": encodeIdentity(result.Value.BlockingOperation[:]),
				"needs_inspection":      tr.needsInspection,
			})
		}
	}
	if tr.continuation == ReceiveContinuationShareStopped && tr.hasRetainedCheckpoint && !tr.needsInspection && tr.attention == "" {
		a.retireStoppedTransferCheckpointLocked(tr)
	}
	a.scheduleRetainedRefreshLocked()
	if pending := tr.restartOnSettle; pending != nil {
		tr.restartOnSettle = nil
		if !a.closing && tr.state != ReceiveTransferCompleted && !tr.continuation.cannotContinueOnLink() && tr.canRetry {
			a.restartReceiveTransferLocked(tr, pending.sessionID, pending.capability, pending.connectivity)
		}
	}
}

func (a *Application) resolveTransferContinuationLocked(tr *receiveTransferRecord, shareStopped, sourceChanged bool) ReceiveContinuation {
	if shareStopped {
		a.markShareInstanceStoppedLocked(tr.shareInstance)
	}
	if shareStopped || a.isShareInstanceStoppedLocked(tr.shareInstance) {
		return ReceiveContinuationShareStopped
	}
	if sourceChanged {
		return ReceiveContinuationSourceChanged
	}
	return ReceiveContinuationReady
}

func (a *Application) detachTransferSessionLocked(tr *receiveTransferRecord) {
	rec := tr.attachedSession
	if rec == nil {
		return
	}
	tr.attachedSession = nil
	if rec.activeTransfers > 0 {
		rec.activeTransfers--
	}
	a.releaseReceiveSessionIfUnusedLocked(rec)
}

func (a *Application) resolveDownloadSourceLocked(input *ReceiveInput) (*receiveSessionRecord, link.Link, engine.ConnectivityPolicy, error) {
	if input.SessionID == "" {
		connectivity, err := parseConnectivityOrDefault(input.Connectivity)
		if err != nil {
			return nil, link.Link{}, 0, requestError{code: "invalid_connectivity", err: err}
		}
		capability, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{
			URL:         strings.TrimSpace(input.URL),
			SeparateKey: strings.TrimSpace(input.SeparateKey),
		})
		if err != nil {
			return nil, link.Link{}, 0, classifyReceiveLinkError(err)
		}
		return nil, capability, connectivity, nil
	}
	rec := a.receiveSessions[input.SessionID]
	if rec == nil || !rec.hasCapability {
		return nil, link.Link{}, 0, errors.New("receive session not found")
	}
	if rec.state == ReceiveSessionStopped || a.isShareInstanceStoppedLocked(rec.shareInstance) {
		return nil, link.Link{}, 0, requestError{code: "share_stopped", err: errors.New("share has ended")}
	}
	connectivity, ok, err := parseOptionalConnectivity(input)
	if err != nil {
		return nil, link.Link{}, 0, err
	}
	if !ok {
		connectivity = rec.connectivity
	}
	return rec, rec.capability, connectivity, nil
}
