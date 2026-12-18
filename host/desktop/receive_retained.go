package desktop

import (
	"errors"
	"io/fs"
	"path/filepath"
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
	root            string
	opID            receivecontract.OperationID
	state           recovery.OperationState
	attention       recovery.AttentionReason
	running         bool
	blockedItems    []recovery.BlockedItem
	shareInstance   catalog.ShareInstance
	destinationName string
	physicalName    string
	entryKind       recovery.OperationKind
	selection       *transfer.SelectionRules
	delivery        *recovery.FinalizedDelivery
	receiveProgress
	knownTotalBytes uint64
	cleanupErr      *Failure
}

func retainedViewID(id receivecontract.OperationID) string {
	return retainedViewIDPrefix + encodeIdentity(id[:])
}

func (r *retainedReceiveRecord) viewID() string {
	return retainedViewID(r.opID)
}

func (r *retainedReceiveRecord) destinationPath() string {
	if r.physicalName == "" {
		return ""
	}
	return filepath.Join(r.root, r.physicalName)
}

func (r *retainedReceiveRecord) displayKind() string {
	switch r.entryKind {
	case recovery.OperationKindFile:
		return "file"
	case recovery.OperationKindDirectory:
		if r.selection != nil && r.selection.Mode() == transfer.SelectionByCatalogPath {
			return "selection"
		}
		return "directory"
	default:
		return "directory"
	}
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
		a.retainedOps = nil
	}
	return nil
}

// A full refresh may follow a CLI retry. Until the inventory is readable,
// a previously empty checkpoint is no longer enough for one-click discard.
func (a *Application) scheduleRetainedRefreshLocked() {
	a.reconcileRetainedOperationsLocked(a.retainedRoot)
}

// A local settlement only invalidates the operations it touched. Publishing
// a temporary unknown for unrelated rows would change their discard policy
// and advance the snapshot revision even when nothing on disk changed.
func (a *Application) reconcileRetainedOperationsLocked(changedRoot string, ids ...receivecontract.OperationID) {
	if a.closing || changedRoot == "" {
		return
	}
	a.invalidateEmptyCheckpointsLocked(changedRoot, ids)
	root := a.retainedRoot
	if a.deps.listRetainedReceives == nil || root == "" || !sameDestinationRoot(root, changedRoot) {
		return
	}
	a.retainedScanSeq++
	seq := a.retainedScanSeq
	a.work.Go(func() {
		snap, err := a.deps.listRetainedReceives(a.lifetime, root)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closing || seq != a.retainedScanSeq || root != a.retainedRoot {
			return
		}
		if err == nil {
			a.applyRetainedSnapshotLocked(root, snap)
		} else {
			a.invalidateEmptyCheckpointsLocked(root, nil)
			if isMissingRetainedRootError(err) {
				a.retainedOps = nil
			} else {
				f := engineFailure("retained_scan_failed", err)
				a.deps.log("host.receive_retained_scan_failed", map[string]any{
					"scan_seq":          seq,
					"error_code":        f.Code,
					"engine_error_code": f.EngineCode,
				})
			}
		}
		a.snapshotLocked()
	})
}

// No IDs means a directory refresh. A settlement with an unbound operation
// supplies a zero ID, which must never be interpreted as a wildcard.
func (a *Application) invalidateEmptyCheckpointsLocked(root string, ids []receivecontract.OperationID) {
	matches := func(id receivecontract.OperationID) bool {
		return len(ids) == 0 || !id.IsZero() && slices.Contains(ids, id)
	}
	for _, ret := range a.retainedOps {
		if matches(ret.opID) && sameDestinationRoot(ret.root, root) {
			ret.invalidateEmptyCheckpoint()
		}
	}
	for _, tr := range a.receives {
		if matches(tr.receiveOpID) && sameDestinationRoot(tr.destinationRoot, root) {
			tr.invalidateEmptyCheckpoint()
		}
	}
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
	a.syncOwnedReceiveRecoveryLocked(root)
	a.retireStoppedRetainedOpsLocked()
}

func retainedRecordFromOperation(root string, op recovery.Operation) *retainedReceiveRecord {
	rec := &retainedReceiveRecord{
		root:            root,
		opID:            op.ID,
		state:           op.State,
		attention:       op.Attention,
		running:         op.Running,
		blockedItems:    slices.Clone(op.BlockedItems),
		receiveProgress: progressFromInventory(op.Retained),
	}
	if op.Running || op.State == recovery.OperationNeedsAttention || op.State == recovery.OperationCleanupPending {
		rec.checkpoint = checkpointUnknown
	}
	if meta := op.Retained.Clone(); meta != nil {
		rec.shareInstance = meta.ShareInstance
		rec.destinationName = meta.DestinationName
		rec.physicalName = meta.PhysicalName
		rec.entryKind = meta.EntryKind
		rec.selection = meta.Selection
		rec.delivery = meta.Delivery
		rec.knownTotalBytes = sumReceiveBytes(meta.PublishedBytes, meta.PartialTotalBytes)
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
	_, stopped := a.stoppedShareInstances[instance]
	return stopped
}

// stoppedPausedTransferState converts a paused transfer whose share link can
// no longer continue into its terminal presentation state so dead records never
// claim to be resumable. Clean pauses with already-published files surface as
// Partial; zero-delivery or fault/inspection-bearing records surface as Failed.
func stoppedPausedTransferState(publishedFiles uint64, hasLocalFault bool) ReceiveTransferState {
	if publishedFiles > 0 && !hasLocalFault {
		return ReceiveTransferPartial
	}
	return ReceiveTransferFailed
}

// markShareInstanceStoppedLocked promotes share termination to a ShareInstance-wide
// authority so paused, failed, settling, and cross-restart retained transfers for
// the same share never offer doomed resume or re-open actions, and automatically
// retires idle scratch checkpoints so destination names and .part storage are freed
// for a replacement link.
func (a *Application) markShareInstanceStoppedLocked(instance catalog.ShareInstance) {
	if instance.IsZero() {
		return
	}
	if _, already := a.stoppedShareInstances[instance]; !already {
		a.stoppedShareInstances[instance] = struct{}{}
		a.deps.log("host.receive_share_instance_stopped", map[string]any{
			"share_instance": encodeIdentity(instance[:]),
		})
	}
	for _, tr := range a.receives {
		if tr.shareInstance != instance || tr.state == ReceiveTransferCompleted {
			continue
		}
		tr.restartOnSettle = nil
		if tr.running() {
			continue
		}
		tr.continuation = ReceiveContinuationShareStopped
		tr.canRetry = false
		tr.retryableAfterInspection = false
		tr.restartReusableBytes = 0
		if tr.state == ReceiveTransferPaused {
			tr.state = stoppedPausedTransferState(tr.publishedFiles, tr.hasLocalFault())
		}
		a.retireStoppedTransferCheckpointLocked(tr)
	}
	a.retireStoppedRetainedOpsLocked()
}

// retireStoppedRetainedOpsLocked deletes dead .windshare-tmp/<op>/ checkpoints
// for cross-restart operations whose ShareInstance stopped while keeping a
// session-local ShareStopped row (with Open folder and one-click Dismiss)
// consistent with in-session paused transfers.
func (a *Application) retireStoppedRetainedOpsLocked() {
	if a.deps.discardReceive == nil || len(a.stoppedShareInstances) == 0 {
		return
	}
	ownedOps := make(map[receivecontract.OperationID]struct{}, len(a.receives))
	for _, tr := range a.receives {
		if !tr.receiveOpID.IsZero() {
			ownedOps[tr.receiveOpID] = struct{}{}
		}
	}
	for _, ret := range a.retainedOps {
		if !a.isShareInstanceStoppedLocked(ret.shareInstance) || ret.running || a.isRetainedDiscardingLocked(ret.opID) || ret.cleanupErr != nil {
			continue
		}
		if _, owned := ownedOps[ret.opID]; owned {
			continue
		}
		if ret.state != recovery.OperationIncomplete && ret.state != recovery.OperationResumable {
			continue
		}
		if tr := a.materializeStoppedRetainedLocked(ret); tr != nil {
			ownedOps[ret.opID] = struct{}{}
			a.retireStoppedTransferCheckpointLocked(tr)
			continue
		}
		_ = a.discardRetainedLocked(ret)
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
func (a *Application) retireStoppedTransferCheckpointLocked(tr *receiveTransferRecord) {
	if a.deps.discardReceive == nil || tr.running() || tr.discarding() ||
		!tr.retention.HasRetainedOutput() || tr.receiveOpID.IsZero() {
		return
	}
	if tr.needsInspection || tr.attention != "" || tr.hasOutputCleanupError() {
		a.deps.log("host.receive_stopped_checkpoint_preserved", map[string]any{
			"operation_id":         tr.id,
			"receive_operation_id": encodeIdentity(tr.receiveOpID[:]),
			"needs_inspection":     tr.needsInspection,
			"attention":            tr.attention,
			"output_cleanup_error": tr.hasOutputCleanupError(),
		})
		return
	}
	tr.discardKind = receiveDiscardAutoRetire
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
			tr.clearRetainedProgress()
			tr.attention = ""
			if tr.hasOutputCleanupError() {
				tr.clearCleanupError()
			}
			tr.completedBytes = tr.publishedBytes
			a.removeRetainedByOpIDLocked(opID)
			a.deps.log("host.receive_stopped_checkpoint_retired", map[string]any{
				"operation_id":         tr.id,
				"receive_operation_id": encodeIdentity(opID[:]),
				"retained_origin":      tr.retainedOrigin,
				"published_files":      tr.publishedFiles,
			})
		}
		a.reconcileRetainedOperationsLocked(root, opID)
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
	opID := ret.opID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.settleRetainedDiscardLocked(ret, report, err)
	})
	return nil
}

func (a *Application) settleRetainedDiscardLocked(
	original *retainedReceiveRecord,
	report recovery.DiscardReport,
	discardErr error,
) {
	root, opID := original.root, original.opID
	delete(a.retainedDiscards, opID)
	if a.closing {
		return
	}
	sameRoot := sameDestinationRoot(a.retainedRoot, root)
	live := a.findRetainedByOpIDLocked(opID)
	if live != nil && !sameDestinationRoot(live.root, root) {
		live = nil
	}
	outcome := classifyReceiveDiscard(report, discardErr)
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
		// A concurrent inventory can already be empty. Keep the original
		// receipt as dismissible, session-local history only after retirement.
		if sameRoot && original.delivery != nil && original.delivery.SourceOmittedEntries == 0 &&
			len(a.receives) < maximumOperations && a.receives[original.viewID()] == nil {
			tr := newReceiveTransferFromRetained(original)
			tr.markDelivered(nil)
			a.receives[tr.id] = tr
		}
	}
	if !sameRoot || (live == nil && outcome != receiveDiscardRetired) {
		fields := map[string]any{
			"receive_operation_id": encodeIdentity(opID[:]),
			"status":               string(report.Status),
			"root_changed":         !sameRoot,
		}
		if discardErr != nil {
			fields["error"] = discardErr.Error()
		}
		a.deps.log("host.receive_retained_discard_settled", fields)
	}
	a.reconcileRetainedOperationsLocked(root, opID)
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
	if !tr.retention.HasRetainedOutput() || tr.receiveOpID.IsZero() {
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
			if tr.state == ReceiveTransferCompleted {
				tr.markDelivered(nil)
			} else {
				delete(a.receives, tr.id)
			}
		}
		a.reconcileRetainedOperationsLocked(root, opID)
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
	tr.attention = attention
	if tr.hasFinalizedDelivery() {
		return
	}
	if !tr.receiveOpID.IsZero() {
		tr.checkpoint = checkpointUnknown
		switch attention {
		case receiveAttentionCleanupPending:
			tr.retention = engine.ReceiveRetentionCleanupPending
		case string(recovery.AttentionUnclaimed):
			tr.retention = engine.ReceiveRetentionCleanupReview
		default:
			tr.retention = engine.ReceiveRetentionCheckpoints
		}
	}
	tr.needsInspection = true
	tr.retryableAfterInspection = false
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

// A settled attempt may have received no data while an older checkpoint
// still needs protection. Only an idle inventory can see that evidence.
func (a *Application) syncOwnedReceiveRecoveryLocked(root string) {
	if len(a.receives) == 0 {
		return
	}
	retainedByOp := make(map[receivecontract.OperationID]*retainedReceiveRecord, len(a.retainedOps))
	for _, ret := range a.retainedOps {
		if !ret.opID.IsZero() {
			retainedByOp[ret.opID] = ret
		}
	}
	for _, tr := range a.receives {
		if tr.running() || tr.discarding() || tr.hasFinalizedDelivery() || tr.receiveOpID.IsZero() ||
			!sameDestinationRoot(root, tr.destinationRoot) {
			continue
		}
		// Missing, busy or unreadable entries cannot certify an empty checkpoint.
		tr.invalidateEmptyCheckpoint()
		ret, ok := retainedByOp[tr.receiveOpID]
		if !ok {
			continue
		}
		if ret.state == recovery.OperationCleanupPending || ret.state == recovery.OperationNeedsAttention {
			a.markReceiveAttentionLocked(tr, retainedAttentionCode(ret.state, ret.attention), ret.blockedItems)
			continue
		}
		if ret.running {
			continue
		}
		// A retry in another process may have restored or invalidated a
		// checkpoint. Replace the affected counters together, never mid-transfer.
		tr.applyInventoryProgress(ret)
		// Pure in-memory inspection (e.g. Authority.Close failed while releasing
		// handles) clears once an idle disk scan confirms task.lock is free and
		// the on-disk checkpoint journal is healthy, preserving resumability.
		if tr.needsInspection && tr.attention == "" && tr.retryableAfterInspection &&
			!tr.continuation.cannotContinueOnLink() &&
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
