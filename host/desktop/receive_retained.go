package desktop

import (
	"errors"
	"io/fs"
	"path/filepath"
	"runtime"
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
			rec.discarding = prev.discarding
			rec.err = cloneFailure(prev.err)
		}
		next = append(next, rec)
	}
	a.retainedOps = next
	a.retireStoppedRetainedOpsLocked()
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

func (a *Application) findAttachableSessionByInstanceLocked(instance catalog.ShareInstance) *receiveSessionRecord {
	if instance.IsZero() {
		return nil
	}
	if a.receiveStage != nil && a.receiveStage.attachable() && a.receiveStage.shareInstance == instance {
		return a.receiveStage
	}
	for _, rec := range a.receiveSessions {
		if rec.attachable() && rec.shareInstance == instance {
			return rec
		}
	}
	return nil
}

func (a *Application) findAttachableSessionLocked(
	sessionID string,
	instance catalog.ShareInstance,
	connectivity engine.ConnectivityPolicy,
) *receiveSessionRecord {
	if candidate := a.receiveSessions[sessionID]; candidate != nil && candidate.attachable() && candidate.connectivity == connectivity {
		return candidate
	}
	if instance.IsZero() {
		return nil
	}
	if a.receiveStage != nil && a.receiveStage.attachable() && a.receiveStage.shareInstance == instance && a.receiveStage.connectivity == connectivity {
		return a.receiveStage
	}
	for _, rec := range a.receiveSessions {
		if rec.attachable() && rec.shareInstance == instance && rec.connectivity == connectivity {
			return rec
		}
	}
	return nil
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
		if tr.hasRetainedCheckpoint && !tr.needsInspection && !tr.receiveOpID.IsZero() && !tr.discarding {
			a.retireStoppedTransferCheckpointLocked(tr)
		}
	}
	a.retireStoppedRetainedOpsLocked()
}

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
		if ret.state == recovery.OperationIncomplete || ret.state == recovery.OperationResumable {
			_ = a.discardRetainedLocked(ret)
		}
	}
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
		case err != nil:
			if tr.err == nil {
				tr.err = engineFailure("discard_failed", err)
			}
		case report.Status == recovery.Discarded:
			tr.hasRetainedCheckpoint = false
			a.removeRetainedByOpIDLocked(opID)
			a.deps.log("host.receive_stopped_checkpoint_retired", map[string]any{
				"operation_id":         tr.id,
				"receive_operation_id": encodeIdentity(opID[:]),
			})
		default:
			if tr.err == nil {
				tr.err = discardReportFailure(report)
			}
		}
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
	})
}

func isShareStoppedError(err error) bool {
	if err == nil {
		return false
	}
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureShareStopped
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
	selectionCopy := *ret.selection
	name := ret.destinationName
	if name == "" {
		name = "Shared files"
	}
	saved := ret.savedBytes()
	knownTotal := ret.knownTotalBytes()
	tr := &receiveTransferRecord{
		id:                    ret.viewID(),
		sessionID:             sessionID,
		shareInstance:         ret.shareInstance,
		capability:            sessionRec.capability,
		connectivity:          connectivity,
		selection:             &selectionCopy,
		selectionRules:        selectionCopy,
		displayName:           name,
		displayKind:           ret.displayKind(),
		destinationRoot:       ret.root,
		destination:           ret.destinationPath(),
		createdAt:             time.Now(),
		receiveOpID:           ret.opID,
		hasRetainedCheckpoint: true,
		publishedFiles:        ret.publishedFiles,
		publishedBytes:        ret.publishedBytes,
		completedBytes:        saved,
		restartReusableBytes:  saved,
		discoveredBytes:       knownTotal,
		discoveryComplete:     ret.entryKind == recovery.OperationKindFile && knownTotal > 0,
		state:                 ReceiveTransferPreparing,
	}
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
		case err != nil:
			ret.err = engineFailure("discard_failed", err)
		case report.Status == recovery.Discarded:
			a.removeRetainedByOpIDLocked(opID)
		default:
			ret.err = discardReportFailure(report)
			switch report.Status {
			case recovery.DiscardCleanupPending:
				ret.state = recovery.OperationCleanupPending
				ret.attention = report.Attention
			case recovery.DiscardNeedsAttention:
				ret.state = recovery.OperationNeedsAttention
				ret.attention = report.Attention
			}
		}
		a.scheduleRetainedRefreshLocked()
		a.snapshotLocked()
	})
	return nil
}

func (a *Application) projectRetainedViewLocked(ret *retainedReceiveRecord) ReceiveView {
	saved := ret.savedBytes()
	knownTotal := ret.knownTotalBytes()
	view := ReceiveView{
		OperationID:          ret.viewID(),
		ReceiveOperationID:   encodeIdentity(ret.opID[:]),
		Retained:             true,
		Name:                 ret.destinationName,
		Kind:                 ret.displayKind(),
		Destination:          ret.destinationPath(),
		DestinationRoot:      ret.root,
		PublishedFiles:       ret.publishedFiles,
		PublishedBytes:       ret.publishedBytes,
		CompletedBytes:       saved,
		RestartReusableBytes: saved,
		DiscoveredBytes:      knownTotal,
		DiscoveryComplete:    ret.entryKind == recovery.OperationKindFile && knownTotal > 0,
		Error:                cloneFailure(ret.err),
	}
	if !ret.shareInstance.IsZero() {
		view.ShareInstance = encodeIdentity(ret.shareInstance[:])
	}
	if ret.selection != nil {
		if target, ok := ret.selection.SinglePathTarget(); ok {
			view.TargetPath = target
		}
	}
	if len(ret.blockedItems) > 0 {
		limit := min(len(ret.blockedItems), maxReceiveItemFailureViews)
		items := make([]ReceiveItemFailureView, 0, limit)
		for _, blocked := range ret.blockedItems[:limit] {
			items = append(items, ReceiveItemFailureView{
				Path: blocked.ArtifactPath,
				Kind: blocked.Reason.String(),
			})
		}
		view.ItemFailures = items
		if len(ret.blockedItems) > limit {
			view.OmittedItemFailures = uint64(len(ret.blockedItems) - limit)
		}
	}

	shareStopped := a.isShareInstanceStoppedLocked(ret.shareInstance)
	view.Continuation = ReceiveContinuationReady
	switch {
	case ret.running:
		view.State = ReceiveTransferDownloading
		view.ExternalRunning = true
	case ret.state == recovery.OperationCleanupPending, ret.state == recovery.OperationNeedsAttention:
		view.State = ReceiveTransferFailed
		view.Attention = string(ret.attention)
		if ret.state == recovery.OperationCleanupPending {
			view.Attention = "cleanup_pending"
		}
		if shareStopped {
			view.Continuation = ReceiveContinuationShareStopped
		}
		view.CanDiscard = !ret.discarding
	default:
		view.State = ReceiveTransferPaused
		view.CanDiscard = !ret.discarding
		if shareStopped {
			view.Continuation = ReceiveContinuationShareStopped
			break
		}
		if ret.selection != nil && ret.selection.HasSelection() && !ret.shareInstance.IsZero() {
			if matching := a.findAttachableSessionByInstanceLocked(ret.shareInstance); matching != nil {
				view.SessionID = matching.id
				view.CanResume = !ret.discarding
			} else {
				view.Continuation = ReceiveContinuationReopenNeeded
			}
		}
	}
	// Stopped shares cannot be resumed, so no retained bytes remain
	// restart-reusable even if CompletedBytes > 0.
	if view.Continuation.cannotContinueOnLink() {
		view.RestartReusableBytes = 0
	}
	return view
}

func discardReportFailure(report recovery.DiscardReport) *Failure {
	switch report.Status {
	case recovery.DiscardCleanupPending:
		return &Failure{
			Code:       "discard_cleanup_pending",
			EngineCode: string(engine.FailureOutputNeedsAttention),
			Message:    "partial data cleanup did not finish",
		}
	default:
		return &Failure{
			Code:       "discard_needs_attention",
			EngineCode: string(engine.FailureOutputNeedsAttention),
			Message:    "retained data needs attention before it can be discarded",
		}
	}
}

func isMissingRetainedRootError(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureDestinationBinding &&
		described.DestinationBinding == engine.DestinationBindingNotFound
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
	if sessionRec == nil {
		return false, nil
	}
	for _, ret := range a.retainedOps {
		if ret.shareInstance == shareInstance && sameDestinationRoot(ret.root, absDest) &&
			ret.selection != nil && ret.selection.Equal(rules) &&
			!ret.running && !ret.discarding {
			if ret.state == recovery.OperationIncomplete || ret.state == recovery.OperationResumable {
				a.deps.log("host.receive_download_deduplicated", map[string]any{
					"reason": "promoted_retained", "existing_operation_id": ret.viewID(), "requested_operation_id": requestOpID,
				})
				return true, a.promoteRetainedTransferLocked(ret, connectivity, true)
			}
		}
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

func canonicalReceiveSelection(only []string, selection *transfer.SelectionRules) transfer.SelectionRules {
	if selection != nil {
		return *selection
	}
	if len(only) > 0 {
		rules, _ := transfer.NewPathSelectionRules(only)
		return rules
	}
	rules, _ := transfer.NewSelectionRules(true, nil)
	return rules
}

func sameDestinationRoot(left, right string) bool {
	l, r := filepath.Clean(left), filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(l, r)
	}
	return l == r
}
