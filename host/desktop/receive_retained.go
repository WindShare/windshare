package desktop

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
)

const retainedViewIDPrefix = "retained:"

type retainedReceiveRecord struct {
	root              string
	opID              receivecontract.OperationID
	state             recovery.OperationState
	attention         recovery.AttentionReason
	running           bool
	blockedItems      []recovery.BlockedItem
	shareInstance     catalog.ShareInstance
	originalScope     receivecontract.RecoveryScope
	destinationName   string
	physicalName      string
	entryKind         recovery.OperationKind
	selection         *transfer.SelectionRules
	publishedFiles    uint64
	publishedBytes    uint64
	partialFiles      uint64
	stagedBytes       uint64
	partialTotalBytes uint64
	cleanupErr        *Failure
}

func retainedViewID(id receivecontract.OperationID) string {
	return retainedViewIDPrefix + encodeIdentity(id[:])
}

func (r *retainedReceiveRecord) viewID() string {
	return retainedViewID(r.opID)
}

func (a *Application) receiveRefreshRetainedLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if err := a.updateRetainedRootLocked(request.Receive); err != nil {
		return err
	}
	a.scheduleRetainedRefreshLocked()
	return nil
}

func (a *Application) updateRetainedRootLocked(input *ReceiveInput) error {
	if input == nil {
		return nil
	}
	clean, ok, err := resolveDestinationRoot(input.Destination)
	if err != nil || !ok {
		return err
	}
	if clean != a.retainedRoot {
		a.retainedRoot = clean
		a.pendingRetainedStops = nil
		a.retainedOps = nil
	}
	return nil
}

// scheduleRetainedRefreshLocked scans the active download directory outside a.mu
// so filesystem I/O never stalls snapshots or active transfers.
func (a *Application) scheduleRetainedRefreshLocked() {
	if a.closing || a.deps.listRetainedReceives == nil || a.retainedRoot == "" {
		return
	}
	root := a.retainedRoot
	a.retainedScanSeq++
	seq := a.retainedScanSeq
	a.work.Go(func() {
		snap, err := a.deps.listRetainedReceives(a.lifetime, root)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closing || seq != a.retainedScanSeq || root != a.retainedRoot {
			return
		}
		if err != nil {
			a.pendingRetainedStops = nil
			if isMissingRetainedRootError(err) {
				a.retainedOps = nil
				a.snapshotLocked()
				return
			}
			f := engineFailure("retained_scan_failed", err)
			a.deps.log("host.receive_retained_scan_failed", map[string]any{
				"error_code":        f.Code,
				"engine_error_code": f.EngineCode,
			})
			return
		}
		a.applyRetainedSnapshotLocked(root, snap)
		a.snapshotLocked()
	})
}

func (a *Application) applyRetainedSnapshotLocked(root string, snap recovery.Snapshot) {
	prevByID := make(map[receivecontract.OperationID]*retainedReceiveRecord, len(a.retainedOps))
	for _, existing := range a.retainedOps {
		prevByID[existing.opID] = existing
	}
	next := make([]*retainedReceiveRecord, 0, len(snap.Operations))
	for _, op := range snap.Operations {
		rec := retainedRecordFromOperation(root, op)
		if prev, ok := prevByID[op.ID]; ok {
			rec.cleanupErr = cloneFailure(prev.cleanupErr)
		}
		next = append(next, rec)
	}
	a.retainedOps = next
	a.syncOwnedReceiveAttentionLocked()
	a.retireStoppedRetainedOpsLocked(a.pendingRetainedStops...)
	a.pendingRetainedStops = nil
}

func retainedRecordFromOperation(root string, op recovery.Operation) *retainedReceiveRecord {
	rec := &retainedReceiveRecord{
		root:         root,
		opID:         op.ID,
		state:        op.State,
		attention:    op.Attention,
		running:      op.Running,
		blockedItems: slices.Clone(op.BlockedItems),
	}
	if op.Retained != nil {
		rec.shareInstance = op.Retained.ShareInstance
		rec.originalScope = op.Retained.RecoveryScope
		rec.destinationName = op.Retained.DestinationName
		rec.physicalName = op.Retained.PhysicalName
		rec.entryKind = op.Retained.EntryKind
		if op.Retained.Selection != nil {
			copied := *op.Retained.Selection
			rec.selection = &copied
		}
		rec.publishedFiles = op.Retained.PublishedFiles
		rec.publishedBytes = op.Retained.PublishedBytes
		rec.partialFiles = op.Retained.PartialFiles
		rec.stagedBytes = op.Retained.StagedBytes
		rec.partialTotalBytes = op.Retained.PartialTotalBytes
	}
	return rec
}

func (a *Application) isRetainedDiscardingLocked(opID receivecontract.OperationID) bool {
	if opID.IsZero() {
		return false
	}
	_, active := a.retainedDiscards[opID]
	return active
}

func (a *Application) findRetainedByOpIDLocked(opID receivecontract.OperationID) *retainedReceiveRecord {
	if opID.IsZero() {
		return nil
	}
	for _, rec := range a.retainedOps {
		if rec.opID == opID {
			return rec
		}
	}
	return nil
}

func (a *Application) findRetainedByViewIDLocked(viewID string) *retainedReceiveRecord {
	if !strings.HasPrefix(viewID, retainedViewIDPrefix) {
		return nil
	}
	for _, rec := range a.retainedOps {
		if rec.viewID() == viewID {
			return rec
		}
	}
	return nil
}

func (a *Application) removeRetainedByOpIDLocked(opID receivecontract.OperationID) {
	if opID.IsZero() {
		return
	}
	a.retainedOps = slices.DeleteFunc(a.retainedOps, func(rec *retainedReceiveRecord) bool {
		return rec.opID == opID
	})
}

func (a *Application) isShareInstanceStoppedLocked(instance catalog.ShareInstance) bool {
	if instance.IsZero() {
		return false
	}
	_, stopped := a.senderStops[instance]
	return stopped
}

// A relay verdict ends only the observed link. Keep it just long enough to
// evaluate writers settling now and the next inventory of this destination.
// Separate attempts never contribute candidates to one another.
func (a *Application) applyReceiveStopLocked(stop engine.ReceiveStopEvidence, origin *receiveTransferRecord) {
	if stop.Source == engine.ReceiveShareStopUnconfirmed || (stop.Instance.IsZero() && stop.Scope.IsZero()) {
		return
	}
	if stop.Source == engine.ReceiveShareStopSender && !stop.Instance.IsZero() {
		a.senderStops[stop.Instance] = stop
	} else if a.retainedRoot != "" && a.deps.listRetainedReceives != nil {
		a.pendingRetainedStops = append(a.pendingRetainedStops, stop)
	}
	a.logReceiveStop(stop)
	for _, tr := range a.receives {
		if tr == origin || tr.state == ReceiveTransferCompleted {
			continue
		}
		if tr.running() {
			same := !stop.Instance.IsZero() && stop.Instance == tr.shareInstance
			if stop.Instance.IsZero() || tr.shareInstance.IsZero() {
				same = stop.Scope.SameShare(tr.originalScope) || stop.Scope.SameShare(receivecontract.NewRecoveryScope(tr.capability))
			}
			if same {
				tr.pendingStops = append(tr.pendingStops, stop)
			}
			continue
		}
		a.applyCheckpointStopLocked(tr, stop)
	}
	a.retireStoppedRetainedOpsLocked(stop)
}

func (a *Application) applyCheckpointStopLocked(tr *receiveTransferRecord, stop engine.ReceiveStopEvidence) {
	if tr.state == ReceiveTransferCompleted {
		return
	}
	assessment := stop.Assess(tr.shareInstance, tr.originalScope)
	if !assessment.Covered() {
		if tr.hasRetainedCheckpoint && stop.Related(tr.shareInstance, tr.originalScope) {
			a.logCheckpointDecision(tr.checkpointRef(), assessment, "retain", assessment.Reason())
		}
		// A pause can retain the original A+B checkpoint while its current A-only link ends.
		if tr.hasRetainedCheckpoint && tr.canRetry && !tr.needsInspection && stop.Source == engine.ReceiveShareStopRelays &&
			stop.Covers(tr.shareInstance, receivecontract.NewRecoveryScope(tr.capability)) {
			a.requireReopenedLinkLocked(tr)
		}
		return
	}
	tr.restartOnSettle = nil
	tr.disableContinuation(ReceiveContinuationShareStopped)
	if tr.state == ReceiveTransferPaused {
		tr.state = stoppedPausedTransferState(tr.publishedFiles, tr.hasLocalFault())
	}
	a.retireStoppedTransferCheckpointLocked(tr, assessment)
}

func (a *Application) settlePendingStopsLocked(tr *receiveTransferRecord) {
	for _, stop := range tr.pendingStops {
		a.applyCheckpointStopLocked(tr, stop)
	}
	tr.pendingStops = nil
}

// Each observation must justify retirement on its own. When none does,
// report only a rejection that belongs to this share.
func (ret *retainedReceiveRecord) assessStops(sender engine.ReceiveStopEvidence, stops []engine.ReceiveStopEvidence) engine.ReceiveStopAssessment {
	if assessment := sender.Assess(ret.shareInstance, ret.originalScope); assessment.Covered() {
		return assessment
	}
	var rejected engine.ReceiveStopAssessment
	for _, stop := range stops {
		assessment := stop.Assess(ret.shareInstance, ret.originalScope)
		if assessment.Covered() {
			return assessment
		}
		if stop.Related(ret.shareInstance, ret.originalScope) {
			rejected = assessment
		}
	}
	return rejected
}

// retireStoppedRetainedOpsLocked deletes dead .windshare-tmp/<op>/ checkpoints
// for cross-restart operations whose ShareInstance stopped while keeping a
// session-local ShareStopped row (with Open folder and one-click Dismiss)
// consistent with in-session paused transfers.
func (a *Application) retireStoppedRetainedOpsLocked(stops ...engine.ReceiveStopEvidence) {
	if a.deps.discardReceive == nil || len(a.retainedOps) == 0 || (len(stops) == 0 && len(a.senderStops) == 0) {
		return
	}
	ownedOps := make(map[receivecontract.OperationID]struct{}, len(a.receives))
	for _, tr := range a.receives {
		if !tr.receiveOpID.IsZero() {
			ownedOps[tr.receiveOpID] = struct{}{}
		}
	}
	for _, ret := range a.retainedOps {
		if _, owned := ownedOps[ret.opID]; owned || a.isRetainedDiscardingLocked(ret.opID) {
			continue
		}
		assessment := ret.assessStops(a.senderStops[ret.shareInstance], stops)
		if !assessment.Covered() {
			if assessment.Source != engine.ReceiveShareStopUnconfirmed {
				a.logCheckpointDecision(ret.checkpointRef(), assessment, "retain", assessment.Reason())
			}
			continue
		}
		if ret.running || ret.cleanupErr != nil || (ret.state != recovery.OperationIncomplete && ret.state != recovery.OperationResumable) {
			if len(stops) != 0 {
				a.logProtectedCheckpoint(ret, assessment)
			}
			continue
		}
		if tr := a.materializeStoppedRetainedLocked(ret); tr != nil {
			ownedOps[ret.opID] = struct{}{}
			a.retireStoppedTransferCheckpointLocked(tr, assessment)
			continue
		}
		a.logCheckpointDecision(ret.checkpointRef(), assessment, "retire", assessment.Reason())
		_ = a.discardRetainedLocked(ret)
	}
}

func newReceiveTransferFromRetained(ret *retainedReceiveRecord) *receiveTransferRecord {
	var selectionCopy *transfer.SelectionRules
	var selectionRules transfer.SelectionRules
	if ret.selection != nil {
		copied := *ret.selection
		selectionCopy = &copied
		selectionRules = copied
	}
	saved := ret.savedBytes()
	knownTotal := ret.knownTotalBytes()
	return &receiveTransferRecord{
		id:                    ret.viewID(),
		shareInstance:         ret.shareInstance,
		originalScope:         ret.originalScope,
		selection:             selectionCopy,
		selectionRules:        selectionRules,
		displayName:           ret.destinationName,
		displayKind:           ret.displayKind(),
		destinationRoot:       ret.root,
		destination:           ret.destinationPath(),
		receiveOpID:           ret.opID,
		hasRetainedCheckpoint: true,
		publishedFiles:        ret.publishedFiles,
		publishedBytes:        ret.publishedBytes,
		completedBytes:        saved,
		restartReusableBytes:  saved,
		discoveredBytes:       knownTotal,
		discoveryComplete:     ret.entryKind == recovery.OperationKindFile && knownTotal > 0,
	}
}

func (a *Application) materializeStoppedRetainedLocked(ret *retainedReceiveRecord) *receiveTransferRecord {
	viewID := ret.viewID()
	if len(a.receives) >= maximumOperations {
		return nil
	}
	if _, exists := a.receives[viewID]; exists {
		return nil
	}
	tr := newReceiveTransferFromRetained(ret)
	tr.retainedOrigin = true
	tr.state = stoppedPausedTransferState(ret.publishedFiles, ret.cleanupErr != nil)
	tr.continuation = ReceiveContinuationShareStopped
	tr.restartReusableBytes = 0
	if len(ret.blockedItems) > 0 {
		tr.itemFailures, tr.omittedItemFailures = projectBlockedItemViews(ret.blockedItems)
	}
	a.receives[tr.id] = tr
	return tr
}

// retireStoppedTransferCheckpointLocked deletes a paused/failed transfer's
// dead .windshare-tmp/<op>/ scratch container once its share has ended while
// keeping the in-memory transfer row visible and one-click dismissible.
func (a *Application) retireStoppedTransferCheckpointLocked(tr *receiveTransferRecord, assessment engine.ReceiveStopAssessment) {
	if a.deps.discardReceive == nil || tr.running() || tr.discarding() ||
		!tr.hasRetainedCheckpoint || tr.receiveOpID.IsZero() {
		return
	}
	ref := tr.checkpointRef()
	if tr.needsInspection || tr.attention != "" || tr.hasOutputCleanupError() {
		a.logCheckpointDecision(ref, assessment, "retain", "inspection_required")
		return
	}
	a.logCheckpointDecision(ref, assessment, "retire", assessment.Reason())
	tr.discardKind = receiveDiscardAutoRetire
	root := tr.destinationRoot
	opID := tr.receiveOpID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID)
		a.mu.Lock()
		defer a.mu.Unlock()
		tr.discardKind = receiveDiscardNone
		outcome := classifyReceiveDiscard(report, err)
		a.logCheckpointDiscard(ref, report, outcome, err, false)
		if a.closing || a.receives[tr.id] != tr {
			return
		}
		switch outcome {
		case receiveDiscardIncomplete:
			a.applyReceiveDiscardIncompleteLocked(tr, report)
		case receiveDiscardFailed:
			tr.setCleanupError(engineFailure(receiveDiscardFailedCode, err), engine.ReceiveCleanupOutput)
		case receiveDiscardRetired:
			if err != nil {
				a.logDiscardSettledWithError(tr.id, opID, report.Status, err)
			}
			tr.hasRetainedCheckpoint = false
			tr.attention = ""
			if tr.hasOutputCleanupError() {
				tr.clearCleanupError()
			}
			tr.completedBytes = tr.publishedBytes
			a.removeRetainedByOpIDLocked(opID)
		}
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
	})
}

func (a *Application) promoteRetainedTransferLocked(
	ret *retainedReceiveRecord,
	overrideConn engine.ConnectivityPolicy,
	hasOverride bool,
) error {
	if ret.running || a.isRetainedDiscardingLocked(ret.opID) {
		return errors.New("receive transfer is busy")
	}
	if a.isShareInstanceStoppedLocked(ret.shareInstance) {
		return requestError{
			code: "share_stopped",
			err:  errors.New("share has ended"),
		}
	}
	if a.isSingleFileSourceChangedInstanceLocked(ret.shareInstance) {
		return receiveNeedsNewLinkError()
	}
	if ret.state != recovery.OperationIncomplete && ret.state != recovery.OperationResumable {
		return errors.New("retained receive transfer cannot be resumed")
	}
	if ret.selection == nil || !ret.selection.HasSelection() {
		return errors.New("retained receive transfer lacks resumable selection metadata")
	}
	sessionRec := a.findAttachableSessionByInstanceLocked(ret.shareInstance)
	if sessionRec == nil {
		return requestError{
			code: "receive_session_required",
			err:  errors.New("open the share link before resuming this download"),
		}
	}
	if a.deps.startReceive == nil {
		return errors.New("receive is unavailable in this host")
	}
	if len(a.receives) >= maximumOperations {
		return errors.New("application operation limit reached")
	}
	connectivity := sessionRec.connectivity
	if hasOverride {
		connectivity = overrideConn
	}
	attachCandidate := a.findAttachableSessionLocked(sessionRec.id, ret.shareInstance, connectivity)
	sessionID := sessionRec.id
	if attachCandidate != nil {
		sessionID = attachCandidate.id
	}
	tr := newReceiveTransferFromRetained(ret)
	tr.sessionID = sessionID
	tr.singleFileShare = sessionRec.singleFile != nil
	tr.capability = sessionRec.capability
	tr.connectivity = connectivity
	if tr.displayName == "" {
		tr.displayName = "Shared files"
	}
	tr.createdAt = time.Now()
	tr.state = ReceiveTransferPreparing
	a.receives[tr.id] = tr
	a.launchReceiveTransferLocked(tr, engine.ReceiveResumeExisting, attachCandidate)
	return nil
}

func (a *Application) discardRetainedLocked(ret *retainedReceiveRecord) error {
	if ret.opID.IsZero() {
		return errors.New("receive transfer has no retained partial data to discard")
	}
	if a.isRetainedDiscardingLocked(ret.opID) {
		a.logReceiveCommandIdempotent("receive_discard", ret.viewID(), "already_discarding", "")
		return nil
	}
	if ret.running {
		return errors.New("receive transfer is busy")
	}
	if a.deps.discardReceive == nil {
		return errors.New("receive discard is unavailable in this host")
	}
	// Track in-flight retained discards on Application by OperationID rather
	// than on the retainedReceiveRecord snapshot so concurrent directory rescans
	// and download-root switches cannot orphan the completion writeback.
	a.retainedDiscards[ret.opID] = struct{}{}
	ret.cleanupErr = nil
	root := ret.root
	ref := ret.checkpointRef()
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, ref.id)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.settleRetainedDiscardLocked(root, ref, report, err)
	})
	return nil
}

func (a *Application) settleRetainedDiscardLocked(
	root string,
	ref checkpointRef,
	report recovery.DiscardReport,
	discardErr error,
) {
	opID := ref.id
	delete(a.retainedDiscards, opID)
	sameRoot := sameDestinationRoot(a.retainedRoot, root)
	outcome := classifyReceiveDiscard(report, discardErr)
	a.logCheckpointDiscard(ref, report, outcome, discardErr, !sameRoot)
	if a.closing {
		return
	}
	live := a.findRetainedByOpIDLocked(opID)
	if live != nil && !sameDestinationRoot(live.root, root) {
		live = nil
	}
	switch outcome {
	case receiveDiscardIncomplete:
		if live != nil {
			live.cleanupErr = discardReportFailure(report)
			switch report.Status {
			case recovery.DiscardCleanupPending:
				live.state = recovery.OperationCleanupPending
				live.attention = report.Attention
			case recovery.DiscardNeedsAttention:
				live.state = recovery.OperationNeedsAttention
				live.attention = report.Attention
			}
			if len(report.BlockedItems) > 0 {
				live.blockedItems = slices.Clone(report.BlockedItems)
			}
		}
	case receiveDiscardFailed:
		if live != nil {
			live.cleanupErr = engineFailure(receiveDiscardFailedCode, discardErr)
		}
	case receiveDiscardRetired:
		if discardErr != nil {
			a.logDiscardSettledWithError(retainedViewID(opID), opID, report.Status, discardErr)
		}
		if live != nil {
			a.removeRetainedByOpIDLocked(opID)
		}
	}
	if sameRoot {
		a.scheduleRetainedRefreshLocked()
	}
	a.snapshotLocked()
}

func (a *Application) receiveDiscardLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if !validOperation(request.OperationID) {
		return errors.New("operation_id must contain 1–128 bytes")
	}
	tr, ok := a.receives[request.OperationID]
	if !ok {
		if ret := a.findRetainedByViewIDLocked(request.OperationID); ret != nil {
			return a.discardRetainedLocked(ret)
		}
		if a.deps.discardReceive == nil {
			return errors.New("receive discard is unavailable in this host")
		}
		a.logReceiveCommandIdempotent("receive_discard", request.OperationID, "already_absent", "")
		return nil
	}
	if tr.discardKind == receiveDiscardManual {
		a.logReceiveCommandIdempotent("receive_discard", request.OperationID, "already_discarding", tr.state)
		return nil
	}
	if tr.running() || tr.discarding() {
		return errors.New("receive transfer is busy")
	}
	if !tr.hasRetainedCheckpoint || tr.receiveOpID.IsZero() {
		return errors.New("receive transfer has no retained partial data to discard")
	}
	if a.deps.discardReceive == nil {
		return errors.New("receive discard is unavailable in this host")
	}
	tr.discardKind = receiveDiscardManual
	tr.clearErrors()
	root := tr.destinationRoot
	opID := tr.receiveOpID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID)
		a.mu.Lock()
		defer a.mu.Unlock()
		tr.discardKind = receiveDiscardNone
		if a.closing || a.receives[tr.id] != tr {
			return
		}
		switch classifyReceiveDiscard(report, err) {
		case receiveDiscardIncomplete:
			a.applyReceiveDiscardIncompleteLocked(tr, report)
		case receiveDiscardFailed:
			tr.setCleanupError(engineFailure(receiveDiscardFailedCode, err), engine.ReceiveCleanupOutput)
		case receiveDiscardRetired:
			if err != nil {
				a.logDiscardSettledWithError(tr.id, opID, report.Status, err)
			}
			a.removeRetainedByOpIDLocked(opID)
			delete(a.receives, tr.id)
		}
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
	})
	return nil
}

func (a *Application) applyReceiveDiscardIncompleteLocked(
	tr *receiveTransferRecord,
	report recovery.DiscardReport,
) {
	if attention := receiveDiscardAttention(report); attention != "" {
		a.markReceiveAttentionLocked(tr, attention, report.BlockedItems)
	}
	tr.setCleanupError(discardReportFailure(report), engine.ReceiveCleanupOutput)
}

func (a *Application) markReceiveAttentionLocked(
	tr *receiveTransferRecord,
	attention string,
	blockedItems []recovery.BlockedItem,
) {
	tr.hasRetainedCheckpoint = true
	tr.needsInspection = true
	tr.retryableAfterInspection = false
	tr.attention = attention
	tr.state = ReceiveTransferFailed
	tr.canRetry = false
	tr.restartReusableBytes = 0
	if isLinkExhaustionPrimaryFailure(tr.continuation, tr.err) {
		tr.err = nil
	}
	// Stale non-output runtime teardown warnings must never shadow an
	// authoritative on-disk attention state discovered after settlement.
	if tr.cleanupScope == engine.ReceiveCleanupRuntime {
		tr.clearCleanupError()
	}
	if len(blockedItems) > 0 && len(tr.itemFailures) == 0 {
		tr.itemFailures, tr.omittedItemFailures = projectBlockedItemViews(blockedItems)
	}
}

// syncOwnedReceiveAttentionLocked mirrors authoritative on-disk cleanup and
// attention states onto idle in-memory transfers owning the same receiveOpID so
// in-session and post-restart projections never diverge.
func (a *Application) syncOwnedReceiveAttentionLocked() {
	if len(a.retainedOps) == 0 || len(a.receives) == 0 {
		return
	}
	retainedByOp := make(map[receivecontract.OperationID]*retainedReceiveRecord, len(a.retainedOps))
	for _, ret := range a.retainedOps {
		if !ret.opID.IsZero() {
			retainedByOp[ret.opID] = ret
		}
	}
	for _, tr := range a.receives {
		if tr.running() || tr.discarding() || tr.state == ReceiveTransferCompleted || tr.receiveOpID.IsZero() {
			continue
		}
		ret, ok := retainedByOp[tr.receiveOpID]
		if !ok || !sameDestinationRoot(ret.root, tr.destinationRoot) {
			continue
		}
		if ret.state == recovery.OperationCleanupPending || ret.state == recovery.OperationNeedsAttention {
			a.markReceiveAttentionLocked(tr, retainedAttentionCode(ret.state, ret.attention), ret.blockedItems)
			continue
		}
		// Pure in-memory inspection (e.g. Authority.Close failed while releasing
		// handles) clears once an idle disk scan confirms task.lock is free and
		// the on-disk checkpoint journal is healthy, preserving resumability.
		if tr.needsInspection && tr.attention == "" && tr.retryableAfterInspection &&
			!tr.continuation.cannotContinueOnLink() && !ret.running &&
			(ret.state == recovery.OperationResumable || ret.state == recovery.OperationIncomplete) {
			a.clearVerifiedReceiveInspectionLocked(tr, ret)
		}
	}
}

func (a *Application) clearVerifiedReceiveInspectionLocked(tr *receiveTransferRecord, ret *retainedReceiveRecord) {
	var clearedCleanupCode string
	// Only clear task-settlement output cleanup errors resolved by this disk
	// scan; preserve explicit discard_failed errors from Discard or Redownload.
	if tr.hasOutputCleanupError() && tr.cleanupErr.Code != receiveDiscardFailedCode {
		clearedCleanupCode = tr.cleanupErr.Code
		tr.clearCleanupError()
	}
	tr.needsInspection = false
	tr.canRetry = true
	if tr.state == ReceiveTransferFailed && tr.err == nil && !tr.hasOutputCleanupError() {
		tr.state = ReceiveTransferPaused
	}
	a.logReceiveInspectionClearedLocked(tr, ret.state, clearedCleanupCode)
}

type receiveDiscardOutcome uint8

const (
	// receiveDiscardRetired means the scratch directory is confirmed gone from
	// disk (deleted by this discard or already absent before discard ran).
	receiveDiscardRetired receiveDiscardOutcome = iota
	// receiveDiscardIncomplete means discard stopped with a structured
	// cleanup_pending or needs_attention report that requires user attention.
	receiveDiscardIncomplete
	// receiveDiscardFailed means discard could not confirm removal (for example
	// busy, access denied, or I/O error) and scratch files may remain on disk.
	receiveDiscardFailed
)

func classifyReceiveDiscard(report recovery.DiscardReport, err error) receiveDiscardOutcome {
	// Evaluate structured reports before generic errors: native discard returns
	// DiscardCleanupPending alongside the OS removal error, and returns
	// Discarded alongside a trailing FailureClose after removal already succeeded.
	switch report.Status {
	case recovery.DiscardCleanupPending, recovery.DiscardNeedsAttention:
		return receiveDiscardIncomplete
	case recovery.Discarded:
		return receiveDiscardRetired
	case "":
		if isRetainedOperationAbsentError(err) {
			return receiveDiscardRetired
		}
		if err != nil {
			return receiveDiscardFailed
		}
		return receiveDiscardIncomplete
	default:
		return receiveDiscardIncomplete
	}
}

func isRetainedOperationAbsentError(err error) bool {
	if err == nil || errors.Is(err, recovery.ErrBusy) {
		return false
	}
	return isMissingRetainedRootError(err)
}

func isMissingRetainedRootError(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureDestinationBinding &&
		described.DestinationBinding == engine.DestinationBindingNotFound
}
