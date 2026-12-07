package desktop

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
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
	destinationName   string
	physicalName      string
	entryKind         recovery.OperationKind
	selection         *transfer.SelectionRules
	publishedFiles    uint64
	publishedBytes    uint64
	partialFiles      uint64
	stagedBytes       uint64
	partialTotalBytes uint64
	discarding        bool
	err               *Failure
}

func retainedViewID(id receivecontract.OperationID) string {
	return retainedViewIDPrefix + encodeIdentity(id[:])
}

func (r *retainedReceiveRecord) viewID() string {
	return retainedViewID(r.opID)
}

func (r *retainedReceiveRecord) savedBytes() uint64 {
	if r.stagedBytes > ^uint64(0)-r.publishedBytes {
		return ^uint64(0)
	}
	return r.publishedBytes + r.stagedBytes
}

func (r *retainedReceiveRecord) knownTotalBytes() uint64 {
	if r.partialTotalBytes > ^uint64(0)-r.publishedBytes {
		return ^uint64(0)
	}
	return r.publishedBytes + r.partialTotalBytes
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
	dest := strings.TrimSpace(input.Destination)
	if dest == "" {
		return nil
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return requestError{code: "invalid_destination", err: err}
	}
	clean := filepath.Clean(absDest)
	if clean != a.retainedRoot {
		a.retainedRoot = clean
		a.retainedOps = nil
		a.finalizeReconcilingBlockedLocked()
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
			if isMissingRetainedRootError(err) {
				a.retainedOps = nil
				a.finalizeReconcilingBlockedLocked()
				a.snapshotLocked()
				return
			}
			f := engineFailure("retained_scan_failed", err)
			a.deps.log("host.receive_retained_scan_failed", map[string]any{
				"error_code":        f.Code,
				"engine_error_code": f.EngineCode,
			})
			if a.finalizeReconcilingBlockedLocked() {
				a.snapshotLocked()
			}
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
			rec.discarding = prev.discarding
			rec.err = cloneFailure(prev.err)
		}
		next = append(next, rec)
	}
	a.retainedOps = next
	a.syncOwnedReceiveAttentionLocked()
	a.retireStoppedRetainedOpsLocked()
	a.reconcileBlockedReceivesLocked()
	a.finalizeReconcilingBlockedLocked()
}

func (a *Application) canReconcileBlockedViaScanLocked(tr *receiveTransferRecord) bool {
	return !a.closing && a.deps.listRetainedReceives != nil &&
		a.retainedRoot != "" && sameDestinationRoot(a.retainedRoot, tr.destinationRoot)
}

func (a *Application) retireBlockedAttemptLocked(tr *receiveTransferRecord, ret *retainedReceiveRecord) {
	delete(a.receives, tr.id)
	a.deps.log("host.receive_blocked_attempt_reconciled", map[string]any{
		"operation_id":          tr.id,
		"blocking_operation_id": encodeIdentity(tr.blockingOpID[:]),
		"retained_operation_id": ret.viewID(),
		"retained_state":        string(ret.state),
		"retained_running":      ret.running,
	})
}

func (a *Application) reconcileBlockedReceiveLocked(tr *receiveTransferRecord) bool {
	if !tr.receiveOpID.IsZero() || tr.blockingOpID.IsZero() {
		return false
	}
	for _, ret := range a.retainedOps {
		if ret.opID == tr.blockingOpID && sameDestinationRoot(ret.root, tr.destinationRoot) {
			a.retireBlockedAttemptLocked(tr, ret)
			return true
		}
	}
	return false
}

// reconcileBlockedReceivesLocked retires unowned preparation-rejection records
// once the authoritative persisted operation blocking them is loaded into
// retainedOps, avoiding duplicate Failed + Retained rows while preserving
// fallback visibility when the destination is outside retainedRoot.
func (a *Application) reconcileBlockedReceivesLocked() {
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
		if tr.admitting || tr.task != nil || tr.discarding || !tr.receiveOpID.IsZero() || tr.blockingOpID.IsZero() {
			continue
		}
		ret, ok := retainedByOp[tr.blockingOpID]
		if !ok || !sameDestinationRoot(ret.root, tr.destinationRoot) {
			continue
		}
		a.retireBlockedAttemptLocked(tr, ret)
	}
}

func (a *Application) finalizeReconcilingBlockedLocked() bool {
	changed := false
	for _, tr := range a.receives {
		if !tr.reconcilingBlocked {
			continue
		}
		tr.reconcilingBlocked = false
		changed = true
		if a.isShareInstanceStoppedLocked(tr.shareInstance) {
			tr.continuation = ReceiveContinuationShareStopped
			tr.canRetry = false
			tr.restartReusableBytes = 0
		}
		switch {
		case tr.pauseRequested && !a.closing:
			tr.state = ReceiveTransferPaused
			tr.err = nil
			tr.canRetry = !tr.continuation.cannotContinueOnLink() && !tr.needsInspection
		case a.closing:
			tr.state = ReceiveTransferCancelled
			tr.err = nil
			tr.canRetry = false
		default:
			tr.state = ReceiveTransferFailed
		}
		a.deps.log("host.receive_blocked_attempt_fallback", map[string]any{
			"operation_id":          tr.id,
			"blocking_operation_id": encodeIdentity(tr.blockingOpID[:]),
			"state":                 tr.state,
		})
	}
	return changed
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
		tr.restartReusableBytes = 0
		if tr.hasRetainedCheckpoint && !tr.needsInspection && tr.attention == "" && !tr.receiveOpID.IsZero() && !tr.discarding {
			a.retireStoppedTransferCheckpointLocked(tr)
		}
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
		if !a.isShareInstanceStoppedLocked(ret.shareInstance) || ret.running || ret.discarding || ret.err != nil {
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
	tr.state = ReceiveTransferPaused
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
	if a.deps.discardReceive == nil || tr.running() || tr.discarding ||
		!tr.hasRetainedCheckpoint || tr.receiveOpID.IsZero() {
		return
	}
	tr.discarding = true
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
		switch {
		case report.Status == recovery.DiscardCleanupPending, report.Status == recovery.DiscardNeedsAttention:
			a.applyReceiveDiscardIncompleteLocked(tr, report, true)
		case err != nil:
			if tr.err == nil {
				tr.err = engineFailure("discard_failed", err)
			}
		case report.Status == recovery.Discarded:
			tr.hasRetainedCheckpoint = false
			tr.attention = ""
			tr.completedBytes = tr.publishedBytes
			a.removeRetainedByOpIDLocked(opID)
			a.deps.log("host.receive_stopped_checkpoint_retired", map[string]any{
				"operation_id":         tr.id,
				"receive_operation_id": encodeIdentity(opID[:]),
				"retained_origin":      tr.retainedOrigin,
				"published_files":      tr.publishedFiles,
			})
		default:
			a.applyReceiveDiscardIncompleteLocked(tr, report, true)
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
	if ret.running || ret.discarding {
		return errors.New("receive transfer is busy")
	}
	if a.isShareInstanceStoppedLocked(ret.shareInstance) {
		return requestError{
			code: "share_stopped",
			err:  errors.New("share has ended"),
		}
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
	if ret.running || ret.discarding {
		return errors.New("receive transfer is busy")
	}
	if a.deps.discardReceive == nil {
		return errors.New("receive discard is unavailable in this host")
	}
	ret.discarding = true
	ret.err = nil
	root := ret.root
	opID := ret.opID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID)
		a.mu.Lock()
		defer a.mu.Unlock()
		ret.discarding = false
		switch {
		case report.Status == recovery.DiscardCleanupPending, report.Status == recovery.DiscardNeedsAttention:
			ret.err = discardReportFailure(report)
			if report.Status == recovery.DiscardCleanupPending {
				ret.state = recovery.OperationCleanupPending
			} else {
				ret.state = recovery.OperationNeedsAttention
			}
			ret.attention = report.Attention
		case err != nil:
			ret.err = engineFailure("discard_failed", err)
		case report.Status == recovery.Discarded:
			a.removeRetainedByOpIDLocked(opID)
		default:
			ret.err = discardReportFailure(report)
		}
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
	})
	return nil
}

// deduplicateReceiveDownloadLocked enforces single ownership per logical
// (shareInstance, destinationRoot, selection) target so re-triggering an active,
// pausing, paused, or retained download never forks a conflicting record.
func (a *Application) deduplicateReceiveDownloadLocked(
	requestOpID, sessionID string,
	sessionRec *receiveSessionRecord,
	shareInstance catalog.ShareInstance,
	capability link.Link,
	connectivity engine.ConnectivityPolicy,
	absDest string,
	rules transfer.SelectionRules,
) (bool, error) {
	if shareInstance.IsZero() {
		return false, nil
	}
	if existing := a.findMatchingReceiveLocked(shareInstance, absDest, rules); existing != nil {
		switch {
		case existing.running() && !existing.pauseRequested:
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "already_running", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return true, nil
		case existing.running() && existing.pauseRequested:
			existing.restartOnSettle = &receiveRestartRequest{sessionID: sessionID, capability: capability, connectivity: connectivity}
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "queued_after_pause", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return true, nil
		case existing.discarding:
			return true, errors.New("receive transfer is busy")
		case existing.continuation == ReceiveContinuationShareStopped || a.isShareInstanceStoppedLocked(shareInstance):
			return true, requestError{
				code: "share_stopped",
				err:  errors.New("share has ended"),
			}
		case existing.continuation == ReceiveContinuationSourceChanged:
			return true, receiveNeedsNewLinkError()
		case existing.attention != "":
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "needs_attention", "existing_operation_id": existing.id,
				"requested_operation_id": requestOpID, "attention": existing.attention,
			})
			return true, receiveNeedsAttentionError()
		case existing.canRetry && !existing.continuation.cannotContinueOnLink():
			a.restartReceiveTransferLocked(existing, sessionID, capability, connectivity)
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "resumed_existing", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return true, nil
		case !existing.hasRetainedCheckpoint:
			a.restartReceiveTransferLocked(existing, sessionID, capability, connectivity)
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "restarted_failed", "existing_operation_id": existing.id, "requested_operation_id": requestOpID,
			})
			return true, nil
		default:
			return true, requestError{
				code: "receive_requires_attention",
				err:  errors.New("unfinished download requires redownload or discard before starting again"),
			}
		}
	}
	return a.deduplicateRetainedDownloadLocked(requestOpID, sessionRec, shareInstance, connectivity, absDest, rules)
}

func (a *Application) deduplicateRetainedDownloadLocked(
	requestOpID string,
	sessionRec *receiveSessionRecord,
	shareInstance catalog.ShareInstance,
	connectivity engine.ConnectivityPolicy,
	absDest string,
	rules transfer.SelectionRules,
) (bool, error) {
	var resumable, attention *retainedReceiveRecord
	for _, ret := range a.retainedOps {
		if ret.shareInstance != shareInstance || !sameDestinationRoot(ret.root, absDest) ||
			ret.selection == nil || !ret.selection.Equal(rules) {
			continue
		}
		if ret.discarding {
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "retained_discarding", "existing_operation_id": ret.viewID(), "requested_operation_id": requestOpID,
			})
			return true, errors.New("receive transfer is busy")
		}
		if ret.running {
			a.deps.log("host.receive_download_deduplicated", map[string]any{
				"reason": "retained_running", "existing_operation_id": ret.viewID(), "requested_operation_id": requestOpID,
			})
			return true, receiveAlreadyRunningError()
		}
		switch ret.state {
		case recovery.OperationIncomplete, recovery.OperationResumable:
			if resumable == nil {
				resumable = ret
			}
		case recovery.OperationCleanupPending, recovery.OperationNeedsAttention:
			if attention == nil {
				attention = ret
			}
		}
	}
	if resumable != nil && sessionRec != nil {
		a.deps.log("host.receive_download_deduplicated", map[string]any{
			"reason": "promoted_retained", "existing_operation_id": resumable.viewID(), "requested_operation_id": requestOpID,
		})
		return true, a.promoteRetainedTransferLocked(resumable, connectivity, true)
	}
	if attention != nil {
		a.deps.log("host.receive_download_deduplicated", map[string]any{
			"reason": "retained_needs_attention", "existing_operation_id": attention.viewID(),
			"requested_operation_id": requestOpID, "attention": string(attention.attention),
		})
		return true, receiveNeedsAttentionError()
	}
	return false, nil
}

func (a *Application) findMatchingReceiveLocked(
	shareInstance catalog.ShareInstance,
	absDest string,
	rules transfer.SelectionRules,
) *receiveTransferRecord {
	var idleMatch *receiveTransferRecord
	for _, tr := range a.receives {
		if tr.state == ReceiveTransferCompleted || tr.shareInstance != shareInstance ||
			!sameDestinationRoot(tr.destinationRoot, absDest) || !tr.selectionRules.Equal(rules) {
			continue
		}
		if tr.running() || tr.discarding {
			return tr
		}
		if idleMatch == nil || tr.createdAt.After(idleMatch.createdAt) {
			idleMatch = tr
		}
	}
	return idleMatch
}

func (a *Application) restartReceiveTransferLocked(
	tr *receiveTransferRecord,
	sessionID string,
	capability link.Link,
	connectivity engine.ConnectivityPolicy,
) {
	tr.capability = capability
	tr.connectivity = connectivity
	tr.createdAt = time.Now()
	if sessionID != "" {
		tr.sessionID = sessionID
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
}

func (a *Application) evictSupersededReceiveOpLocked(owner *receiveTransferRecord) {
	for id, other := range a.receives {
		if other == owner || other.running() || other.discarding || other.state == ReceiveTransferCompleted {
			continue
		}
		if !other.receiveOpID.IsZero() && other.receiveOpID == owner.receiveOpID &&
			sameDestinationRoot(other.destinationRoot, owner.destinationRoot) {
			delete(a.receives, id)
			a.deps.log("host.receive_operation_reclaimed", map[string]any{
				"owner_operation_id":   owner.id,
				"evicted_operation_id": id,
				"receive_operation_id": encodeIdentity(owner.receiveOpID[:]),
			})
		}
	}
}
