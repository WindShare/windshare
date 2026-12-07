package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/engine"
)

type requestError struct {
	code       string
	engineCode engine.FailureCode
	err        error
}

func (e requestError) Error() string { return e.err.Error() }
func (e requestError) Unwrap() error { return e.err }

type receiveSessionHandle interface {
	ID() engine.TaskID
	Snapshot() engine.ReceiveSessionSnapshot
	Changes() <-chan struct{}
	Done() <-chan struct{}
	Observations() <-chan engine.Observation
	ListDirectoryPage(ctx context.Context, directory catalog.DirectoryID, pageIndex uint32, forceRefresh bool) (engine.ReceiveDirectoryPage, error)
	StreamFilePreview(ctx context.Context, request engine.FilePreviewRequest, onReady func(engine.FilePreviewMeta) (io.Writer, error)) error
	Close()
}

type engineReceiveSessionAdapter struct {
	session *engine.ReceiveSession
}

func (a *engineReceiveSessionAdapter) ID() engine.TaskID { return a.session.ID() }
func (a *engineReceiveSessionAdapter) Snapshot() engine.ReceiveSessionSnapshot {
	return a.session.Snapshot()
}
func (a *engineReceiveSessionAdapter) Changes() <-chan struct{} { return a.session.Changes() }
func (a *engineReceiveSessionAdapter) Done() <-chan struct{}    { return a.session.Done() }
func (a *engineReceiveSessionAdapter) Observations() <-chan engine.Observation {
	return a.session.Observations()
}
func (a *engineReceiveSessionAdapter) ListDirectoryPage(ctx context.Context, directory catalog.DirectoryID, pageIndex uint32, forceRefresh bool) (engine.ReceiveDirectoryPage, error) {
	return a.session.ListDirectoryPage(ctx, directory, pageIndex, forceRefresh)
}
func (a *engineReceiveSessionAdapter) StreamFilePreview(ctx context.Context, request engine.FilePreviewRequest, onReady func(engine.FilePreviewMeta) (io.Writer, error)) error {
	return a.session.StreamFilePreview(ctx, request, onReady)
}
func (a *engineReceiveSessionAdapter) Close() { a.session.Close() }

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

func (t browseTarget) directoryName() string {
	if len(t.breadcrumbs) == 0 {
		return ""
	}
	return t.breadcrumbs[len(t.breadcrumbs)-1].Name
}

type browseLoadState struct {
	target            browseTarget
	discoveredEntries *uint64
}

type receiveSessionRecord struct {
	id                string
	state             ReceiveSessionState
	pendingURL        string
	capability        link.Link
	hasCapability     bool
	connectivity      engine.ConnectivityPolicy
	shareInstance     catalog.ShareInstance
	syntheticRoot     catalog.DirectoryID
	contentPath       engine.ContentPath
	breadcrumbs       []ReceiveBreadcrumb
	currentDirectory  catalog.DirectoryID
	pageIndex         uint32
	pageCount         uint32
	rootBrowseStarted bool
	rootLoaded        bool
	activeBrowse      *browseLoadState
	failedBrowse      *browseTarget
	omittedCount      uint64
	entries           []ReceiveEntryView
	singleFile        *ReceiveEntryView
	pageError         *ReceivePageError
	err               *Failure

	stageActive     bool
	stageCtx        context.Context
	stageCancel     context.CancelFunc
	activeTransfers int
	closed          bool
	handle          receiveSessionHandle
	openCancel      context.CancelFunc
	browseCancel    context.CancelFunc
	browseSeq       uint64
}

func (r *receiveSessionRecord) attachable() bool {
	if r == nil || r.closed || !r.hasCapability || r.handle == nil {
		return false
	}
	switch r.state {
	case ReceiveSessionConnecting, ReceiveSessionConnected, ReceiveSessionReconnecting:
		return true
	default:
		return false
	}
}

func (a *Application) nextReceiveSessionIDLocked() string {
	a.receiveSessionSeq++
	return fmt.Sprintf("rs:%d", a.receiveSessionSeq)
}

func (a *Application) receiveOpenLocked(request Request) error {
	if a.closing {
		return engine.ErrClosed
	}
	if request.Receive == nil {
		return errors.New("receive payload is required")
	}
	input := request.Receive
	rawURL := strings.TrimSpace(input.URL)
	if rawURL == "" && a.receiveStage != nil && a.receiveStage.state == ReceiveSessionNeedsKey {
		rawURL = a.receiveStage.pendingURL
	}
	if rawURL == "" {
		return requestError{code: "invalid_receive_link", err: errors.New("share link is required")}
	}
	connectivity, err := parseConnectivityOrDefault(input.Connectivity)
	if err != nil {
		return requestError{code: "invalid_connectivity", err: err}
	}
	capability, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{
		URL:         rawURL,
		SeparateKey: strings.TrimSpace(input.SeparateKey),
	})
	if err != nil {
		if errors.Is(err, engine.ErrReceiveKeyRequired) {
			a.detachReceiveStageLocked()
			id := a.nextReceiveSessionIDLocked()
			a.receiveStage = &receiveSessionRecord{
				id:           id,
				state:        ReceiveSessionNeedsKey,
				pendingURL:   rawURL,
				connectivity: connectivity,
				stageActive:  true,
			}
			return nil
		}
		return classifyReceiveLinkError(err)
	}
	if a.deps.openReceiveSession == nil {
		return errors.New("receive is unavailable in this host")
	}

	a.detachReceiveStageLocked()
	id := a.nextReceiveSessionIDLocked()
	stageCtx, stageCancel := context.WithCancel(a.lifetime)
	openCtx, openCancel := context.WithCancel(a.lifetime)
	rec := &receiveSessionRecord{
		id:            id,
		state:         ReceiveSessionConnecting,
		capability:    capability,
		hasCapability: true,
		connectivity:  connectivity,
		stageActive:   true,
		stageCtx:      stageCtx,
		stageCancel:   stageCancel,
		openCancel:    openCancel,
	}
	a.receiveSessions[id] = rec
	a.receiveStage = rec

	req := engine.ReceiveSessionRequest{
		Capability:   capability,
		Connectivity: connectivity,
		Diagnostics:  a.receiveDiagnosticsSink(),
	}
	a.work.Go(func() {
		handle, openErr := a.deps.openReceiveSession(openCtx, req)
		a.mu.Lock()
		if a.closing || rec.closed {
			a.mu.Unlock()
			if handle != nil {
				handle.Close()
			}
			return
		}
		if openErr != nil {
			rec.state = ReceiveSessionFailed
			rec.err = engineFailure("receive_session_failed", openErr)
			a.releaseReceiveSessionIfUnusedLocked(rec)
			a.snapshotLocked()
			a.mu.Unlock()
			return
		}
		rec.handle = handle
		a.applyReceiveSessionSnapshotLocked(rec, handle.Snapshot())
		a.readers.Add(1)
		go a.observeReceiveSession(rec, handle)
		a.snapshotLocked()
		a.mu.Unlock()
	})
	return nil
}

func (a *Application) dispatchReceiveCommandLocked(request Request) (bool, error) {
	switch request.Command {
	case "receive_open":
		return true, a.receiveOpenLocked(request)
	case "receive_browse":
		return true, a.receiveBrowseLocked(request)
	case "receive_dismiss_page_error":
		return true, a.receiveDismissPageErrorLocked(request)
	case "receive_close_session":
		return true, a.receiveCloseSessionLocked()
	case "receive_download":
		return true, a.receiveDownloadLocked(request)
	case "receive_pause":
		return true, a.receivePauseLocked(request)
	case "receive_resume":
		return true, a.receiveResumeLocked(request)
	case "receive_redownload":
		return true, a.receiveRedownloadLocked(request)
	case "receive_discard":
		return true, a.receiveDiscardLocked(request)
	case "receive_dismiss":
		return true, a.receiveDismissLocked(request)
	case "receive_clear_completed":
		return true, a.receiveClearCompletedLocked()
	case "receive_refresh_retained":
		return true, a.receiveRefreshRetainedLocked(request)
	default:
		return false, nil
	}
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
			breadcrumbs = advanceBrowseBreadcrumbs(breadcrumbs, input.DirectoryID, input.Name)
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

func advanceBrowseBreadcrumbs(breadcrumbs []ReceiveBreadcrumb, directoryID, rawName string) []ReceiveBreadcrumb {
	for i, crumb := range breadcrumbs {
		if crumb.DirectoryID == directoryID {
			return breadcrumbs[:i+1]
		}
	}
	name := rawName
	if strings.TrimSpace(name) == "" {
		name = directoryID[:min(8, len(directoryID))]
	}
	return append(breadcrumbs, ReceiveBreadcrumb{
		DirectoryID: directoryID,
		Name:        name,
	})
}

func (a *Application) receiveCloseSessionLocked() error {
	a.detachReceiveStageLocked()
	return nil
}

func (a *Application) detachReceiveStageLocked() {
	rec := a.receiveStage
	if rec == nil {
		return
	}
	a.receiveStage = nil
	rec.stageActive = false
	if rec.stageCancel != nil {
		rec.stageCancel()
		rec.stageCancel = nil
	}
	if rec.browseCancel != nil {
		rec.browseCancel()
		rec.browseCancel = nil
	}
	rec.activeBrowse = nil
	a.releaseReceiveSessionIfUnusedLocked(rec)
}

func (a *Application) resolveReceivePreviewSession(sessionID string) (receiveSessionHandle, context.Context, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return nil, nil, engine.ErrClosed
	}
	var rec *receiveSessionRecord
	if sessionID != "" {
		rec = a.receiveSessions[sessionID]
	} else {
		rec = a.receiveStage
	}
	if rec == nil || !rec.stageActive || !rec.attachable() || rec.stageCtx == nil {
		return nil, nil, errors.New("receive session is unavailable for preview")
	}
	return rec.handle, rec.stageCtx, nil
}

func (a *Application) releaseReceiveSessionIfUnusedLocked(rec *receiveSessionRecord) {
	if rec == nil || rec.stageActive || rec.activeTransfers > 0 {
		return
	}
	if !rec.closed {
		rec.closed = true
		if rec.browseCancel != nil {
			rec.browseCancel()
			rec.browseCancel = nil
		}
		if rec.openCancel != nil {
			rec.openCancel()
			rec.openCancel = nil
		}
		if rec.handle != nil {
			rec.handle.Close()
		}
	}
	delete(a.receiveSessions, rec.id)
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

func (a *Application) observeReceiveSession(rec *receiveSessionRecord, handle receiveSessionHandle) {
	defer a.readers.Done()
	events := handle.Observations()
	changed := handle.Changes()
	snap := handle.Snapshot()
	a.mu.Lock()
	a.applyReceiveSessionSnapshotLocked(rec, snap)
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
			a.applyReceiveSessionSnapshotLocked(rec, snap)
			a.snapshotLocked()
			a.mu.Unlock()
		case record, ok := <-events:
			if !ok {
				events = nil
			} else {
				a.logObservation(rec.id, record)
			}
		}
	}
	if a.deps.addDropped != nil && snap.Result != nil {
		a.deps.addDropped(snap.Result.Observations.CapacityDropped)
	}
}

func (a *Application) applyReceiveSessionSnapshotLocked(rec *receiveSessionRecord, snap engine.ReceiveSessionSnapshot) {
	if rec.closed {
		return
	}
	if !snap.ShareInstance.IsZero() {
		rec.shareInstance = snap.ShareInstance
	}
	if !snap.SyntheticRoot.IsZero() {
		rec.syntheticRoot = snap.SyntheticRoot
		if len(rec.breadcrumbs) == 0 {
			rec.breadcrumbs = []ReceiveBreadcrumb{{
				DirectoryID: encodeIdentity(snap.SyntheticRoot[:]),
				Name:        "",
			}}
			rec.currentDirectory = snap.SyntheticRoot
		}
	}
	if snap.ContentPath != "" {
		rec.contentPath = snap.ContentPath
	}
	if rec.activeBrowse != nil {
		if snap.ScanProgress != nil && snap.ScanProgress.DirectoryID == rec.activeBrowse.target.directoryID {
			count := snap.ScanProgress.DiscoveredEntries
			rec.activeBrowse.discoveredEntries = &count
		} else {
			rec.activeBrowse.discoveredEntries = nil
		}
	}

	switch snap.State {
	case engine.ReceiveSessionConnecting:
		rec.state = ReceiveSessionConnecting
	case engine.ReceiveSessionConnected:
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
	case engine.ReceiveSessionReconnecting:
		rec.state = ReceiveSessionReconnecting
	case engine.ReceiveSessionStopped:
		a.markReceiveSessionStoppedLocked(rec, snap.Error)
	case engine.ReceiveSessionFailed:
		rec.state = ReceiveSessionFailed
		rec.activeBrowse = nil
		if snap.Error != nil {
			rec.err = engineFailure("receive_session_failed", snap.Error)
		} else if snap.Failure != nil {
			f := &Failure{Code: "receive_session_failed", EngineCode: string(snap.Failure.Code), Message: string(snap.Failure.Code)}
			if snap.Failure.Code == engine.FailureDestinationBinding && snap.Failure.DestinationBinding.Valid() {
				f.DestinationBinding = snap.Failure.DestinationBinding.String()
			}
			if snap.Failure.RetryAfter > 0 {
				f.RetryAfterMs = snap.Failure.RetryAfter.Milliseconds()
			}
			rec.err = f
		}
	case engine.ReceiveSessionClosed:
		rec.activeBrowse = nil
		if snap.ShareStopped {
			a.markReceiveSessionStoppedLocked(rec, nil)
		} else if snap.Error != nil && !isCancellationError(snap.Error) {
			rec.state = ReceiveSessionFailed
			rec.err = engineFailure("receive_session_failed", snap.Error)
		}
	}
}

func (a *Application) markReceiveSessionStoppedLocked(rec *receiveSessionRecord, stopErr error) {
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
	a.markShareInstanceStoppedLocked(rec.shareInstance)
}

func (a *Application) receiveDiagnosticsSink() diagnostics.Sink {
	if a.deps.senderTrace != nil {
		return a.deps.senderTrace.captureSink()
	}
	return diagnostics.Sink{}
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
