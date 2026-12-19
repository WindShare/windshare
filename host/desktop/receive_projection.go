package desktop

import (
	"cmp"
	"path/filepath"
	"slices"

	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/host/desktop/internal/filereview"
)

const (
	maxReceiveItemFailureViews       = filereview.SummaryLimit
	receiveAttentionCleanupPending   = "cleanup_pending"
	receiveAttentionNeedsAttention   = "needs_attention"
	receiveCleanupFailedCode         = "receive_cleanup_failed"
	receiveTeardownFailedCode        = "receive_teardown_failed"
	receiveDiscardFailedCode         = "discard_failed"
	receiveDiscardCleanupPendingCode = "discard_cleanup_pending"
	receiveDiscardNeedsAttentionCode = "discard_needs_attention"
	receiveCleanupScopeOutput        = "output"
	receiveCleanupScopeRuntime       = "runtime"
)

func (a *Application) projectReceivesLocked() []ReceiveView {
	// Refresh running tasks first so receiveOpID ownership reclamation removes
	// any superseded record before views are projected.
	for _, tr := range a.receives {
		if tr.task != nil {
			a.applyReceiveTaskSnapshotLocked(tr, tr.task, tr.task.Snapshot())
		}
	}
	views := make([]ReceiveView, 0, len(a.receives)+len(a.retainedOps))
	for _, tr := range a.receives {
		views = append(views, projectReceiveView(tr))
	}
	for _, ret := range a.retainedOps {
		views = append(views, a.projectRetainedViewLocked(ret))
	}
	slices.SortFunc(views, func(left, right ReceiveView) int {
		if c := cmp.Compare(receiveViewOrderTier(left), receiveViewOrderTier(right)); c != 0 {
			return c
		}
		if c := cmp.Compare(right.CreatedAt, left.CreatedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(right.displayBytes(), left.displayBytes()); c != 0 {
			return c
		}
		return cmp.Compare(left.OperationID, right.OperationID)
	})
	return views
}

func (v *ReceiveView) displayBytes() uint64 {
	return sumReceiveBytes(v.CompletedBytes, v.PendingResumeBytes)
}

// Order active transfers first, actionable/retained items second, and completed
// history last so cross-restart records (CreatedAt == 0) never sink below history.
func receiveViewOrderTier(view ReceiveView) int {
	if view.State.active() && !view.ExternalRunning {
		return 0
	}
	if view.State == ReceiveTransferCompleted && view.Attention == "" {
		return 2
	}
	return 1
}

func (a *Application) resolveTransferContinuationLocked(tr *receiveTransferRecord, shareStopped, sourceChanged bool) ReceiveContinuation {
	if shareStopped || a.isShareInstanceStoppedLocked(tr.shareInstance) {
		return ReceiveContinuationShareStopped
	}
	if sourceChanged || a.isSingleFileSourceChangedInstanceLocked(tr.shareInstance) {
		return ReceiveContinuationSourceChanged
	}
	return ReceiveContinuationReady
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

func projectReceiveView(tr *receiveTransferRecord) ReceiveView {
	continuation := tr.continuation.normalized()
	attention := tr.attention
	reusableBytes := tr.restartReusableBytes
	if continuation.cannotContinueOnLink() || attention != "" || tr.needsInspection {
		reusableBytes = 0
	}
	primaryErr := cloneFailure(tr.err)
	if attention != "" && isLinkExhaustionPrimaryFailure(continuation, primaryErr) {
		primaryErr = nil
	}
	var createdAt int64
	if !tr.createdAt.IsZero() {
		createdAt = tr.createdAt.UnixMilli()
	}
	view := ReceiveView{
		OperationID:          tr.id,
		Attempt:              tr.attempt,
		StartedAttempt:       tr.startedAttempt,
		DiscardPrompt:        tr.discardPrompt,
		SessionID:            tr.sessionID,
		Retained:             tr.retainedOrigin,
		Continuation:         continuation,
		Attention:            attention,
		Name:                 tr.displayName,
		Kind:                 tr.displayKind,
		Destination:          tr.destination,
		DestinationRoot:      tr.destinationRoot,
		DestinationAdjusted:  tr.destinationAdjusted,
		CreatedAt:            createdAt,
		State:                tr.state,
		DiscoveredFiles:      tr.discoveredFiles,
		DiscoveredBytes:      tr.discoveredBytes,
		PublishedFiles:       tr.publishedFiles,
		PublishedBytes:       tr.publishedBytes,
		CompletedBytes:       tr.completedBytes,
		PendingResumeBytes:   tr.pendingResumeBytes,
		RestartReusableBytes: reusableBytes,
		UnverifiedBytes:      tr.unverifiedBytes,
		CheckpointProgress:   tr.checkpoint,
		BytesPerSecond:       tr.bytesPerSecond,
		DiscoveryComplete:    tr.discoveryComplete,
		CountersExact:        tr.countersExact,
		SourceOmittedEntries: tr.sourceOmittedEntries,
		HasSourceDrift:       tr.hasSourceDrift,
		Error:                primaryErr,
		CleanupError:         cloneFailure(tr.cleanupErr),
		CleanupScope:         projectCleanupScope(tr.cleanupErr, tr.cleanupScope),
		NameAdjustmentsCount: tr.nameAdjustmentsCount,
	}
	if !tr.running() {
		view.projectFailures(tr.conflicts, tr.itemFailures)
	}
	if !tr.receiveOpID.IsZero() {
		view.ReceiveOperationID = encodeIdentity(tr.receiveOpID[:])
	}
	if !tr.shareInstance.IsZero() {
		view.ShareInstance = encodeIdentity(tr.shareInstance[:])
	}
	if target, ok := tr.selectionRules.SinglePathTarget(); ok {
		view.TargetPath = target
	}
	if tr.contentPath != "" {
		view.ContentPath = string(tr.contentPath)
	}
	switch tr.state {
	case ReceiveTransferPreparing, ReceiveTransferDownloading, ReceiveTransferReconnecting:
		view.CanPause = !tr.discarding()
	case ReceiveTransferPausing:
	case ReceiveTransferCompleted:
		view.CanDismiss = !tr.retention.HasRetainedOutput()
		view.CanDiscard = tr.retention.HasRetainedOutput() && !tr.discarding()
	default:
		// Paused (including non-retryable OutcomePaused), partial, failed, and
		// cancelled transfers share the same retryability and retention rules.
		// Persistent disk/cleanup attention disables both Resume and Redownload;
		// pure in-memory inspection disables Resume until disk health is verified
		// while keeping discard-first Redownload available when this row owns its checkpoint.
		hasAttention := attention != ""
		unownedInspection := tr.needsInspection && !tr.retention.HasRetainedOutput()
		view.CanResume = tr.canRetry && !continuation.cannotContinueOnLink() && !tr.needsInspection && !hasAttention && !tr.discarding()
		view.CanRedownload = continuation == ReceiveContinuationReady && !hasAttention && !unownedInspection && !tr.discarding()
		view.CanDiscard = tr.retention.HasRetainedOutput() && !tr.receiveOpID.IsZero() && !tr.discarding()
		view.CanDismiss = !tr.discarding() && !tr.retention.HasRetainedOutput()
	}
	return view
}

// Attempt counters can start at zero even when the selected operation holds
// data. Checkpoint evidence describes what retiring the operation could lose.
type receiveProgress struct {
	publishedFiles       uint64
	publishedBytes       uint64
	completedBytes       uint64
	pendingResumeBytes   uint64
	restartReusableBytes uint64
	unverifiedBytes      uint64
	checkpoint           CheckpointProgress
}

func progressFromInventory(meta *recovery.RetainedMetadata) receiveProgress {
	if meta == nil {
		return receiveProgress{checkpoint: checkpointUnknown}
	}
	// At rest StagedBytes describes the last durable checkpoint. The same
	// ranges are pending for the next attempt until it admits them. Only
	// receipts are already complete, even if the source is unavailable.
	progress := receiveProgress{
		publishedFiles:       meta.PublishedFiles,
		publishedBytes:       meta.PublishedBytes,
		completedBytes:       meta.PublishedBytes,
		pendingResumeBytes:   meta.StagedBytes,
		restartReusableBytes: meta.StagedBytes,
		unverifiedBytes:      meta.UnverifiedBytes,
		checkpoint:           checkpointEmpty,
	}
	// A delivery receipt can skip a zero-byte file. A guarded checkpoint can
	// become usable again, but must not inflate the displayed byte count.
	if progress.hasProgressAtRisk() {
		progress.checkpoint = checkpointPresent
	}
	return progress
}

// Retirement invalidates admitted and pending ranges alike, while receipts
// for files not yet visited on this attempt still represent delivered work.
func (p *receiveProgress) keepDeliveries() {
	*p = receiveProgress{
		publishedFiles: p.publishedFiles,
		publishedBytes: p.publishedBytes,
		completedBytes: p.publishedBytes,
		checkpoint:     checkpointUnknown,
	}
}

func (p *receiveProgress) invalidateEmptyCheckpoint() {
	if p.checkpoint == checkpointEmpty {
		p.checkpoint = checkpointUnknown
	}
}

func (p receiveProgress) hasProgressAtRisk() bool {
	return p.publishedFiles > 0 || p.publishedBytes > 0 || p.restartReusableBytes > 0 ||
		p.pendingResumeBytes > 0 || p.unverifiedBytes > 0
}

func sumReceiveBytes(left, right uint64) uint64 {
	if right > ^uint64(0)-left {
		return ^uint64(0)
	}
	return left + right
}

func (tr *receiveTransferRecord) applyAttemptProgress(p transfer.ReceiveProgressSnapshot) {
	// A pending receipt is already delivered. Pending staged bytes are only a
	// display hint and cannot certify reusable ranges or an empty checkpoint.
	pending := p.Resume.Pending
	tr.publishedFiles = sumReceiveBytes(p.PublishedFiles, pending.PublishedFiles)
	tr.publishedBytes = sumReceiveBytes(p.PublishedBytes, pending.PublishedBytes)
	tr.completedBytes = p.CompletedBytes()
	tr.pendingResumeBytes = p.PendingResumeBytes()
	displayed := sumReceiveBytes(tr.completedBytes, tr.pendingResumeBytes)
	tr.restartReusableBytes = p.RestartReusableBytes
	// A single file already has a stable denominator. A folder can still have
	// more saved bytes than the portion of the catalog seen on this attempt.
	tr.discoveredFiles = p.DiscoveredFiles
	keepFileTotal := tr.displayKind == "file" && tr.discoveryComplete && p.Discovery != transfer.DiscoveryComplete &&
		pending != (transfer.SavedProgress{}) && displayed <= tr.discoveredBytes
	if !keepFileTotal {
		tr.discoveredBytes = p.DiscoveredBytes
		tr.discoveryComplete = p.Discovery == transfer.DiscoveryComplete &&
			displayed <= p.DiscoveredBytes && tr.publishedFiles <= p.DiscoveredFiles
	}
	tr.countersExact = p.CountersExact
	tr.sourceOmittedEntries = p.SourceOmittedEntries
}

func (tr *receiveTransferRecord) applyInventoryProgress(ret *retainedReceiveRecord) {
	if !tr.retention.HasRetainedOutput() || ret.checkpoint == checkpointUnknown {
		return
	}
	tr.receiveProgress = ret.receiveProgress
	tr.reconcileConflicts(ret.conflicts)
	// A directory inventory only accounts for files in the journal. It does
	// not describe all the children that remain to be discovered.
	if ret.entryKind == recovery.OperationKindFile && ret.knownTotalBytes > 0 {
		tr.discoveredBytes = ret.knownTotalBytes
		tr.discoveryComplete = true
	}
}

func (tr *receiveTransferRecord) markDelivered(runtimeCleanupErr *Failure) {
	tr.state = ReceiveTransferCompleted
	tr.continuation = ReceiveContinuationReady
	tr.err = nil
	tr.setCleanupError(runtimeCleanupErr, engine.ReceiveCleanupRuntime)
	tr.canRetry = false
	tr.retryableAfterInspection = false
	tr.needsInspection = false
	tr.attention = ""
	tr.clearRetainedProgress()
}

func (tr *receiveTransferRecord) hasFinalizedDelivery() bool {
	return tr.state == ReceiveTransferCompleted ||
		tr.state == ReceiveTransferPartial && tr.retention == engine.ReceiveRetentionCleanupReview
}

// Cleanup can outlive the download. It owns no reusable progress and
// must never reserve the selection again, even if a retry changes the error.
func (tr *receiveTransferRecord) markDeliveryReview(attention string, runtimeErr *Failure) {
	tr.markDelivered(runtimeErr)
	if tr.sourceOmittedEntries != 0 {
		tr.state = ReceiveTransferPartial
	}
	tr.attention = attention
	if !tr.receiveOpID.IsZero() {
		tr.retention = engine.ReceiveRetentionCleanupReview
	}
}

// A different receiver can finish an idle operation. Its sealed totals replace
// the previous attempt's checkpoint and failures, but the row and session stay bound.
func (tr *receiveTransferRecord) applyInventoryDelivery(ret *retainedReceiveRecord) {
	if path := ret.destinationPath(); path != "" {
		tr.destination = path
	}
	tr.receiveProgress = ret.receiveProgress
	tr.discoveredFiles = ret.publishedFiles
	tr.discoveredBytes = ret.publishedBytes
	tr.discoveryComplete = true
	tr.countersExact = ret.delivery.CountersExact
	tr.sourceOmittedEntries = ret.delivery.SourceOmittedEntries
	tr.discardPrompt = nil
	tr.hasSourceDrift = false
	tr.itemFailures = receiveItemFailures{}
	tr.markDeliveryReview(retainedAttentionCode(ret.state, ret.attention), nil)
	tr.setCleanupError(ret.cleanupErr, engine.ReceiveCleanupOutput)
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

func retainedRecordFromOperation(root string, op recovery.Operation) *retainedReceiveRecord {
	rec := &retainedReceiveRecord{
		id:              retainedViewID(root, op.ID),
		root:            root,
		opID:            op.ID,
		state:           op.State,
		attention:       op.Attention,
		running:         op.Running,
		conflicts:       filereview.New(root, op.ID, op.BlockedItems),
		receiveProgress: progressFromInventory(op.Retained),
	}
	if op.Running || op.State == recovery.OperationNeedsAttention || op.State == recovery.OperationCleanupPending {
		rec.checkpoint = checkpointUnknown
	}
	if meta := op.Retained.Clone(); meta != nil {
		rec.shareInstance = meta.ShareInstance
		rec.originalScope = meta.RecoveryScope
		rec.destinationName = meta.DestinationName
		rec.physicalName = meta.PhysicalName
		rec.entryKind = meta.EntryKind
		rec.selection = meta.Selection
		rec.delivery = meta.Delivery
		rec.knownTotalBytes = sumReceiveBytes(meta.PublishedBytes, meta.PartialTotalBytes)
	}
	return rec
}

func newReceiveTransferFromRetained(ret *retainedReceiveRecord) *receiveTransferRecord {
	var selectionCopy *transfer.SelectionRules
	var selectionRules transfer.SelectionRules
	if ret.selection != nil {
		copied := *ret.selection
		selectionCopy = &copied
		selectionRules = copied
	}
	tr := &receiveTransferRecord{
		id:              ret.id,
		shareInstance:   ret.shareInstance,
		originalScope:   ret.originalScope,
		selection:       selectionCopy,
		selectionRules:  selectionRules,
		displayName:     ret.destinationName,
		displayKind:     ret.displayKind(),
		destinationRoot: ret.root,
		receiveOpID:     ret.opID,
	}
	if ret.delivery != nil {
		tr.retainedOrigin = true
		tr.applyInventoryDelivery(ret)
	} else {
		tr.conflicts = ret.conflicts
		tr.destination = ret.destinationPath()
		tr.retention = engine.ReceiveRetentionCheckpoints
		tr.receiveProgress = ret.receiveProgress
		tr.discoveredBytes = ret.knownTotalBytes
		tr.discoveryComplete = ret.entryKind == recovery.OperationKindFile && ret.knownTotalBytes > 0
	}
	return tr
}

func (a *Application) projectRetainedViewLocked(ret *retainedReceiveRecord) ReceiveView {
	if ret.delivery != nil {
		tr := newReceiveTransferFromRetained(ret)
		if a.isRetainedDiscardingLocked(ret) {
			tr.discardKind = receiveDiscardManual
		}
		return projectReceiveView(tr)
	}
	knownTotal := ret.knownTotalBytes
	view := ReceiveView{
		OperationID:          ret.id,
		DiscardPrompt:        ret.discardPrompt,
		ReceiveOperationID:   encodeIdentity(ret.opID[:]),
		Retained:             true,
		Name:                 ret.destinationName,
		Kind:                 ret.displayKind(),
		Destination:          ret.destinationPath(),
		DestinationRoot:      ret.root,
		PublishedFiles:       ret.publishedFiles,
		PublishedBytes:       ret.publishedBytes,
		CompletedBytes:       ret.completedBytes,
		PendingResumeBytes:   ret.pendingResumeBytes,
		RestartReusableBytes: ret.restartReusableBytes,
		UnverifiedBytes:      ret.unverifiedBytes,
		CheckpointProgress:   ret.checkpoint,
		DiscoveredBytes:      knownTotal,
		DiscoveryComplete:    ret.entryKind == recovery.OperationKindFile && knownTotal > 0,
		CleanupError:         cloneFailure(ret.cleanupErr),
		CleanupScope:         projectCleanupScope(ret.cleanupErr, engine.ReceiveCleanupOutput),
	}
	if !ret.shareInstance.IsZero() {
		view.ShareInstance = encodeIdentity(ret.shareInstance[:])
	}
	if ret.selection != nil {
		if target, ok := ret.selection.SinglePathTarget(); ok {
			view.TargetPath = target
		}
	}
	view.projectFailures(ret.conflicts, receiveItemFailures{})

	discarding := a.isRetainedDiscardingLocked(ret)
	shareStopped := a.isShareInstanceStoppedLocked(ret.shareInstance)
	singleFileSourceChanged := !shareStopped && a.isSingleFileSourceChangedInstanceLocked(ret.shareInstance)
	view.Continuation = ReceiveContinuationReady
	switch {
	case ret.running:
		view.State = ReceiveTransferDownloading
		view.ExternalRunning = true
	case ret.state == recovery.OperationCleanupPending, ret.state == recovery.OperationNeedsAttention:
		view.State = ReceiveTransferFailed
		view.Attention = retainedAttentionCode(ret.state, ret.attention)
		if shareStopped {
			view.Continuation = ReceiveContinuationShareStopped
		} else if singleFileSourceChanged {
			view.Continuation = ReceiveContinuationSourceChanged
		}
		view.CanDiscard = !discarding
		view.RestartReusableBytes = 0
	default:
		view.State = ReceiveTransferPaused
		view.CanDiscard = !discarding
		if shareStopped {
			view.State = stoppedPausedTransferState(ret.publishedFiles, ret.cleanupErr != nil)
			view.Continuation = ReceiveContinuationShareStopped
			break
		}
		if singleFileSourceChanged {
			view.State = stoppedPausedTransferState(ret.publishedFiles, ret.cleanupErr != nil)
			view.Continuation = ReceiveContinuationSourceChanged
			break
		}
		if ret.selection != nil && ret.selection.HasSelection() && !ret.shareInstance.IsZero() {
			if matching := a.findAttachableSessionByInstanceLocked(ret.shareInstance); matching != nil {
				view.SessionID = matching.id
				view.CanResume = !discarding
			} else {
				view.Continuation = ReceiveContinuationReopenNeeded
			}
		}
	}
	// Stopped shares cannot be resumed, so no retained bytes remain
	// restart-reusable even if historical progress remains visible.
	if view.Continuation.cannotContinueOnLink() {
		view.RestartReusableBytes = 0
	}
	return view
}

func retainedAttentionCode(state recovery.OperationState, reason recovery.AttentionReason) string {
	if state == recovery.OperationCleanupPending && reason != recovery.AttentionUnclaimed {
		return receiveAttentionCleanupPending
	}
	if reason != "" {
		return string(reason)
	}
	return receiveAttentionNeedsAttention
}

type receiveDiscardOutcome uint8

const (
	// The authority can retire a task while deliberately preserving foreign files.
	receiveDiscardRetired receiveDiscardOutcome = iota
	// receiveDiscardIncomplete means discard stopped with a structured
	// cleanup_pending or needs_attention report that requires user attention.
	receiveDiscardIncomplete
	// receiveDiscardFailed means discard could not confirm removal (for example
	// busy, access denied, or I/O error) and scratch files may remain on disk.
	receiveDiscardFailed
	receiveDiscardConfirmationRequired
)

func classifyReceiveDiscard(report recovery.DiscardReport, err error) receiveDiscardOutcome {
	// Evaluate structured reports before generic errors: native discard returns
	// DiscardCleanupPending alongside the OS removal error, and returns
	// Discarded alongside a trailing FailureClose after removal already succeeded.
	switch report.Status {
	case recovery.DiscardProgressAtRisk:
		if err != nil {
			return receiveDiscardFailed
		}
		return receiveDiscardConfirmationRequired
	case recovery.DiscardCleanupPending, recovery.DiscardNeedsAttention:
		return receiveDiscardIncomplete
	case recovery.Discarded, recovery.DiscardAlreadyAbsent:
		return receiveDiscardRetired
	case "":
		if err != nil {
			return receiveDiscardFailed
		}
		return receiveDiscardIncomplete
	default:
		return receiveDiscardIncomplete
	}
}

func receiveDiscardAttention(report recovery.DiscardReport) string {
	switch report.Status {
	case recovery.DiscardCleanupPending:
		return retainedAttentionCode(recovery.OperationCleanupPending, report.Attention)
	case recovery.DiscardNeedsAttention:
		if report.Attention != "" {
			return string(report.Attention)
		}
		return receiveAttentionNeedsAttention
	default:
		return ""
	}
}

// Each operation has one canonical output per logical file path. The idle
// inventory reconciles both publication collisions and checkpoint blocks
// before the presentation limit, leaving unrelated attempt failures intact.
type receiveItemFailures struct {
	provisional receiveFailureList
	other       receiveFailureList
}

type receiveFailureList struct {
	items   []ReceiveItemFailureView
	omitted uint64
}

func (list *receiveFailureList) add(item ReceiveItemFailureView) {
	if len(list.items) < maxReceiveItemFailureViews {
		list.items = append(list.items, item)
	} else {
		list.omitted++
	}
}

func (tr *receiveTransferRecord) reconcileConflicts(conflicts filereview.Inventory) {
	tr.conflicts = conflicts
	// An advisory append can fail. Keep a live collision only if no entry
	// anywhere in the journal accounts for that path.
	var remaining receiveFailureList
	for _, live := range tr.itemFailures.provisional.items {
		if live.Kind == string(engine.ReceiveFileFailureCollision) && !conflicts.Includes(live.Path) {
			remaining.add(live)
		}
	}
	tr.itemFailures.provisional = remaining
}

func (v *ReceiveView) projectFailures(conflicts filereview.Inventory, failures receiveItemFailures) {
	v.ItemFailures, v.ConflictPages = conflicts.Summary()
	v.OmittedItemFailures = uint64(max(0, v.ConflictPages.Total-len(v.ItemFailures)))
	for _, list := range [...]receiveFailureList{failures.provisional, failures.other} {
		count := min(len(list.items), maxReceiveItemFailureViews-len(v.ItemFailures))
		v.ItemFailures = append(v.ItemFailures, list.items[:count]...)
		v.OmittedItemFailures += list.omitted + uint64(len(list.items)-count)
	}
}

func discardReportFailure(report recovery.DiscardReport) *Failure {
	// The persistent attention reason already explains how to inspect the
	// stage. A generic deletion error would hide it until the next launch.
	if report.Attention == recovery.AttentionUnclaimed {
		return nil
	}
	switch report.Status {
	case recovery.DiscardCleanupPending:
		return &Failure{
			Code:       receiveDiscardCleanupPendingCode,
			EngineCode: string(engine.FailureOutputNeedsAttention),
			Message:    "partial data cleanup did not finish",
		}
	default:
		return &Failure{
			Code:       receiveDiscardNeedsAttentionCode,
			EngineCode: string(engine.FailureOutputNeedsAttention),
			Message:    "retained data needs attention before it can be discarded",
		}
	}
}

func receivePrimaryFailure(result *engine.TaskResult[engine.ReceiveResult]) *Failure {
	if result == nil || result.Err == nil {
		return nil
	}
	primary := engineFailure("receive_failed", result.Err)
	if isSourceExhaustedOnlyPrimary(result, primary) {
		return nil
	}
	return primary
}

func receiveCleanupFailure(result *engine.TaskResult[engine.ReceiveResult]) *Failure {
	if result == nil || result.CleanupError == nil {
		return nil
	}
	if result.Value.CleanupScope == engine.ReceiveCleanupRuntime {
		return engineFailure(receiveTeardownFailedCode, result.CleanupError)
	}
	return engineFailure(receiveCleanupFailedCode, result.CleanupError)
}

func projectCleanupScope(cleanupErr *Failure, scope engine.ReceiveCleanupScope) string {
	if cleanupErr == nil {
		return ""
	}
	if scope == engine.ReceiveCleanupRuntime {
		return receiveCleanupScopeRuntime
	}
	return receiveCleanupScopeOutput
}

// isSourceExhaustedOnlyPrimary reports a source_changed error that is already
// projected via Continuation=SourceChanged so later ShareStopped transitions
// never clash with a redundant error field, while keeping genuinely distinct
// primary faults (e.g. contract or output-attention failures) intact.
func isSourceExhaustedOnlyPrimary(result *engine.TaskResult[engine.ReceiveResult], primary *Failure) bool {
	rec := result.Value.Recovery
	if !rec.SourceExhausted() {
		return false
	}
	if rec.Reason == engine.ReceiveRecoveryContractFailure || rec.Reason == engine.ReceiveRecoveryOutputAttention {
		return false
	}
	return result.FailureClass == engine.FailureSourceDrift ||
		primary.EngineCode == string(engine.FailureSourceChanged)
}

func isLinkExhaustionPrimaryFailure(continuation ReceiveContinuation, primary *Failure) bool {
	if primary == nil {
		return false
	}
	return (continuation == ReceiveContinuationSourceChanged &&
		(primary.Code == "receive_needs_new_link" || primary.EngineCode == string(engine.FailureSourceChanged))) ||
		(continuation == ReceiveContinuationShareStopped &&
			(primary.Code == "share_stopped" || primary.EngineCode == string(engine.FailureShareStopped)))
}

// isCleanPauseOrCancelSettlement reports whether a user pause request or engine
// cancellation can project as a clean Paused/Cancelled state without masking
// inspection, output cleanup, or non-retryable terminal failures.
func isCleanPauseOrCancelSettlement(
	tr *receiveTransferRecord,
	result *engine.TaskResult[engine.ReceiveResult],
) bool {
	if tr.needsInspection {
		return false
	}
	if result.Outcome == engine.OutcomeCancelled {
		return true
	}
	return tr.pauseRequested && result.Value.Recovery.Retryable()
}

func pausedOrStoppedState(tr *receiveTransferRecord, hasLocalFault bool) ReceiveTransferState {
	if tr.continuation.cannotContinueOnLink() {
		return stoppedPausedTransferState(tr.publishedFiles, hasLocalFault)
	}
	return ReceiveTransferPaused
}

func isPureShareStopFailure(
	tr *receiveTransferRecord,
	result *engine.TaskResult[engine.ReceiveResult],
	primaryErr *Failure,
) bool {
	hasOutputCleanup := result.CleanupError != nil && result.Value.CleanupScope != engine.ReceiveCleanupRuntime
	if tr.continuation != ReceiveContinuationShareStopped || tr.needsInspection || tr.attention != "" ||
		hasOutputCleanup || result.FailureClass == engine.FailureLocal || result.FailureClass == engine.FailureUsage {
		return false
	}
	return primaryErr == nil || primaryErr.EngineCode == string(engine.FailureShareStopped)
}

func isShareStoppedError(err error) bool {
	if err == nil {
		return false
	}
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureShareStopped
}

func projectReceiveItemFailures(failures engine.ReceiveItemFailures) receiveItemFailures {
	var projected receiveItemFailures
	projected.other.omitted = failures.Omitted
	for _, f := range failures.Files {
		if f.Kind == engine.ReceiveFileFailureCollision {
			projected.provisional.add(ReceiveItemFailureView{Path: f.Path, Kind: recovery.BlockedDestinationCollision.String()})
			continue
		}
		if reason, ok := recovery.BlockedReasonFor(f.ItemBlock); ok && f.Kind == engine.ReceiveFileFailureItemBlocked {
			projected.provisional.add(ReceiveItemFailureView{Path: f.Path, Kind: reason.String()})
			continue
		}
		projected.other.add(ReceiveItemFailureView{Path: f.Path, Kind: string(f.Kind)})
	}
	for _, d := range failures.Directories {
		projected.other.add(ReceiveItemFailureView{Path: d.Path, Kind: string(d.Kind)})
	}
	return projected
}

func cloneFailure(value *Failure) *Failure {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// An attempt with zero new bytes can still have an older checkpoint at risk.
func (a *Application) applyOwnedRecoveryLocked(tr *receiveTransferRecord, ret *retainedReceiveRecord) {
	// Missing, busy or unreadable entries cannot certify an empty checkpoint.
	tr.invalidateEmptyCheckpoint()
	switch {
	case ret == nil || ret.running:
		tr.conflicts = filereview.Inventory{}
		return
	case tr.hasFinalizedDelivery():
		// Cleanup retries can change the remedy, never the sealed delivery
		// or a local cleanup error. Retired history stays dismissible.
		if tr.retention == engine.ReceiveRetentionCleanupReview && ret.delivery != nil {
			tr.attention = retainedAttentionCode(ret.state, ret.attention)
		}
		return
	case ret.delivery != nil:
		// Cleanup alone could also follow a discard of unfinished output.
		previous := tr.state
		tr.applyInventoryDelivery(ret)
		a.logReceiveDeliveryReconciledLocked(tr, previous)
		return
	case ret.state == recovery.OperationCleanupPending || ret.state == recovery.OperationNeedsAttention:
		a.markReceiveAttentionLocked(tr, retainedAttentionCode(ret.state, ret.attention), ret.conflicts)
		return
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
