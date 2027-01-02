package desktop

import (
	"context"
	"errors"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/engine"
)

const breadcrumbFallbackIDPrefixLen = 8

// displayName returns a visible label for a non-root breadcrumb without mutating
// the canonical catalog component stored in Name.
func (b ReceiveBreadcrumb) displayName() string {
	if b.Name == "" {
		return ""
	}
	if strings.TrimSpace(b.Name) != "" {
		return b.Name
	}
	return b.DirectoryID[:min(breadcrumbFallbackIDPrefixLen, len(b.DirectoryID))]
}

type browseTarget struct {
	directoryID  catalog.DirectoryID
	pageIndex    uint32
	breadcrumbs  []ReceiveBreadcrumb
	forceRefresh bool
}

func (t browseTarget) clone() browseTarget {
	return browseTarget{
		directoryID:  t.directoryID,
		pageIndex:    t.pageIndex,
		breadcrumbs:  append([]ReceiveBreadcrumb(nil), t.breadcrumbs...),
		forceRefresh: t.forceRefresh,
	}
}

func (t browseTarget) loadingDisplayName() string {
	if len(t.breadcrumbs) == 0 {
		return ""
	}
	return t.breadcrumbs[len(t.breadcrumbs)-1].displayName()
}

type browseLoadState struct {
	target            browseTarget
	discoveredEntries *uint64
}

func (a *Application) markReceiveSessionConnectedLocked(rec *receiveSessionRecord) {
	if rec.state != ReceiveSessionConnected {
		for _, tr := range a.receives {
			a.rebindRetainedTransferLocked(tr, rec)
		}
	}
	rec.state = ReceiveSessionConnected
	rec.err = nil
	if rec.stageActive && !rec.rootBrowseStarted && !rec.syntheticRoot.IsZero() {
		rec.rootBrowseStarted = true
		rootTarget := browseTarget{
			directoryID: rec.syntheticRoot,
			pageIndex:   0,
			breadcrumbs: []ReceiveBreadcrumb{{
				DirectoryID: encodeIdentity(rec.syntheticRoot[:]),
				Name:        "",
			}},
		}
		a.startBrowseLocked(rec, rootTarget, false)
		a.scheduleRetainedRefreshLocked()
	}
}

func (a *Application) markReceiveSessionStoppedLocked(rec *receiveSessionRecord, stop engine.ReceiveStopEvidence, stopErr error) {
	first := rec.state != ReceiveSessionStopped
	rec.state = ReceiveSessionStopped
	rec.activeBrowse = nil
	rec.pageError = nil
	rec.failedBrowse = nil
	if rec.browseCancel != nil {
		rec.browseCancel()
		rec.browseCancel = nil
	}
	if stopErr != nil {
		rec.err = engineFailure("share_stopped", stopErr)
	}
	if first && stop.Source != engine.ReceiveShareStopUnconfirmed {
		a.applyReceiveStopLocked(stop, nil)
		a.scheduleRetainedRefreshLocked()
	}
}

func (a *Application) requireReopenedLinkLocked(tr *receiveTransferRecord) {
	tr.continuation = ReceiveContinuationReopenNeeded
	tr.canRetry = false
	if isLinkExhaustionPrimaryFailure(ReceiveContinuationShareStopped, tr.err) {
		tr.err = nil
	}
	if !tr.hasLocalFault() {
		tr.state = ReceiveTransferPaused
	}
	// A replacement link may have finished joining before the old writer settled.
	if next := a.receiveStage; next != nil && next.id != tr.sessionID && next.state == ReceiveSessionConnected {
		a.rebindRetainedTransferLocked(tr, next)
	}
}

func (a *Application) rebindRetainedTransferLocked(tr *receiveTransferRecord, rec *receiveSessionRecord) {
	if tr.continuation != ReceiveContinuationReopenNeeded || tr.running() || tr.discarding() ||
		tr.needsInspection || tr.attention != "" || rec.shareInstance.IsZero() ||
		tr.shareInstance != rec.shareInstance || a.isShareInstanceStoppedLocked(rec.shareInstance) {
		return
	}
	tr.capability = rec.capability.Clone()
	tr.sessionID = rec.id
	tr.continuation = ReceiveContinuationReady
	tr.canRetry = true
}

func (a *Application) receiveBrowseLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if request.Receive == nil {
		return errors.New("receive payload is required")
	}
	rec := a.receiveStage
	if rec == nil || !rec.stageActive {
		return errors.New("no active receive session")
	}
	input := request.Receive
	if input.SessionID != "" && input.SessionID != rec.id {
		return errors.New("receive session mismatch")
	}
	if rec.handle == nil || rec.syntheticRoot.IsZero() {
		return errors.New("receive session is not connected")
	}
	if rec.state == ReceiveSessionStopped || rec.state == ReceiveSessionFailed {
		return errors.New("receive session is no longer active")
	}

	if input.Retry && rec.failedBrowse != nil {
		// Preserve whether the failed operation was an explicit refresh so retrying a
		// failed page turn does not invalidate already-cached prefix pages.
		retryTarget := rec.failedBrowse.clone()
		a.startBrowseLocked(rec, retryTarget, retryTarget.forceRefresh || input.ForceRefresh)
		return nil
	}
	if input.Retry && rec.pageError != nil && !rec.pageError.Retryable {
		// Reject futile retry commands against a permanently failed directory target
		// rather than falling through to reload the parent directory.
		return requestError{
			code: "browse_not_retryable",
			err:  errors.New("this folder failure cannot be retried on the current link"),
		}
	}
	target, err := resolveBrowseTarget(rec, input)
	if err != nil {
		return err
	}
	a.startBrowseLocked(rec, target, input.ForceRefresh || input.Retry)
	return nil
}

func (a *Application) receiveDismissPageErrorLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	rec := a.receiveStage
	if rec == nil || !rec.stageActive {
		return nil
	}
	if request.Receive != nil && request.Receive.SessionID != "" && request.Receive.SessionID != rec.id {
		return nil
	}
	rec.pageError = nil
	rec.failedBrowse = nil
	return nil
}

func resolveBrowseTarget(rec *receiveSessionRecord, input *ReceiveInput) (browseTarget, error) {
	breadcrumbs := append([]ReceiveBreadcrumb(nil), rec.breadcrumbs...)
	var targetDir catalog.DirectoryID
	switch {
	case input.BreadcrumbIndex != nil:
		idx := *input.BreadcrumbIndex
		if idx < 0 || idx >= len(breadcrumbs) {
			return browseTarget{}, errors.New("breadcrumb index out of range")
		}
		breadcrumbs = breadcrumbs[:idx+1]
		decoded, err := decodeDirectoryID(breadcrumbs[idx].DirectoryID)
		if err != nil {
			return browseTarget{}, err
		}
		targetDir = decoded
	case input.DirectoryID != "":
		decoded, err := decodeDirectoryID(input.DirectoryID)
		if err != nil {
			return browseTarget{}, err
		}
		targetDir = decoded
		if decoded != rec.currentDirectory {
			breadcrumbs, err = advanceBrowseBreadcrumbs(breadcrumbs, rec.entries, encodeIdentity(decoded[:]), input.Name)
			if err != nil {
				return browseTarget{}, err
			}
		}
	default:
		targetDir = rec.currentDirectory
		if targetDir.IsZero() {
			targetDir = rec.syntheticRoot
		}
	}
	if len(breadcrumbs) == 0 {
		breadcrumbs = []ReceiveBreadcrumb{{
			DirectoryID: encodeIdentity(rec.syntheticRoot[:]),
			Name:        "",
		}}
	}
	return browseTarget{
		directoryID: targetDir,
		pageIndex:   input.PageIndex,
		breadcrumbs: breadcrumbs,
	}, nil
}

// advanceBrowseBreadcrumbs records the exact canonical catalog component in
// ReceiveBreadcrumb.Name so descendant CanonicalPath construction never drifts
// from the authenticated catalog, even for valid whitespace-only folder names.
// Any readable fallback label belongs strictly to presentation.
func advanceBrowseBreadcrumbs(
	breadcrumbs []ReceiveBreadcrumb,
	currentEntries []ReceiveEntryView,
	directoryID, rawName string,
) ([]ReceiveBreadcrumb, error) {
	for i, crumb := range breadcrumbs {
		if crumb.DirectoryID == directoryID {
			return breadcrumbs[:i+1], nil
		}
	}
	name := ""
	for _, entry := range currentEntries {
		if entry.Kind == "directory" && entry.NodeID == directoryID {
			name = entry.Name
			break
		}
	}
	if name == "" {
		canonical, err := catalog.CanonicalName(rawName)
		if err != nil {
			return nil, requestError{
				code: "invalid_browse_name",
				err:  errors.New("directory name must be a valid catalog component"),
			}
		}
		name = canonical
	}
	return append(breadcrumbs, ReceiveBreadcrumb{
		DirectoryID: directoryID,
		Name:        name,
	}), nil
}

// startBrowseLocked keeps the committed directory, breadcrumbs, and entries intact
// until ListDirectoryPage succeeds so a failed navigation never desynchronizes the UI.
func (a *Application) startBrowseLocked(rec *receiveSessionRecord, target browseTarget, forceRefresh bool) {
	if rec == nil || rec.closed || rec.handle == nil {
		return
	}
	if rec.browseCancel != nil {
		rec.browseCancel()
	}
	browseCtx, cancel := context.WithCancel(a.lifetime)
	rec.browseCancel = cancel
	rec.browseSeq++
	seq := rec.browseSeq
	pending := target.clone()
	pending.forceRefresh = forceRefresh
	rec.activeBrowse = &browseLoadState{target: pending}
	rec.pageError = nil
	rec.failedBrowse = nil
	handle := rec.handle

	a.readers.Go(func() {
		defer cancel()
		page, err := handle.ListDirectoryPage(browseCtx, pending.directoryID, pending.pageIndex, forceRefresh)
		a.mu.Lock()
		defer a.mu.Unlock()
		if rec.closed || !rec.stageActive || rec.browseSeq != seq ||
			rec.state == ReceiveSessionStopped || rec.state == ReceiveSessionFailed {
			return
		}
		rec.activeBrowse = nil
		if err != nil {
			if errors.Is(err, context.Canceled) && a.closing {
				return
			}
			retryable := engine.BrowseErrorRetryable(err)
			if retryable {
				failed := pending.clone()
				rec.failedBrowse = &failed
			} else {
				rec.failedBrowse = nil
			}
			rec.pageError = &ReceivePageError{
				Failure:   *engineFailure("browse_failed", err),
				Retryable: retryable,
			}
			a.snapshotLocked()
			return
		}
		entries := projectDirectoryEntries(pending.breadcrumbs, page.Entries)
		if a.tryAutoEnterSingleFolderLocked(rec, pending, page, entries) {
			a.snapshotLocked()
			return
		}
		if pending.directoryID == rec.syntheticRoot && page.PageIndex == 0 {
			rec.rootLoaded = true
		}
		rec.breadcrumbs = pending.breadcrumbs
		rec.currentDirectory = page.DirectoryID
		rec.pageIndex = page.PageIndex
		rec.pageCount = page.PageCount
		rec.omittedCount = page.OmittedCount
		rec.entries = entries
		rec.pageError = nil
		rec.failedBrowse = nil
		rec.singleFile = detectSingleFileShare(rec.syntheticRoot, pending.breadcrumbs, page, entries)
		a.snapshotLocked()
	})
}

func (a *Application) tryAutoEnterSingleFolderLocked(
	rec *receiveSessionRecord,
	pending browseTarget,
	page engine.ReceiveDirectoryPage,
	entries []ReceiveEntryView,
) bool {
	if rec.rootLoaded || pending.directoryID != rec.syntheticRoot || page.PageIndex != 0 ||
		page.HasMore() || page.OmittedCount != 0 || len(entries) != 1 || entries[0].Kind != "directory" {
		return false
	}
	folderID, err := decodeDirectoryID(entries[0].NodeID)
	if err != nil {
		return false
	}
	// Promote the sole shared folder to home breadcrumb level immediately so the UI
	// renders its title and "Receive all" action without flashing a 1-row wrapper.
	home := []ReceiveBreadcrumb{{
		DirectoryID: entries[0].NodeID,
		Name:        entries[0].Name,
	}}
	rec.rootLoaded = true
	rec.breadcrumbs = home
	rec.currentDirectory = folderID
	rec.pageIndex = 0
	rec.pageCount = 0
	rec.omittedCount = 0
	rec.entries = nil
	rec.singleFile = nil
	rec.pageError = nil
	rec.failedBrowse = nil
	a.startBrowseLocked(rec, browseTarget{
		directoryID: folderID,
		pageIndex:   0,
		breadcrumbs: home,
	}, false)
	return true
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

func (a *Application) projectReceiveStageLocked() *ReceiveSessionView {
	rec := a.receiveStage
	if rec == nil || !rec.stageActive {
		return nil
	}
	view := &ReceiveSessionView{
		SessionID:               rec.id,
		State:                   rec.state,
		Connectivity:            rec.connectivity.String(),
		PageIndex:               rec.pageIndex,
		PageCount:               rec.pageCount,
		RootLoaded:              rec.rootLoaded,
		OmittedCount:            rec.omittedCount,
		PageError:               clonePageError(rec.pageError),
		Error:                   cloneFailure(rec.err),
		Breadcrumbs:             append([]ReceiveBreadcrumb(nil), rec.breadcrumbs...),
		Entries:                 cloneReceiveEntries(rec.entries),
		SingleFile:              cloneReceiveEntry(rec.singleFile),
		SingleFileSourceChanged: a.isSessionSingleFileSourceChangedLocked(rec),
	}
	if rec.activeBrowse != nil {
		loading := &BrowseLoadingView{
			DirectoryName: rec.activeBrowse.target.loadingDisplayName(),
		}
		if rec.activeBrowse.discoveredEntries != nil {
			count := *rec.activeBrowse.discoveredEntries
			loading.DiscoveredEntries = &count
		}
		view.BrowseLoading = loading
	}
	if rec.capability != nil {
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
