package desktop

import (
	"crypto/sha256"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/host/desktop/internal/filereview"
)

const retainedViewIDPrefix = "retained:"

// A copied download directory can contain the same native operation ID.
// Keep the directory out of logs and control IDs, including very long paths.
func retainedViewID(root string, id receivecontract.OperationID) string {
	root = filepath.Clean(root)
	if runtime.GOOS == "windows" {
		// EqualFold compares SimpleFold orbits. Use the same equivalence for
		// row identity without rewriting the path used for filesystem access.
		root = strings.Map(func(r rune) rune {
			for next := unicode.SimpleFold(r); next > r; next = unicode.SimpleFold(r) {
				r = next
			}
			return r
		}, root)
	}
	digest := sha256.Sum256(append([]byte(root), id[:]...))
	return retainedViewIDPrefix + encodeIdentity(digest[:])
}

type retainedReceiveRecord struct {
	id              string
	recoveryVersion uint64
	root            string
	opID            receivecontract.OperationID
	state           recovery.OperationState
	attention       recovery.AttentionReason
	running         bool
	conflicts       filereview.Inventory
	shareInstance   catalog.ShareInstance
	originalScope   receivecontract.RecoveryScope
	destinationName string
	physicalName    string
	entryKind       recovery.OperationKind
	selection       *transfer.SelectionRules
	delivery        *recovery.FinalizedDelivery
	receiveProgress
	knownTotalBytes uint64
	cleanupErr      *Failure
	discardPrompt   *DiscardPrompt
}

func (a *Application) receiveRefreshRetainedLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if err := a.updateDiscoveryRootLocked(request.Receive); err != nil {
		return err
	}
	a.scheduleRetainedRefreshLocked()
	return nil
}

func (a *Application) updateDiscoveryRootLocked(input *ReceiveInput) error {
	if input == nil {
		return nil
	}
	clean, ok, err := resolveDestinationRoot(input.Destination)
	if err != nil || !ok {
		return err
	}
	if !sameDestinationRoot(clean, a.discoveryRoot) {
		a.discoveryRoot = clean
		a.pendingRetainedStops = nil
		a.retainedScanError = nil
		a.deps.log("host.receive_discovery_root_changed", map[string]any{
			"scan_seq":       a.retainedScanSeq + 1,
			"retained_count": len(a.retainedOps),
		})
	}
	return nil
}

// A full refresh may follow a CLI retry. Until the inventory is readable,
// a previously empty checkpoint is no longer enough for one-click discard.
func (a *Application) scheduleRetainedRefreshLocked() {
	a.reconcileRetainedOperationsLocked(a.discoveryRoot)
}

// The selected directory owns history discovery. When it also covers the
// changed tasks, one inventory serves both purposes without reading journals twice.
func (a *Application) reconcileRetainedOperationsLocked(root string, ids ...receivecontract.OperationID) {
	if a.closing || root == "" {
		return
	}
	a.invalidateEmptyCheckpointsLocked(root, ids)
	if a.deps.listRetainedReceives != nil && a.discoveryRoot != "" && sameDestinationRoot(a.discoveryRoot, root) {
		a.scanRetainedDirectoryLocked(a.discoveryRoot)
		return
	}
	if len(ids) == 0 || a.deps.lookupRetainedReceive == nil {
		return
	}
	for _, target := range a.recoveryTargetsLocked(root, ids) {
		a.lookupReceiveRecoveryLocked(target)
	}
}

// A read belongs to one idle interval of a specific task. The directory
// selection can change independently while disk I/O is in flight.
type receiveRecoveryTarget struct {
	owner    *receiveTransferRecord
	restored *retainedReceiveRecord
	root     string
	opID     receivecontract.OperationID
	version  uint64
}

func (tr *receiveTransferRecord) canReadRecovery() bool {
	return !tr.running() && !tr.discarding() && !tr.receiveOpID.IsZero() && tr.retention.HasRetainedOutput()
}

func (tr *receiveTransferRecord) nextRecoveryTarget() receiveRecoveryTarget {
	tr.recoveryVersion++
	return receiveRecoveryTarget{owner: tr, root: tr.destinationRoot, opID: tr.receiveOpID, version: tr.recoveryVersion}
}

// A resume interrupted before opening the journal invalidated the preceding
// read but did not change directory membership. Only its own row needs a read.
func (a *Application) recheckInterruptedResumeLocked(tr *receiveTransferRecord) {
	if a.closing || !tr.canReadRecovery() {
		return
	}
	tr.invalidateEmptyCheckpoint()
	if a.deps.lookupRetainedReceive == nil {
		return
	}
	target := tr.nextRecoveryTarget()
	a.logInterruptedResumeLookup(target)
	a.lookupReceiveRecoveryLocked(target)
}

func (a *Application) recoveryTargetsLocked(root string, ids []receivecontract.OperationID) []receiveRecoveryTarget {
	var targets []receiveRecoveryTarget
	for _, tr := range a.receives {
		if !tr.canReadRecovery() || !sameDestinationRoot(tr.destinationRoot, root) ||
			(len(ids) > 0 && !slices.Contains(ids, tr.receiveOpID)) {
			continue
		}
		targets = append(targets, tr.nextRecoveryTarget())
	}
	for _, ret := range a.retainedOps {
		if a.isRetainedDiscardingLocked(ret) || !sameDestinationRoot(ret.root, root) ||
			(len(ids) > 0 && !slices.Contains(ids, ret.opID)) {
			continue
		}
		ret.recoveryVersion++
		targets = append(targets, receiveRecoveryTarget{restored: ret, root: ret.root, opID: ret.opID, version: ret.recoveryVersion})
	}
	return targets
}

func (a *Application) currentRecoveryTargetLocked(target receiveRecoveryTarget) bool {
	if ret := target.restored; ret != nil {
		return a.retainedOps[ret.id] == ret && ret.recoveryVersion == target.version && !a.isRetainedDiscardingLocked(ret)
	}
	tr := target.owner
	return a.receives[tr.id] == tr && tr.recoveryVersion == target.version && tr.receiveOpID == target.opID &&
		tr.destinationRoot == target.root && tr.canReadRecovery()
}

func (a *Application) lookupReceiveRecoveryLocked(target receiveRecoveryTarget) {
	a.work.Go(func() {
		op, err := a.deps.lookupRetainedReceive(a.lifetime, target.root, target.opID)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closing || !a.currentRecoveryTargetLocked(target) {
			return
		}
		switch {
		case err != nil:
			a.logReceiveLookupFailed(target, err)
		case op == nil:
			a.applyRecoveryLocked(target, nil)
			a.snapshotLocked()
		case op.ID != target.opID:
			a.logReceiveLookupFailed(target, recovery.ErrContract)
		default:
			a.applyRecoveryLocked(target, retainedRecordFromOperation(target.root, *op))
			a.snapshotLocked()
		}
	})
}

func (a *Application) scanRetainedDirectoryLocked(root string) {
	a.retainedScanSeq++
	seq := a.retainedScanSeq
	targets := a.recoveryTargetsLocked(root, nil)
	a.work.Go(func() {
		snap, err := a.deps.listRetainedReceives(a.lifetime, root)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.closing {
			return
		}
		// An older directory result may still be the latest read for a task
		// left behind when the user selected another destination.
		selected := seq == a.retainedScanSeq && root == a.discoveryRoot
		if !selected && (err != nil || !slices.ContainsFunc(targets, a.currentRecoveryTargetLocked)) {
			return
		}
		// Scheduling a retry says nothing about the availability of this directory.
		// Keep the last inventory on transient failures until a current scan settles.
		if err == nil {
			if selected {
				a.retainedScanError = nil
			}
			a.applyRetainedScanLocked(root, selected, targets, snap)
		} else {
			a.invalidateEmptyCheckpointsLocked(root, nil)
			// An unavailable volume says nothing about its checkpoints.
			if isMissingRetainedRootError(err) {
				a.retainedScanError = nil
			} else {
				f := engineFailure("retained_scan_failed", err)
				a.deps.log("host.receive_retained_scan_failed", map[string]any{
					"session_id":        a.sessionID,
					"scan_seq":          seq,
					"error_code":        f.Code,
					"engine_error_code": f.EngineCode,
				})
				// A recurring page notice should not expose local filesystem paths.
				a.retainedScanError = &Failure{Code: f.Code, EngineCode: f.EngineCode, Message: "Could not check for unfinished downloads."}
			}
		}
		if selected {
			a.pendingRetainedStops = nil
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

// Discovery may add rows only for the selected directory. Evidence for a
// previously discovered task remains useful even after the default changes.
func (a *Application) applyRetainedScanLocked(root string, selected bool, targets []receiveRecoveryTarget, snap recovery.Snapshot) {
	entries := make(map[receivecontract.OperationID]*recovery.Operation, len(snap.Operations))
	for i := range snap.Operations {
		op := &snap.Operations[i]
		entries[op.ID] = op
	}
	for _, target := range targets {
		op, found := entries[target.opID]
		delete(entries, target.opID)
		if !a.currentRecoveryTargetLocked(target) {
			continue
		}
		var rec *retainedReceiveRecord
		if found {
			rec = retainedRecordFromOperation(target.root, *op)
		}
		a.applyRecoveryLocked(target, rec)
	}
	if !selected {
		return
	}
	// A transfer can acquire its operation while the directory read is in flight.
	for _, tr := range a.receives {
		if sameDestinationRoot(tr.destinationRoot, root) {
			delete(entries, tr.receiveOpID)
		}
	}
	if a.retainedOps == nil {
		a.retainedOps = make(map[string]*retainedReceiveRecord)
	}
	for _, op := range entries {
		rec := retainedRecordFromOperation(root, *op)
		if a.retainedOps[rec.id] == nil && !a.isRetainedDiscardingLocked(rec) {
			a.registerRetainedLocked(rec)
		}
	}
}

func (a *Application) applyRecoveryLocked(target receiveRecoveryTarget, rec *retainedReceiveRecord) {
	if target.owner != nil {
		a.applyOwnedRecoveryLocked(target.owner, rec)
		return
	}
	prev := target.restored
	if rec == nil {
		delete(a.retainedOps, prev.id)
		return
	}
	rec.cleanupErr = cloneFailure(prev.cleanupErr)
	if !rec.running && rec.delivery == nil {
		rec.discardPrompt = prev.discardPrompt
	}
	a.registerRetainedLocked(rec)
}

func (a *Application) registerRetainedLocked(rec *retainedReceiveRecord) {
	a.retainedOps[rec.id] = rec
	var stops []engine.ReceiveStopEvidence
	if sameDestinationRoot(rec.root, a.discoveryRoot) {
		stops = a.pendingRetainedStops
	}
	a.retireStoppedRetainedLocked(rec, stops...)
}

func (a *Application) isRetainedDiscardingLocked(ret *retainedReceiveRecord) bool {
	_, active := a.retainedDiscards[ret.id]
	return active
}

// Promotion transfers ownership of the row. No shadow inventory can
// resurrect a completed or discarded transfer on a later dismissal.
func (a *Application) claimRetainedLocked(ret *retainedReceiveRecord) *receiveTransferRecord {
	delete(a.retainedOps, ret.id)
	return newReceiveTransferFromRetained(ret)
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

// Only new evidence for this task or termination of its own share can
// trigger cleanup. Discovering another directory must not touch this volume.
func (a *Application) retireStoppedRetainedLocked(ret *retainedReceiveRecord, stops ...engine.ReceiveStopEvidence) {
	if a.deps.discardReceive == nil || a.isRetainedDiscardingLocked(ret) {
		return
	}
	assessment := ret.assessStops(a.senderStops[ret.shareInstance], stops)
	if !assessment.Covered() {
		if assessment.Source != engine.ReceiveShareStopUnconfirmed {
			a.logCheckpointDecision(ret.checkpointRef(), assessment, "retain", assessment.Reason())
		}
		return
	}
	if ret.running || ret.cleanupErr != nil || ret.delivery != nil || (ret.state != recovery.OperationIncomplete && ret.state != recovery.OperationResumable) {
		a.logProtectedCheckpoint(ret, assessment)
		return
	}
	if tr := a.materializeStoppedRetainedLocked(ret); tr != nil {
		a.retireStoppedTransferCheckpointLocked(tr, assessment)
		return
	}
	a.logCheckpointDecision(ret.checkpointRef(), assessment, "retire", assessment.Reason())
	_ = a.discardRetainedLocked(ret, receivecontract.DiscardAllowProgressLoss, "")
}

func (a *Application) materializeStoppedRetainedLocked(ret *retainedReceiveRecord) *receiveTransferRecord {
	viewID := ret.id
	if len(a.receives) >= maximumOperations {
		return nil
	}
	if _, exists := a.receives[viewID]; exists {
		return nil
	}
	tr := a.claimRetainedLocked(ret)
	tr.retainedOrigin = true
	tr.state = stoppedPausedTransferState(ret.publishedFiles, ret.cleanupErr != nil)
	tr.continuation = ReceiveContinuationShareStopped
	tr.restartReusableBytes = 0
	a.receives[tr.id] = tr
	return tr
}

// retireStoppedTransferCheckpointLocked deletes a paused/failed transfer's
// dead .windshare-tmp/<op>/ scratch container once its share has ended while
// keeping the in-memory transfer row visible and one-click dismissible.
func (a *Application) retireStoppedTransferCheckpointLocked(tr *receiveTransferRecord, assessment engine.ReceiveStopAssessment) {
	if a.deps.discardReceive == nil || tr.running() || tr.discarding() ||
		!tr.retention.HasRetainedOutput() || tr.receiveOpID.IsZero() {
		return
	}
	ref := tr.checkpointRef()
	if tr.needsInspection || tr.attention != "" || tr.hasOutputCleanupError() {
		a.logCheckpointDecision(ref, assessment, "retain", "inspection_required")
		return
	}
	a.logCheckpointDecision(ref, assessment, "retire", assessment.Reason())
	tr.discardKind = receiveDiscardAutoRetire
	tr.discardPrompt = nil
	root := tr.destinationRoot
	opID := tr.receiveOpID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID, receivecontract.DiscardAllowProgressLoss)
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
			tr.clearRetainedProgress()
			tr.attention = ""
			if tr.hasOutputCleanupError() {
				tr.clearCleanupError()
			}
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
	restartCheckpoint string,
) error {
	if ret.running || a.isRetainedDiscardingLocked(ret) {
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
	tr := a.claimRetainedLocked(ret)
	tr.sessionID = sessionID
	tr.singleFileShare = sessionRec.singleFile != nil
	tr.capability = sessionRec.capability.Clone()
	tr.connectivity = connectivity
	if tr.displayName == "" {
		tr.displayName = "Shared files"
	}
	tr.createdAt = time.Now()
	tr.state = ReceiveTransferPreparing
	a.receives[tr.id] = tr
	a.launchReceiveTransferLocked(tr, tr.resumeRequest(restartCheckpoint), attachCandidate)
	return nil
}

func (a *Application) discardRetainedLocked(ret *retainedReceiveRecord, policy receivecontract.DiscardPolicy, requestID string) error {
	if ret.opID.IsZero() {
		return errors.New("receive transfer has no retained partial data to discard")
	}
	if a.isRetainedDiscardingLocked(ret) {
		a.logReceiveCommandIdempotent("receive_discard", ret.id, "already_discarding", "")
		return nil
	}
	if ret.running {
		return errors.New("receive transfer is busy")
	}
	if a.deps.discardReceive == nil {
		return errors.New("receive discard is unavailable in this host")
	}
	ret.recoveryVersion++
	a.retainedDiscards[ret.id] = struct{}{}
	ret.discardPrompt = nil
	root := ret.root
	opID := ret.opID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID, policy)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.settleRetainedDiscardLocked(ret, requestID, report, err)
	})
	return nil
}

func (a *Application) settleRetainedDiscardLocked(
	original *retainedReceiveRecord,
	requestID string,
	report recovery.DiscardReport,
	discardErr error,
) {
	root, opID := original.root, original.opID
	delete(a.retainedDiscards, original.id)
	if a.closing {
		return
	}
	sameRoot := sameDestinationRoot(a.discoveryRoot, root)
	live := a.retainedOps[original.id]
	outcome := classifyReceiveDiscard(report, discardErr)
	a.logCheckpointDiscard(original.checkpointRef(), report, outcome, discardErr, !sameRoot)
	switch outcome {
	case receiveDiscardConfirmationRequired:
		if live != nil && !live.running && live.delivery == nil {
			live.checkpoint = checkpointPresent
			live.discardPrompt = a.discardPrompt(requestID, "receive_discard", live.id, opID)
		}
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
				live.conflicts = filereview.New(live.root, live.opID, report.BlockedItems)
			}
		}
	case receiveDiscardFailed:
		if live != nil {
			live.cleanupErr = engineFailure(receiveDiscardFailedCode, discardErr)
		}
	case receiveDiscardRetired:
		if discardErr != nil {
			a.logDiscardSettledWithError(original.id, opID, report.Status, discardErr)
		}
		delete(a.retainedOps, original.id)
		// A concurrent inventory can already be empty. Keep the original
		// receipt as dismissible, session-local history only after retirement.
		if original.delivery != nil && original.delivery.SourceOmittedEntries == 0 &&
			len(a.receives) < maximumOperations && a.receives[original.id] == nil {
			tr := newReceiveTransferFromRetained(original)
			tr.markDelivered(nil)
			a.receives[tr.id] = tr
		}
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
		if ret := a.retainedOps[request.OperationID]; ret != nil {
			policy, err := request.discardPolicy(ret.opID)
			if err != nil {
				return err
			}
			return a.discardRetainedLocked(ret, policy, request.ID)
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
	policy, err := request.discardPolicy(tr.receiveOpID)
	if err != nil {
		return err
	}
	tr.discardKind = receiveDiscardManual
	tr.discardPrompt = nil
	root := tr.destinationRoot
	opID := tr.receiveOpID
	a.work.Go(func() {
		report, err := a.deps.discardReceive(a.lifetime, root, opID, policy)
		a.mu.Lock()
		defer a.mu.Unlock()
		tr.discardKind = receiveDiscardNone
		if a.closing || a.receives[tr.id] != tr {
			return
		}
		outcome := classifyReceiveDiscard(report, err)
		if outcome != receiveDiscardConfirmationRequired {
			tr.clearErrors()
		}
		switch outcome {
		case receiveDiscardConfirmationRequired:
			tr.checkpoint = checkpointPresent
			tr.discardPrompt = a.discardPrompt(request.ID, request.Command, tr.id, opID)
		case receiveDiscardIncomplete:
			a.applyReceiveDiscardIncompleteLocked(tr, report)
		case receiveDiscardFailed:
			tr.setCleanupError(engineFailure(receiveDiscardFailedCode, err), engine.ReceiveCleanupOutput)
		case receiveDiscardRetired:
			a.logDiscardSettledWithError(tr.id, opID, report.Status, err)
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
		a.markReceiveAttentionLocked(tr, attention, filereview.New(tr.destinationRoot, tr.receiveOpID, report.BlockedItems))
	}
	tr.setCleanupError(discardReportFailure(report), engine.ReceiveCleanupOutput)
}

func (a *Application) markReceiveAttentionLocked(
	tr *receiveTransferRecord,
	attention string,
	conflicts filereview.Inventory,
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
	tr.reconcileConflicts(conflicts)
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

func isMissingRetainedRootError(err error) bool {
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureDestinationBinding &&
		described.DestinationBinding == engine.DestinationBindingNotFound
}
