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

func (a *Application) promoteRetainedTransferLocked(
	ret *retainedReceiveRecord,
	overrideConn engine.ConnectivityPolicy,
	hasOverride bool,
) error {
	if ret.running || ret.discarding {
		return errors.New("receive transfer is busy")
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

	switch {
	case ret.running:
		view.State = ReceiveTransferDownloading
		view.ExternalRunning = true
	case ret.state == recovery.OperationShareStopped:
		view.State = ReceiveTransferFailed
		view.ShareStopped = true
		view.CanDiscard = !ret.discarding
	case ret.state == recovery.OperationCleanupPending:
		view.State = ReceiveTransferFailed
		view.Attention = "cleanup_pending"
		view.CanDiscard = !ret.discarding
	case ret.state == recovery.OperationNeedsAttention:
		view.State = ReceiveTransferFailed
		view.Attention = string(ret.attention)
		view.CanDiscard = !ret.discarding
	default:
		view.State = ReceiveTransferPaused
		view.CanDiscard = !ret.discarding
		if ret.selection != nil && ret.selection.HasSelection() && !ret.shareInstance.IsZero() {
			if matching := a.findAttachableSessionByInstanceLocked(ret.shareInstance); matching != nil {
				view.SessionID = matching.id
				view.CanResume = !ret.discarding
			} else {
				view.NeedsLink = true
			}
		}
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
