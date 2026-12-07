package desktop

import (
	"cmp"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

const publicationFailedCode = "publication_failed"

var errEmptyShareURL = errors.New("share capability produced an empty URL")

func (a *Application) snapshotLocked() Snapshot {
	next := Snapshot{
		SuperShareRedemption: a.redemption.view,
		SessionID:            a.sessionID, Revision: a.snapshotValue.Revision,
		Shares: make([]Share, 0, len(a.operations)), Setup: a.setup,
		Preferences: a.preferences, Account: a.accountView, SenderTrace: a.deps.senderTrace.state(),
		ReceiveSession: a.projectReceiveStageLocked(),
		Receives:       a.projectReceivesLocked(),
	}
	next.Preferences.CommunityNotice = a.communityNotice
	for _, op := range a.operations {
		view := a.reconcileAndProjectLocked(op)
		a.recordOfficialAuthorizationFailureLocked(op, view)
		next.Shares = append(next.Shares, view)
	}
	slices.SortFunc(next.Shares, func(left, right Share) int { return cmp.Compare(left.OperationID, right.OperationID) })
	if next.Revision != 0 && next.SuperShareRedemption == a.snapshotValue.SuperShareRedemption && next.SenderTrace == a.snapshotValue.SenderTrace &&
		reflect.DeepEqual(next.Shares, a.snapshotValue.Shares) && reflect.DeepEqual(next.Setup, a.snapshotValue.Setup) &&
		reflect.DeepEqual(next.Preferences, a.snapshotValue.Preferences) && accountViewEqual(next.Account, a.snapshotValue.Account) &&
		reflect.DeepEqual(next.ReceiveSession, a.snapshotValue.ReceiveSession) && reflect.DeepEqual(next.Receives, a.snapshotValue.Receives) {
		return a.snapshotValue
	}
	next.Revision++
	// Shares are sorted by operation ID, so a new share can shift later
	// positions. Compare by identity so only real state changes are logged.
	previous := make(map[string]*Share, len(a.snapshotValue.Shares))
	for i := range a.snapshotValue.Shares {
		previous[a.snapshotValue.Shares[i].OperationID] = &a.snapshotValue.Shares[i]
	}
	for _, view := range next.Shares {
		if before, ok := previous[view.OperationID]; !ok || !reflect.DeepEqual(view, *before) {
			a.logShareState(view)
		}
	}
	if !reflect.DeepEqual(next.ReceiveSession, a.snapshotValue.ReceiveSession) {
		a.logReceiveSessionState(next.ReceiveSession)
	}
	prevReceives := make(map[string]*ReceiveView, len(a.snapshotValue.Receives))
	for i := range a.snapshotValue.Receives {
		prevReceives[a.snapshotValue.Receives[i].OperationID] = &a.snapshotValue.Receives[i]
	}
	for _, view := range next.Receives {
		if before, ok := prevReceives[view.OperationID]; !ok || before.State != view.State || before.Continuation != view.Continuation || before.Attention != view.Attention || before.ContentPath != view.ContentPath || !reflect.DeepEqual(before.Error, view.Error) {
			a.logReceiveState(view)
		}
	}
	a.snapshotValue = next
	for subscriber := range a.subscribers {
		// Each queued value is a complete snapshot. Replacing it loses no state,
		// and a slow control connection cannot hold task or transfer progress.
		select {
		case <-subscriber.snapshots:
		default:
		}
		subscriber.snapshots <- next
	}
	return next
}

func (a *Application) snapshot() Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapshotLocked()
}

// reconcileAndProjectLocked samples each running task snapshot once so
// host-owned transitions (selection retention, publication-failure teardown)
// and wire projection never diverge across a concurrent state transition.
func (a *Application) reconcileAndProjectLocked(op *operation) Share {
	current, ok := op.phase.(running)
	if !ok {
		return projectShare(op)
	}
	state := current.task.Snapshot()
	if a.retainFailedSelectionLocked(op, current, state) {
		return projectShare(op)
	}
	current = a.enforceSharePublicationLocked(op, current, state)
	view := Share{OperationID: op.id, CreatedAt: op.createdAt.UnixMilli()}
	projectTaskSnapshot(&view, current, state)
	return view
}

// If a ready share cannot produce a valid capability URL, stop the running
// task so it settles cleanly rather than emitting an illegal empty-URL Sharing
// frame or leaking relay registrations behind a synthetic failure view.
func (a *Application) enforceSharePublicationLocked(op *operation, current running, state engine.ShareSnapshot) running {
	if current.publicationError != nil || state.Result != nil ||
		state.Startup != engine.ShareReadyReached || state.State != engine.TaskRunning {
		return current
	}
	if _, err := publicationURL(state.Ready, current.frontURL); err != nil {
		current.publicationError = err
		op.phase = current
		a.deps.log("host.share_publication_failed", map[string]any{
			"operation_id":            op.id,
			"task_id":                 string(current.task.ID()),
			"error_code":              publicationFailedCode,
			"has_ready_frontend":      state.Ready.Frontend != "",
			"has_configured_frontend": current.frontURL != "",
		})
		current.task.StopShare()
	}
	return current
}

func publicationURL(ready engine.ShareReady, fallbackFrontend string) (string, error) {
	frontend := ready.Frontend
	if frontend == "" {
		frontend = fallbackFrontend
	}
	linkURL, err := ready.Capability.URL(frontend)
	if err != nil {
		return "", err
	}
	if linkURL == "" {
		return "", errEmptyShareURL
	}
	return linkURL, nil
}

func publicationFailure(err error) *Failure {
	result := failure(publicationFailedCode, err)
	result.EngineCode = string(engine.FailureCapabilityInvalid)
	return result
}

func projectShare(op *operation) Share {
	view := Share{OperationID: op.id, CreatedAt: op.createdAt.UnixMilli()}
	switch current := op.phase.(type) {
	case awaitingConfiguration:
		view.State, view.Error, view.Blocking = AwaitingConfiguration, current.failure, &current.block
	case awaitingNetwork:
		view.State, view.Error, view.Blocking = AwaitingNetwork, current.failure, &current.block
	case awaitingAuthorization:
		view.State, view.Authorization = AwaitingAuthorization, &current.authority
	case admission:
		view.State = Admitting
		if current.cancelling {
			view.State = Stopping
		}
	case terminal:
		view.State, view.Result, view.Error = Finished, &current.result, current.error
	case running:
		projectTask(&view, current)
	}
	return view
}

func projectTask(view *Share, current running) {
	projectTaskSnapshot(view, current, current.task.Snapshot())
}

func projectTaskSnapshot(view *Share, current running, state engine.ShareSnapshot) {
	view.TaskID, view.State = string(current.task.ID()), Preparing
	switch state.Startup {
	case engine.ShareAwaitingAuthorization:
		view.State = AwaitingAuthorization
		view.Authorization = state.Authorization
	case engine.ShareReadyReached:
		projectShareReady(view, current, state.Ready)
	case engine.ShareStartupFailed:
		if state.StartupError != nil && !isCancellationError(state.StartupError) {
			view.Error = engineFailure("startup_failed", state.StartupError)
		}
	}
	if current.publicationError != nil || state.State == engine.TaskStopping {
		view.State = Stopping
		view.URL = ""
		view.BackupURL = ""
		view.Authorization = nil
	}
	if state.Result == nil && view.State == Sharing && state.RelayAvailability != nil {
		view.Relay = &RelayAvailability{
			Available: state.RelayAvailability.Available,
			Total:     state.RelayAvailability.Total,
			EverReady: state.RelayAvailability.EverReady,
			Terminal:  state.RelayAvailability.Terminal,
		}
	}
	if state.SourceOmissions != nil && state.SourceOmissions.Count > 0 {
		samples := make([]SourceOmission, 0, len(state.SourceOmissions.Samples))
		for _, sample := range state.SourceOmissions.Samples {
			samples = append(samples, SourceOmission{
				Name:   sample.Name,
				Reason: string(sample.Reason),
				Detail: sample.Detail,
			})
		}
		view.Omissions = &SourceOmissions{
			Count:   state.SourceOmissions.Count,
			Samples: samples,
		}
	}
	if state.Result != nil {
		projectTaskCompletion(view, current, state, state.Result)
	}
}

func projectShareReady(view *Share, current running, ready engine.ShareReady) {
	summary := ready.SelectedRootSummary
	view.Selection = &Selection{Count: summary.SelectedCount()}
	if root, ok := summary.SingleRoot(); ok {
		selected := &SelectedRoot{Name: root.Name(), Kind: "directory"}
		if root.Kind() == liveshare.SelectedRootKindFile {
			selected.Kind = "file"
			size, _ := root.FileSize()
			selected.FileSize = &size
		}
		view.Selection.Root = selected
	}
	if current.publicationError != nil {
		return
	}
	linkURL, err := publicationURL(ready, current.frontURL)
	if err != nil {
		// Never emit Sharing without a capability URL; the wire schema
		// requires ShareState::Sharing.url.
		view.State = Stopping
		return
	}
	view.State = Sharing
	view.URL = linkURL
	if ready.AlternateFrontend != "" {
		view.BackupURL, _ = ready.Capability.URL(ready.AlternateFrontend)
	}
}

func projectTaskCompletion(view *Share, current running, state engine.ShareSnapshot, result *engine.TaskResult[engine.ShareResult]) {
	view.State, view.URL, view.BackupURL, view.Relay = Finished, "", "", nil
	view.Authorization = state.Authorization
	completion := Completion{
		Outcome:    outcomeName(result.Outcome),
		StopReason: reasonName(result.StopReason),
	}
	switch {
	case current.publicationError != nil && result.Outcome != engine.OutcomeCancelled:
		completion.Outcome = OutcomeFailed
		completion.Error = errorText(current.publicationError)
		completion.CleanupError = errorText(result.CleanupError)
		view.Error = publicationFailure(current.publicationError)
	case result.Outcome == engine.OutcomeFailed:
		completion.Error = errorText(result.Err)
		completion.CleanupError = errorText(result.CleanupError)
		view.Error = terminalTaskFailure(state, result)
	default:
		// Task settlement owns terminal outcome semantics: cancellation or clean
		// stop must never surface a startup or cancellation cause as a failure.
		view.Error = nil
	}
	view.Result = &completion
}

func terminalTaskFailure(state engine.ShareSnapshot, result *engine.TaskResult[engine.ShareResult]) *Failure {
	if state.Startup == engine.ShareStartupFailed && state.StartupError != nil && !isCancellationError(state.StartupError) {
		return engineFailure("startup_failed", state.StartupError)
	}
	if result.Err != nil {
		return engineFailure("share_failed", result.Err)
	}
	if result.CleanupError != nil {
		return engineFailure("share_failed", result.CleanupError)
	}
	return nil
}

func isCancellationError(err error) bool {
	described, ok := engine.DescribeFailure(err)
	return ok && described.Code == engine.FailureCanceled
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	if reason, ok := engine.DescribeFailure(err); ok && reason.RelayBaseHint.URL() != "" {
		return relayconfig.RelayRouteGuidance(reason.RelayBaseHint)
	}
	return err.Error()
}

func outcomeName(value engine.Outcome) Outcome {
	switch value {
	case engine.OutcomeStopped:
		return OutcomeStopped
	case engine.OutcomeCancelled:
		return OutcomeCancelled
	default:
		return OutcomeFailed
	}
}

func reasonName(value engine.StopReason) StopReason {
	switch value {
	case engine.Cancelled:
		return Cancelled
	case engine.ShareStopped:
		return ShareStopped
	case engine.ApplicationClosed:
		return ApplicationClosed
	default:
		return NoStopReason
	}
}

func (a *Application) projectReceivesLocked() []ReceiveView {
	// Refresh running tasks first so receiveOpID ownership reclamation removes
	// any superseded record before views are projected.
	for _, tr := range a.receives {
		if tr.task != nil {
			a.applyReceiveTaskSnapshotLocked(tr, tr.task, tr.task.Snapshot())
		}
	}
	views := make([]ReceiveView, 0, len(a.receives)+len(a.retainedOps))
	ownedOps := make(map[receivecontract.OperationID]struct{}, len(a.receives))
	for _, tr := range a.receives {
		if !tr.receiveOpID.IsZero() {
			ownedOps[tr.receiveOpID] = struct{}{}
		}
		views = append(views, projectReceiveView(tr))
	}
	for _, ret := range a.retainedOps {
		if _, owned := ownedOps[ret.opID]; owned {
			continue
		}
		views = append(views, a.projectRetainedViewLocked(ret))
	}
	slices.SortFunc(views, func(left, right ReceiveView) int {
		if c := cmp.Compare(receiveViewOrderTier(left), receiveViewOrderTier(right)); c != 0 {
			return c
		}
		if c := cmp.Compare(right.CreatedAt, left.CreatedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(right.CompletedBytes, left.CompletedBytes); c != 0 {
			return c
		}
		return cmp.Compare(left.OperationID, right.OperationID)
	})
	return views
}

// Order active transfers first, actionable/retained items second, and completed
// history last so cross-restart records (CreatedAt == 0) never sink below history.
func receiveViewOrderTier(view ReceiveView) int {
	if view.State.active() && !view.ExternalRunning {
		return 0
	}
	if view.State == ReceiveTransferCompleted {
		return 2
	}
	return 1
}

func projectReceiveView(tr *receiveTransferRecord) ReceiveView {
	continuation := tr.continuation.normalized()
	reusableBytes := tr.restartReusableBytes
	if continuation.cannotContinueOnLink() || tr.attention != "" {
		reusableBytes = 0
	}
	var createdAt int64
	if !tr.createdAt.IsZero() {
		createdAt = tr.createdAt.UnixMilli()
	}
	view := ReceiveView{
		OperationID:          tr.id,
		SessionID:            tr.sessionID,
		Retained:             tr.retainedOrigin,
		Continuation:         continuation,
		Attention:            tr.attention,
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
		RestartReusableBytes: reusableBytes,
		BytesPerSecond:       tr.bytesPerSecond,
		DiscoveryComplete:    tr.discoveryComplete,
		CountersExact:        tr.countersExact,
		SourceOmittedEntries: tr.sourceOmittedEntries,
		HasSourceDrift:       tr.hasSourceDrift,
		Error:                cloneFailure(tr.err),
		ItemFailures:         append([]ReceiveItemFailureView(nil), tr.itemFailures...),
		OmittedItemFailures:  tr.omittedItemFailures,
		NameAdjustmentsCount: tr.nameAdjustmentsCount,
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
		view.CanPause = !tr.discarding
	case ReceiveTransferPausing:
	case ReceiveTransferCompleted:
		view.CanDismiss = true
	default:
		// Paused (including non-retryable OutcomePaused), partial, failed, and
		// cancelled transfers share the same retryability and retention rules.
		hasAttention := tr.attention != ""
		unownedInspection := tr.needsInspection && !tr.hasRetainedCheckpoint
		view.CanResume = tr.canRetry && !continuation.cannotContinueOnLink() && !hasAttention && !tr.discarding
		view.CanRedownload = !continuation.cannotContinueOnLink() && !hasAttention && !unownedInspection && !tr.discarding
		view.CanDiscard = tr.hasRetainedCheckpoint && !tr.receiveOpID.IsZero() && !tr.discarding
		view.CanDismiss = !tr.discarding && !tr.hasRetainedCheckpoint
	}
	return view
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
		view.ItemFailures, view.OmittedItemFailures = projectBlockedItemViews(ret.blockedItems)
	}

	shareStopped := a.isShareInstanceStoppedLocked(ret.shareInstance)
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
		}
		view.CanDiscard = !ret.discarding
		view.RestartReusableBytes = 0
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

func (a *Application) applyReceiveDiscardIncompleteLocked(
	tr *receiveTransferRecord,
	report recovery.DiscardReport,
	preserveErr bool,
) {
	if attention := receiveDiscardAttention(report); attention != "" {
		a.markReceiveAttentionLocked(tr, attention, report.BlockedItems)
	}
	if !preserveErr || tr.err == nil {
		tr.err = discardReportFailure(report)
	}
}

func (a *Application) markReceiveAttentionLocked(
	tr *receiveTransferRecord,
	attention string,
	blockedItems []recovery.BlockedItem,
) {
	tr.hasRetainedCheckpoint = true
	tr.needsInspection = true
	tr.attention = attention
	tr.state = ReceiveTransferFailed
	tr.canRetry = false
	tr.restartReusableBytes = 0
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
		if tr.running() || tr.discarding || tr.state == ReceiveTransferCompleted || tr.receiveOpID.IsZero() {
			continue
		}
		ret, ok := retainedByOp[tr.receiveOpID]
		if !ok || !sameDestinationRoot(ret.root, tr.destinationRoot) {
			continue
		}
		if ret.state != recovery.OperationCleanupPending && ret.state != recovery.OperationNeedsAttention {
			continue
		}
		a.markReceiveAttentionLocked(tr, retainedAttentionCode(ret.state, ret.attention), ret.blockedItems)
	}
}

func receiveTerminalFailure(result *engine.TaskResult[engine.ReceiveResult]) *Failure {
	if result == nil {
		return nil
	}
	if result.Err != nil {
		return engineFailure("receive_failed", result.Err)
	}
	if result.CleanupError != nil {
		return engineFailure("receive_failed", result.CleanupError)
	}
	return nil
}

func projectReceiveItemFailures(failures engine.ReceiveItemFailures) ([]ReceiveItemFailureView, uint64) {
	total := len(failures.Files) + len(failures.Directories)
	if total == 0 {
		return nil, failures.Omitted
	}
	limit := min(total, maxReceiveItemFailureViews)
	projected := make([]ReceiveItemFailureView, 0, limit)
	omitted := failures.Omitted
	for _, f := range failures.Files {
		if len(projected) < limit {
			projected = append(projected, ReceiveItemFailureView{Path: f.Path, Kind: string(f.Kind)})
		} else {
			omitted++
		}
	}
	for _, d := range failures.Directories {
		if len(projected) < limit {
			projected = append(projected, ReceiveItemFailureView{Path: d.Path, Kind: string(d.Kind)})
		} else {
			omitted++
		}
	}
	return projected, omitted
}

func (a *Application) projectReceiveStageLocked() *ReceiveSessionView {
	rec := a.receiveStage
	if rec == nil || !rec.stageActive {
		return nil
	}
	view := &ReceiveSessionView{
		SessionID:    rec.id,
		State:        rec.state,
		Connectivity: rec.connectivity.String(),
		PageIndex:    rec.pageIndex,
		PageCount:    rec.pageCount,
		RootLoaded:   rec.rootLoaded,
		OmittedCount: rec.omittedCount,
		PageError:    clonePageError(rec.pageError),
		Error:        cloneFailure(rec.err),
		Breadcrumbs:  append([]ReceiveBreadcrumb(nil), rec.breadcrumbs...),
		Entries:      cloneReceiveEntries(rec.entries),
		SingleFile:   cloneReceiveEntry(rec.singleFile),
	}
	if rec.activeBrowse != nil {
		loading := &BrowseLoadingView{
			DirectoryName: rec.activeBrowse.target.directoryName(),
		}
		if rec.activeBrowse.discoveredEntries != nil {
			count := *rec.activeBrowse.discoveredEntries
			loading.DiscoveredEntries = &count
		}
		view.BrowseLoading = loading
	}
	if rec.hasCapability {
		view.ShareID = rec.capability.ShareID
	}
	if !rec.shareInstance.IsZero() {
		view.ShareInstance = encodeIdentity(rec.shareInstance[:])
	}
	if !rec.syntheticRoot.IsZero() {
		view.SyntheticRoot = encodeIdentity(rec.syntheticRoot[:])
	}
	if !rec.currentDirectory.IsZero() {
		view.CurrentDirectory = encodeIdentity(rec.currentDirectory[:])
	}
	if rec.contentPath != "" {
		view.ContentPath = string(rec.contentPath)
	}
	return view
}

func projectDirectoryEntries(breadcrumbs []ReceiveBreadcrumb, entries []catalog.Entry) []ReceiveEntryView {
	prefix := canonicalPrefix(breadcrumbs)
	projected := make([]ReceiveEntryView, 0, len(entries))
	for _, entry := range entries {
		nodeID := entry.NodeID()
		canonical := entry.Name()
		if prefix != "" {
			canonical = prefix + "/" + canonical
		}
		item := ReceiveEntryView{
			NodeID:        encodeIdentity(nodeID[:]),
			Name:          entry.Name(),
			CanonicalPath: canonical,
		}
		switch entry.Kind() {
		case catalog.NodeKindFile:
			item.Kind = "file"
			size := entry.ExpectedSize()
			item.Size = &size
		case catalog.NodeKindDirectory:
			item.Kind = "directory"
		default:
			continue
		}
		if modified := entry.ModifiedTime(); modified.Present() {
			ms := modified.Seconds()*1000 + int64(modified.Nanoseconds()/1_000_000)
			item.ModifiedAtMs = &ms
		}
		projected = append(projected, item)
	}
	return projected
}

func canonicalPrefix(breadcrumbs []ReceiveBreadcrumb) string {
	parts := make([]string, 0, len(breadcrumbs))
	for _, crumb := range breadcrumbs {
		if crumb.Name != "" {
			parts = append(parts, crumb.Name)
		}
	}
	return strings.Join(parts, "/")
}

func detectSingleFileShare(
	syntheticRoot catalog.DirectoryID,
	breadcrumbs []ReceiveBreadcrumb,
	page engine.ReceiveDirectoryPage,
	entries []ReceiveEntryView,
) *ReceiveEntryView {
	if page.DirectoryID != syntheticRoot || len(breadcrumbs) != 1 || breadcrumbs[0].Name != "" ||
		page.PageIndex != 0 || page.HasMore() || page.OmittedCount != 0 || len(entries) != 1 {
		return nil
	}
	if entries[0].Kind != "file" {
		return nil
	}
	return cloneReceiveEntry(&entries[0])
}

func cloneFailure(value *Failure) *Failure {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func clonePageError(value *ReceivePageError) *ReceivePageError {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneReceiveEntry(value *ReceiveEntryView) *ReceiveEntryView {
	if value == nil {
		return nil
	}
	copied := *value
	if value.Size != nil {
		size := *value.Size
		copied.Size = &size
	}
	if value.ModifiedAtMs != nil {
		ms := *value.ModifiedAtMs
		copied.ModifiedAtMs = &ms
	}
	return &copied
}

func cloneReceiveEntries(entries []ReceiveEntryView) []ReceiveEntryView {
	if len(entries) == 0 {
		return nil
	}
	result := make([]ReceiveEntryView, len(entries))
	for i := range entries {
		result[i] = *cloneReceiveEntry(&entries[i])
	}
	return result
}
