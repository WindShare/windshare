package desktop

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/engine"
)

type requestError struct {
	code string
	err  error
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
func (a *engineReceiveSessionAdapter) Close() { a.session.Close() }

type receiveSessionRecord struct {
	id                    string
	state                 ReceiveSessionState
	pendingURL            string
	capability            link.Link
	hasCapability         bool
	connectivity          engine.ConnectivityPolicy
	shareInstance         catalog.ShareInstance
	syntheticRoot         catalog.DirectoryID
	contentPath           engine.ContentPath
	breadcrumbs           []ReceiveBreadcrumb
	currentDirectory      catalog.DirectoryID
	pageIndex             uint32
	hasMore               bool
	loadingPage           bool
	rootLoaded            bool
	scanDiscoveredEntries *uint64
	omittedCount          uint64
	entries               []ReceiveEntryView
	singleFile            *ReceiveEntryView
	pageError             *Failure
	err                   *Failure

	stageActive     bool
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
	openCtx, openCancel := context.WithCancel(a.lifetime)
	rec := &receiveSessionRecord{
		id:            id,
		state:         ReceiveSessionConnecting,
		capability:    capability,
		hasCapability: true,
		connectivity:  connectivity,
		stageActive:   true,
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

	targetDir, nextBreadcrumbs, err := resolveBrowseTarget(rec, input)
	if err != nil {
		return err
	}
	rec.breadcrumbs = nextBreadcrumbs
	rec.currentDirectory = targetDir
	rec.pageIndex = input.PageIndex
	a.startBrowseLocked(rec, targetDir, input.PageIndex, input.ForceRefresh)
	return nil
}

func resolveBrowseTarget(rec *receiveSessionRecord, input *ReceiveInput) (catalog.DirectoryID, []ReceiveBreadcrumb, error) {
	breadcrumbs := append([]ReceiveBreadcrumb(nil), rec.breadcrumbs...)
	var targetDir catalog.DirectoryID
	switch {
	case input.BreadcrumbIndex != nil:
		idx := *input.BreadcrumbIndex
		if idx < 0 || idx >= len(breadcrumbs) {
			return catalog.DirectoryID{}, nil, errors.New("breadcrumb index out of range")
		}
		breadcrumbs = breadcrumbs[:idx+1]
		decoded, err := decodeDirectoryID(breadcrumbs[idx].DirectoryID)
		if err != nil {
			return catalog.DirectoryID{}, nil, err
		}
		targetDir = decoded
	case input.DirectoryID != "":
		decoded, err := decodeDirectoryID(input.DirectoryID)
		if err != nil {
			return catalog.DirectoryID{}, nil, err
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
	return targetDir, breadcrumbs, nil
}

func advanceBrowseBreadcrumbs(breadcrumbs []ReceiveBreadcrumb, directoryID, rawName string) []ReceiveBreadcrumb {
	for i, crumb := range breadcrumbs {
		if crumb.DirectoryID == directoryID {
			return breadcrumbs[:i+1]
		}
	}
	name := strings.TrimSpace(rawName)
	if name == "" {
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
	if rec.browseCancel != nil {
		rec.browseCancel()
		rec.browseCancel = nil
	}
	rec.loadingPage = false
	a.releaseReceiveSessionIfUnusedLocked(rec)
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

func (a *Application) startBrowseLocked(rec *receiveSessionRecord, dirID catalog.DirectoryID, pageIndex uint32, forceRefresh bool) {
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
	rec.loadingPage = true
	rec.pageError = nil
	handle := rec.handle
	breadcrumbs := append([]ReceiveBreadcrumb(nil), rec.breadcrumbs...)

	a.readers.Go(func() {
		defer cancel()
		page, err := handle.ListDirectoryPage(browseCtx, dirID, pageIndex, forceRefresh)
		a.mu.Lock()
		defer a.mu.Unlock()
		if rec.closed || !rec.stageActive || rec.browseSeq != seq {
			return
		}
		rec.loadingPage = false
		rec.scanDiscoveredEntries = nil
		if err != nil {
			if errors.Is(err, context.Canceled) && a.closing {
				return
			}
			rec.pageError = engineFailure("browse_failed", err)
			a.snapshotLocked()
			return
		}
		entries := projectDirectoryEntries(breadcrumbs, page.Entries)
		rec.currentDirectory = page.DirectoryID
		rec.pageIndex = page.PageIndex
		rec.hasMore = page.HasMore
		rec.omittedCount = page.OmittedCount
		rec.entries = entries
		rec.pageError = nil
		rec.singleFile = detectSingleFileShare(breadcrumbs, page, entries)
		a.snapshotLocked()
	})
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
	if snap.ScanProgress != nil {
		count := snap.ScanProgress.DiscoveredEntries
		rec.scanDiscoveredEntries = &count
	} else {
		rec.scanDiscoveredEntries = nil
	}

	switch snap.State {
	case engine.ReceiveSessionConnecting:
		rec.state = ReceiveSessionConnecting
	case engine.ReceiveSessionConnected:
		rec.state = ReceiveSessionConnected
		rec.err = nil
		if rec.stageActive && !rec.rootLoaded && !rec.syntheticRoot.IsZero() {
			rec.rootLoaded = true
			a.startBrowseLocked(rec, rec.syntheticRoot, 0, false)
			a.scheduleRetainedRefreshLocked()
		}
	case engine.ReceiveSessionReconnecting:
		rec.state = ReceiveSessionReconnecting
	case engine.ReceiveSessionStopped:
		rec.state = ReceiveSessionStopped
		rec.loadingPage = false
		if snap.Error != nil {
			rec.err = engineFailure("share_stopped", snap.Error)
		}
	case engine.ReceiveSessionFailed:
		rec.state = ReceiveSessionFailed
		rec.loadingPage = false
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
		rec.loadingPage = false
		if snap.ShareStopped {
			rec.state = ReceiveSessionStopped
		} else if snap.Error != nil && !isCancellationError(snap.Error) {
			rec.state = ReceiveSessionFailed
			rec.err = engineFailure("receive_session_failed", snap.Error)
		}
	}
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
		HasMore:      rec.hasMore,
		LoadingPage:  rec.loadingPage,
		OmittedCount: rec.omittedCount,
		PageError:    cloneFailure(rec.pageError),
		Error:        cloneFailure(rec.err),
		Breadcrumbs:  append([]ReceiveBreadcrumb(nil), rec.breadcrumbs...),
		Entries:      cloneReceiveEntries(rec.entries),
		SingleFile:   cloneReceiveEntry(rec.singleFile),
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
	if rec.scanDiscoveredEntries != nil {
		count := *rec.scanDiscoveredEntries
		view.ScanDiscoveredEntries = &count
	}
	return view
}

func (a *Application) receiveDiagnosticsSink() diagnostics.Sink {
	if a.deps.senderTrace != nil {
		return a.deps.senderTrace.captureSink()
	}
	return diagnostics.Sink{}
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
	if len(breadcrumbs) <= 1 {
		return ""
	}
	parts := make([]string, 0, len(breadcrumbs)-1)
	for _, crumb := range breadcrumbs[1:] {
		if crumb.Name != "" {
			parts = append(parts, crumb.Name)
		}
	}
	return strings.Join(parts, "/")
}

func detectSingleFileShare(breadcrumbs []ReceiveBreadcrumb, page engine.ReceiveDirectoryPage, entries []ReceiveEntryView) *ReceiveEntryView {
	if len(breadcrumbs) != 1 || page.PageIndex != 0 || page.HasMore || page.OmittedCount != 0 || len(entries) != 1 {
		return nil
	}
	if entries[0].Kind != "file" {
		return nil
	}
	return cloneReceiveEntry(&entries[0])
}

func parseConnectivityOrDefault(raw string) (engine.ConnectivityPolicy, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return engine.ConnectivityAuto, nil
	}
	return engine.ParseConnectivityPolicy(trimmed)
}

func classifyReceiveLinkError(err error) error {
	switch {
	case errors.Is(err, engine.ErrReceiveKeyRequired):
		return requestError{code: "receive_key_required", err: err}
	case errors.Is(err, engine.ErrInvalidReceiveKey):
		return requestError{code: "invalid_receive_key", err: err}
	case errors.Is(err, engine.ErrReceiveKeyMismatch):
		return requestError{code: "receive_key_mismatch", err: err}
	case errors.Is(err, engine.ErrReceiveKeyConflict):
		return requestError{code: "receive_key_conflict", err: err}
	default:
		return requestError{code: "invalid_receive_link", err: err}
	}
}

func encodeIdentity(raw []byte) string {
	return hex.EncodeToString(raw)
}

func decodeDirectoryID(raw string) (catalog.DirectoryID, error) {
	bytes, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return catalog.DirectoryID{}, errors.New("invalid directory_id hex")
	}
	return catalog.DirectoryIDFromBytes(bytes)
}

func decodeFileID(raw string) (catalog.FileID, error) {
	bytes, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return catalog.FileID{}, errors.New("invalid file_id hex")
	}
	return catalog.FileIDFromBytes(bytes)
}

func cloneFailure(value *Failure) *Failure {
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
