package desktop

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestReceiveBrowseAtomicCommitAndFailedTargetRetry(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID, docsID catalog.DirectoryID
	var rootFileID, docFileID catalog.FileID
	rootID[0] = 0x10
	docsID[0] = 0x11
	rootFileID[0] = 0x20
	docFileID[0] = 0x21

	docsDirEntry, _ := catalog.NewDirectoryEntry(docsID, "docs", catalog.ModifiedTime{})
	rootFileEntry, _ := catalog.NewFileEntry(rootFileID, "notes.txt", 64, catalog.ModifiedTime{})
	docFileEntry, _ := catalog.NewFileEntry(docFileID, "guide.md", 256, catalog.ModifiedTime{})

	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{docsDirEntry, rootFileEntry}},
		docsID: {DirectoryID: docsID, Entries: []catalog.Entry{docFileEntry}},
	})

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fakeSession.markConnected(rootID)
			return fakeSession, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open failed: %+v", res.Error)
	}
	rootSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 2
	})

	// Fail the subdirectory fetch: committed breadcrumbs, directory, pageIndex, and entries MUST stay at parent.
	fakeSession.mu.Lock()
	fakeSession.pageErr = errors.New("transient directory error")
	fakeSession.mu.Unlock()

	if res := app.execute(Request{
		ID:      "2",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   rootSnap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(docsID[:]),
			Name:        "docs",
		},
	}); res.Error != nil {
		t.Fatalf("browse command rejected: %+v", res.Error)
	}
	errSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && s.ReceiveSession.PageError != nil
	})
	if len(errSnap.ReceiveSession.Breadcrumbs) != 1 || errSnap.ReceiveSession.CurrentDirectory != encodeIdentity(rootID[:]) {
		t.Fatalf("failed browse mutated committed location: crumbs=%+v current=%q", errSnap.ReceiveSession.Breadcrumbs, errSnap.ReceiveSession.CurrentDirectory)
	}
	if len(errSnap.ReceiveSession.Entries) != 2 {
		t.Fatalf("failed browse cleared parent entries: %+v", errSnap.ReceiveSession.Entries)
	}
	if !errSnap.ReceiveSession.PageError.Retryable {
		t.Fatalf("transient browse failure must be marked retryable: %+v", errSnap.ReceiveSession.PageError)
	}

	// Clear error and send retry=true: must retry the failed "docs" target, NOT reload parent!
	fakeSession.mu.Lock()
	fakeSession.pageErr = nil
	fakeSession.mu.Unlock()

	if res := app.execute(Request{
		ID:      "3",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID: errSnap.ReceiveSession.SessionID,
			Retry:     true,
		},
	}); res.Error != nil {
		t.Fatalf("retry browse rejected: %+v", res.Error)
	}
	docsSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && s.ReceiveSession.PageError == nil && len(s.ReceiveSession.Breadcrumbs) == 2
	})
	if docsSnap.ReceiveSession.CurrentDirectory != encodeIdentity(docsID[:]) {
		t.Fatalf("retry did not enter docs directory: %+v", docsSnap.ReceiveSession)
	}
	if len(docsSnap.ReceiveSession.Entries) != 1 || docsSnap.ReceiveSession.Entries[0].CanonicalPath != "docs/guide.md" {
		t.Fatalf("unexpected retried entries: %+v", docsSnap.ReceiveSession.Entries)
	}
	fakeSession.mu.Lock()
	normalRetryForce := fakeSession.forceRefreshes[len(fakeSession.forceRefreshes)-1]
	fakeSession.pageErr = errors.New("transient refresh error")
	fakeSession.mu.Unlock()
	if normalRetryForce {
		t.Fatalf("retrying a failed normal navigation should preserve forceRefresh=false")
	}

	// Failing an explicit force_refresh and retrying must preserve forceRefresh=true.
	if res := app.execute(Request{
		ID:      "4",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:    docsSnap.ReceiveSession.SessionID,
			ForceRefresh: true,
		},
	}); res.Error != nil {
		t.Fatalf("force refresh rejected: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && s.ReceiveSession.PageError != nil
	})
	fakeSession.mu.Lock()
	fakeSession.pageErr = nil
	fakeSession.mu.Unlock()
	if res := app.execute(Request{
		ID:      "5",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID: docsSnap.ReceiveSession.SessionID,
			Retry:     true,
		},
	}); res.Error != nil {
		t.Fatalf("retry refresh rejected: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && s.ReceiveSession.PageError == nil
	})
	fakeSession.mu.Lock()
	refreshRetryForce := fakeSession.forceRefreshes[len(fakeSession.forceRefreshes)-1]
	fakeSession.mu.Unlock()
	if !refreshRetryForce {
		t.Fatalf("retrying a failed explicit refresh must preserve forceRefresh=true")
	}
}

func TestReceiveSingleFolderAutoEnterPreservesCanonicalPathsAndAvoidsSingleFileMisclassification(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID, photosID catalog.DirectoryID
	var onlyFileID catalog.FileID
	rootID[0] = 0x30
	photosID[0] = 0x31
	onlyFileID[0] = 0x32

	photosEntry, _ := catalog.NewDirectoryEntry(photosID, "Photos", catalog.ModifiedTime{})
	solePhoto, _ := catalog.NewFileEntry(onlyFileID, "cover.jpg", 4096, catalog.ModifiedTime{})

	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID:   {DirectoryID: rootID, Entries: []catalog.Entry{photosEntry}},
		photosID: {DirectoryID: photosID, Entries: []catalog.Entry{solePhoto}},
	})

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fakeSession.markConnected(rootID)
			return fakeSession, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open failed: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 1
	})
	view := snap.ReceiveSession
	if view.SingleFile != nil {
		t.Fatalf("single folder containing one file must not be classified as single-file share: %+v", view.SingleFile)
	}
	if len(view.Breadcrumbs) != 1 || view.Breadcrumbs[0].Name != "Photos" || view.Breadcrumbs[0].DirectoryID != encodeIdentity(photosID[:]) {
		t.Fatalf("expected auto-entered single folder breadcrumb, got %+v", view.Breadcrumbs)
	}
	if view.Entries[0].CanonicalPath != "Photos/cover.jpg" {
		t.Fatalf("expected canonical path Photos/cover.jpg, got %q", view.Entries[0].CanonicalPath)
	}
}

func TestBuildReceiveSelectionNodesMode(t *testing.T) {
	var dirA, dirB catalog.DirectoryID
	var fileX, fileY catalog.FileID
	dirA[0] = 0x41
	dirB[0] = 0x42
	fileX[0] = 0x51
	fileY[0] = 0x52

	// Include dirA, exclude fileX inside it, include fileY elsewhere.
	only, rules, err := buildReceiveSelection(&ReceiveInput{
		SelectionMode:       receiveSelectionNodes,
		DefaultSelected:     false,
		IncludeDirectoryIDs: []string{encodeIdentity(dirA[:])},
		IncludeFileIDs:      []string{encodeIdentity(fileY[:])},
		ExcludeFileIDs:      []string{encodeIdentity(fileX[:])},
	})
	if err != nil {
		t.Fatalf("valid nodes selection failed: %v", err)
	}
	if len(only) != 0 || rules == nil || rules.Mode() != transfer.SelectionByNodeID || rules.DefaultSelected() {
		t.Fatalf("unexpected nodes rules: only=%v rules=%+v", only, rules)
	}
	if !rules.DirectorySelected(dirA, false) || rules.DirectorySelected(dirB, false) {
		t.Fatalf("unexpected directory selection decisions")
	}
	if rules.FileSelected(fileX, true) || !rules.FileSelected(fileY, false) {
		t.Fatalf("unexpected file selection decisions")
	}

	// DefaultSelected=true with exclude dirB.
	_, allMinusB, err := buildReceiveSelection(&ReceiveInput{
		SelectionMode:       receiveSelectionNodes,
		DefaultSelected:     true,
		ExcludeDirectoryIDs: []string{encodeIdentity(dirB[:])},
	})
	if err != nil {
		t.Fatalf("default_selected nodes selection failed: %v", err)
	}
	if !allMinusB.DefaultSelected() || allMinusB.DirectorySelected(dirB, true) || !allMinusB.DirectorySelected(dirA, true) {
		t.Fatalf("unexpected default_selected rules behavior")
	}

	// Empty selection (default_selected=false and no includes) must fail.
	if _, _, err := buildReceiveSelection(&ReceiveInput{
		SelectionMode:  receiveSelectionNodes,
		ExcludeFileIDs: []string{encodeIdentity(fileX[:])},
	}); err == nil {
		t.Fatalf("expected error for nodes selection with nothing selected")
	}

	// Conflicting duplicate ID across include and exclude must fail.
	if _, _, err := buildReceiveSelection(&ReceiveInput{
		SelectionMode:       receiveSelectionNodes,
		IncludeDirectoryIDs: []string{encodeIdentity(dirA[:])},
		ExcludeDirectoryIDs: []string{encodeIdentity(dirA[:])},
	}); err == nil {
		t.Fatalf("expected error for duplicate node ID in nodes selection")
	}
}

func TestReceiveBrowseLoadingScopesScanProgressToActiveTarget(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID, docsID, bgID catalog.DirectoryID
	var rootFileID, docFileID catalog.FileID
	rootID[0] = 0x60
	docsID[0] = 0x61
	bgID[0] = 0x62
	rootFileID[0] = 0x70
	docFileID[0] = 0x71

	docsDirEntry, _ := catalog.NewDirectoryEntry(docsID, "docs", catalog.ModifiedTime{})
	rootFileEntry, _ := catalog.NewFileEntry(rootFileID, "notes.txt", 64, catalog.ModifiedTime{})
	docFileEntry, _ := catalog.NewFileEntry(docFileID, "guide.md", 256, catalog.ModifiedTime{})

	docsGate := make(chan struct{})
	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{docsDirEntry, rootFileEntry}},
		docsID: {DirectoryID: docsID, Entries: []catalog.Entry{docFileEntry}},
	})
	fakeSession.pageGate = map[catalog.DirectoryID]chan struct{}{docsID: docsGate}
	fakeSession.pageStarted = make(chan catalog.DirectoryID, 4)

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fakeSession.markConnected(rootID)
			return fakeSession, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open failed: %+v", res.Error)
	}
	rootSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 2
	})

	// Idle session must ignore stale/background scan progress and never expose BrowseLoading.
	// Pair with ContentPath change so we deterministically wait for observeReceiveSession to apply it.
	fakeSession.mu.Lock()
	fakeSession.state.ContentPath = engine.ContentPathDirect
	fakeSession.state.ScanProgress = &engine.ReceiveCatalogScanProgress{
		DirectoryID:       bgID,
		DiscoveredEntries: 1,
	}
	fakeSession.signalLocked()
	fakeSession.mu.Unlock()
	idleSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.ContentPath == "direct"
	})
	if idleSnap.ReceiveSession.BrowseLoading != nil {
		t.Fatalf("idle session exposed BrowseLoading from unrelated scan progress: %+v", idleSnap.ReceiveSession.BrowseLoading)
	}

	// Start browsing docs; unrelated directory scan progress must not populate DiscoveredEntries.
	if res := app.execute(Request{
		ID:      "2",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   rootSnap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(docsID[:]),
			Name:        "docs",
		},
	}); res.Error != nil {
		t.Fatalf("receive_browse failed: %+v", res.Error)
	}
	loadingSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading != nil && s.ReceiveSession.BrowseLoading.DirectoryName == "docs"
	})
	if loadingSnap.ReceiveSession.BrowseLoading.DiscoveredEntries != nil {
		t.Fatalf("unrelated prior scan progress bled into new browse: %+v", loadingSnap.ReceiveSession.BrowseLoading)
	}

	// Matching directory scan progress updates BrowseLoading.DiscoveredEntries.
	fakeSession.emitScanProgress(docsID, 256)
	progressSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading != nil &&
			s.ReceiveSession.BrowseLoading.DiscoveredEntries != nil &&
			*s.ReceiveSession.BrowseLoading.DiscoveredEntries == 256
	})
	if progressSnap.ReceiveSession.BrowseLoading.DirectoryName != "docs" {
		t.Fatalf("unexpected loading directory name: %+v", progressSnap.ReceiveSession.BrowseLoading)
	}

	// Unblock docs fetch and verify BrowseLoading clears completely on commit.
	close(docsGate)
	doneSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Breadcrumbs) == 2
	})
	if doneSnap.ReceiveSession.BrowseLoading != nil {
		t.Fatalf("expected BrowseLoading cleared after commit, got %+v", doneSnap.ReceiveSession.BrowseLoading)
	}
}

func TestReceiveBrowseStaleAndPermanentDirectoryErrorsAreNotRetryable(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var shareID catalog.ShareInstance
	var rootID, docsID, restrictedID catalog.DirectoryID
	var attemptID catalog.ScanAttemptID
	var rootFileID catalog.FileID
	shareID[0], attemptID[0] = 1, 2
	rootID[0], docsID[0], restrictedID[0] = 0x80, 0x81, 0x82
	rootFileID[0] = 0x90

	docsEntry, _ := catalog.NewDirectoryEntry(docsID, "docs", catalog.ModifiedTime{})
	restrictedEntry, _ := catalog.NewDirectoryEntry(restrictedID, "private", catalog.ModifiedTime{})
	fileEntry, _ := catalog.NewFileEntry(rootFileID, "notes.txt", 64, catalog.ModifiedTime{})

	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{docsEntry, restrictedEntry, fileEntry}},
	})
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fakeSession.markConnected(rootID)
			return fakeSession, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open failed: %+v", res.Error)
	}
	rootSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && len(s.ReceiveSession.Entries) == 3
	})

	staleFault, _ := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale)
	staleWire, _ := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: shareID, DirectoryID: docsID, AttemptID: attemptID,
		Code: catalogflow.DirectoryCodeStale, Retryable: false,
	})
	fakeSession.mu.Lock()
	fakeSession.pageErr = transferfault.Wrap(staleFault, staleWire)
	fakeSession.mu.Unlock()

	if res := app.execute(Request{
		ID:      "2",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   rootSnap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(docsID[:]),
			Name:        "docs",
		},
	}); res.Error != nil {
		t.Fatalf("receive_browse failed: %+v", res.Error)
	}
	staleSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && s.ReceiveSession.PageError != nil
	})
	if staleSnap.ReceiveSession.PageError.Retryable {
		t.Fatalf("stale directory browse must not be retryable: %+v", staleSnap.ReceiveSession.PageError)
	}
	if staleSnap.ReceiveSession.PageError.Failure.EngineCode != "source_changed" {
		t.Fatalf("stale directory engine_code = %q, want source_changed", staleSnap.ReceiveSession.PageError.Failure.EngineCode)
	}
	if len(staleSnap.ReceiveSession.Entries) != 3 {
		t.Fatalf("parent entries must remain intact on subfolder stale error: %+v", staleSnap.ReceiveSession.Entries)
	}

	// Retry command against a non-retryable browse failure must be rejected without issuing another fetch.
	fakeSession.mu.Lock()
	fetchesBeforeRetry := len(fakeSession.forceRefreshes)
	fakeSession.mu.Unlock()
	retryRes := app.execute(Request{
		ID:      "3",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID: rootSnap.ReceiveSession.SessionID,
			Retry:     true,
		},
	})
	if retryRes.Error == nil || retryRes.Error.Code != "browse_not_retryable" {
		t.Fatalf("expected browse_not_retryable rejection, got %+v", retryRes.Error)
	}
	fakeSession.mu.Lock()
	fetchesAfterRetry := len(fakeSession.forceRefreshes)
	fakeSession.mu.Unlock()
	if fetchesAfterRetry != fetchesBeforeRetry {
		t.Fatalf("rejected non-retryable browse issued %d extra fetches", fetchesAfterRetry-fetchesBeforeRetry)
	}

	// Dismissing the inline banner clears page_error while preserving the parent directory view.
	dismissRes := app.execute(Request{
		ID:      "4",
		Command: "receive_dismiss_page_error",
		Receive: &ReceiveInput{SessionID: rootSnap.ReceiveSession.SessionID},
	})
	if dismissRes.Error != nil || dismissRes.Snapshot == nil || dismissRes.Snapshot.ReceiveSession == nil {
		t.Fatalf("receive_dismiss_page_error failed: %+v", dismissRes)
	}
	if dismissRes.Snapshot.ReceiveSession.PageError != nil {
		t.Fatalf("expected page_error cleared on dismiss, got %+v", dismissRes.Snapshot.ReceiveSession.PageError)
	}
	if len(dismissRes.Snapshot.ReceiveSession.Entries) != 3 {
		t.Fatalf("dismissing page_error altered parent entries: %+v", dismissRes.Snapshot.ReceiveSession.Entries)
	}

	// Retryable TransientIO preserves Retryable=true and RetryAfterMs.
	unavailFault, _ := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogUnavailable)
	transientWire, _ := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: shareID, DirectoryID: restrictedID, AttemptID: attemptID,
		Code: catalogflow.DirectoryCodeTransientIO, Retryable: true, RetryAfter: 1500 * time.Millisecond,
	})
	fakeSession.mu.Lock()
	fakeSession.pageErr = transferfault.Wrap(unavailFault, transientWire)
	fakeSession.mu.Unlock()
	if res := app.execute(Request{
		ID:      "5",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   rootSnap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(restrictedID[:]),
			Name:        "private",
		},
	}); res.Error != nil {
		t.Fatalf("receive_browse transient failed: %+v", res.Error)
	}
	transientSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && s.ReceiveSession.PageError != nil
	})
	if !transientSnap.ReceiveSession.PageError.Retryable || transientSnap.ReceiveSession.PageError.Failure.RetryAfterMs != 1500 {
		t.Fatalf("expected retryable page error with 1500ms retry_after, got %+v", transientSnap.ReceiveSession.PageError)
	}
}

func TestReceiveSingleFolderAutoEnterStaleRootIsNotRetryable(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var shareID catalog.ShareInstance
	var rootID, photosID catalog.DirectoryID
	var attemptID catalog.ScanAttemptID
	shareID[0], attemptID[0] = 3, 4
	rootID[0], photosID[0] = 0xa0, 0xa1

	photosEntry, _ := catalog.NewDirectoryEntry(photosID, "Photos", catalog.ModifiedTime{})
	staleFault, _ := transferfault.NewCatalog(transferfault.ScopeDirectoryLocal, transferfault.CatalogDirectoryStale)
	staleWire, _ := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: shareID, DirectoryID: photosID, AttemptID: attemptID,
		Code: catalogflow.DirectoryCodeStale, Retryable: false,
	})

	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{photosEntry}},
	})
	fakeSession.pageErrByDir = map[catalog.DirectoryID]error{
		photosID: transferfault.Wrap(staleFault, staleWire),
	}

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fakeSession.markConnected(rootID)
			return fakeSession, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open failed: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && s.ReceiveSession.PageError != nil
	})
	if len(snap.ReceiveSession.Entries) != 0 || len(snap.ReceiveSession.Breadcrumbs) != 1 || snap.ReceiveSession.Breadcrumbs[0].Name != "Photos" {
		t.Fatalf("unexpected auto-entered stale root state: %+v", snap.ReceiveSession)
	}
	if snap.ReceiveSession.PageError.Retryable || snap.ReceiveSession.PageError.Failure.EngineCode != "source_changed" {
		t.Fatalf("expected non-retryable source_changed root page_error, got %+v", snap.ReceiveSession.PageError)
	}
}

func TestReceiveBrowseWhitespaceFolderPreservesCanonicalPathAndUsesDisplayFallback(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID, blankID, siblingID, nestedBlankID, unknownID catalog.DirectoryID
	var blankChildID, siblingChildID, nestedLeafID catalog.FileID
	rootID[0] = 0xb0
	// Choose a deterministic ID prefix ("deadbeef") that collides with a sibling folder name.
	blankID[0], blankID[1], blankID[2], blankID[3] = 0xde, 0xad, 0xbe, 0xef
	siblingID[0] = 0xb1
	nestedBlankID[0], nestedBlankID[1], nestedBlankID[2], nestedBlankID[3] = 0xca, 0xfe, 0xba, 0xbe
	unknownID[0] = 0xb9
	blankChildID[0] = 0xc1
	siblingChildID[0] = 0xc2
	nestedLeafID[0] = 0xc3

	blankName := "   "
	nestedBlankName := "\u3000"
	blankPrefix := encodeIdentity(blankID[:])[:breadcrumbFallbackIDPrefixLen]

	blankDirEntry, err := catalog.NewDirectoryEntry(blankID, blankName, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("whitespace directory entry rejected: %v", err)
	}
	siblingDirEntry, _ := catalog.NewDirectoryEntry(siblingID, blankPrefix, catalog.ModifiedTime{})
	nestedDirEntry, err := catalog.NewDirectoryEntry(nestedBlankID, nestedBlankName, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("fullwidth-space directory entry rejected: %v", err)
	}
	blankChildEntry, _ := catalog.NewFileEntry(blankChildID, "report.pdf", 512, catalog.ModifiedTime{})
	siblingChildEntry, _ := catalog.NewFileEntry(siblingChildID, "report.pdf", 128, catalog.ModifiedTime{})
	nestedLeafEntry, _ := catalog.NewFileEntry(nestedLeafID, "leaf.txt", 32, catalog.ModifiedTime{})

	blankGate := make(chan struct{})
	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID:        {DirectoryID: rootID, Entries: []catalog.Entry{blankDirEntry, siblingDirEntry}},
		blankID:       {DirectoryID: blankID, Entries: []catalog.Entry{nestedDirEntry, blankChildEntry}},
		siblingID:     {DirectoryID: siblingID, Entries: []catalog.Entry{siblingChildEntry}},
		nestedBlankID: {DirectoryID: nestedBlankID, Entries: []catalog.Entry{nestedLeafEntry}},
	})
	fakeSession.pageGate = map[catalog.DirectoryID]chan struct{}{blankID: blankGate}

	downloadOnlyCh := make(chan []string, 2)
	app := newApplication("sess-blank-folder", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fakeSession.markConnected(rootID)
			return fakeSession, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			downloadOnlyCh <- append([]string(nil), req.Only...)
			task := newFakeReceiveTask(engine.TaskID("dl-blank"), req.Destination)
			task.finish(engine.TaskResult[engine.ReceiveResult]{
				Outcome: engine.OutcomeSuccess,
				Value:   engine.ReceiveResult{Destination: req.Destination},
			})
			return task, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open failed: %+v", res.Error)
	}
	rootSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 2
	})

	// Enter the whitespace-only folder: loading view uses the short ID prefix for
	// display while the committed breadcrumb preserves the exact catalog name.
	if res := app.execute(Request{
		ID:      "2",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   rootSnap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(blankID[:]),
			Name:        blankName,
		},
	}); res.Error != nil {
		t.Fatalf("browse blank folder failed: %+v", res.Error)
	}
	loadingSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading != nil
	})
	if loadingSnap.ReceiveSession.BrowseLoading.DirectoryName != blankPrefix {
		t.Fatalf("loading directory_name = %q, want display fallback %q", loadingSnap.ReceiveSession.BrowseLoading.DirectoryName, blankPrefix)
	}
	close(blankGate)

	blankSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Breadcrumbs) == 2
	})
	if got := blankSnap.ReceiveSession.Breadcrumbs[1].Name; got != blankName {
		t.Fatalf("breadcrumb name = %q, want exact catalog component %q", got, blankName)
	}
	var reportEntry ReceiveEntryView
	for _, entry := range blankSnap.ReceiveSession.Entries {
		if entry.Name == "report.pdf" {
			reportEntry = entry
		}
	}
	wantReportPath := blankName + "/report.pdf"
	if reportEntry.CanonicalPath != wantReportPath {
		t.Fatalf("child canonical_path = %q, want %q", reportEntry.CanonicalPath, wantReportPath)
	}

	// Quick download of the visible child must target "   /report.pdf", never "deadbeef/report.pdf".
	if res := app.execute(Request{
		ID:          "3",
		Command:     "receive_download",
		OperationID: "quick-blank-child",
		Receive: &ReceiveInput{
			SessionID:     blankSnap.ReceiveSession.SessionID,
			Destination:   t.TempDir(),
			SelectionMode: receiveSelectionPaths,
			Paths:         []string{reportEntry.CanonicalPath},
			DisplayName:   reportEntry.Name,
			DisplayKind:   "file",
		},
	}); res.Error != nil {
		t.Fatalf("quick download of whitespace folder child failed: %+v", res.Error)
	}
	select {
	case gotOnly := <-downloadOnlyCh:
		if len(gotOnly) != 1 || gotOnly[0] != wantReportPath {
			t.Fatalf("startReceive only = %q, want [%q]", gotOnly, wantReportPath)
		}
		rules, err := transfer.NewPathSelectionRules(gotOnly)
		if err != nil {
			t.Fatalf("path selection rules rejected %q: %v", gotOnly, err)
		}
		if !rules.FileSelectedAt(blankChildID, wantReportPath, false) {
			t.Fatalf("path selection did not match real child path %q", wantReportPath)
		}
		if rules.FileSelectedAt(siblingChildID, blankPrefix+"/report.pdf", false) {
			t.Fatalf("path selection collided with sibling folder named %q", blankPrefix)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startReceive")
	}

	// Entering a visible nested fullwidth-space folder resolves the authoritative
	// catalog name from committed entries even if the caller omits Name.
	if res := app.execute(Request{
		ID:      "4",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   blankSnap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(nestedBlankID[:]),
		},
	}); res.Error != nil {
		t.Fatalf("browse nested blank folder failed: %+v", res.Error)
	}
	nestedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Breadcrumbs) == 3
	})
	if nestedSnap.ReceiveSession.Breadcrumbs[2].Name != nestedBlankName {
		t.Fatalf("nested breadcrumb name = %q, want %q", nestedSnap.ReceiveSession.Breadcrumbs[2].Name, nestedBlankName)
	}
	wantLeafPath := blankName + "/" + nestedBlankName + "/leaf.txt"
	if len(nestedSnap.ReceiveSession.Entries) != 1 || nestedSnap.ReceiveSession.Entries[0].CanonicalPath != wantLeafPath {
		t.Fatalf("nested entries = %+v, want canonical path %q", nestedSnap.ReceiveSession.Entries, wantLeafPath)
	}

	// Unknown directory navigation without a valid catalog name must fail rather
	// than fabricating an ID prefix as a path segment.
	invalidRes := app.execute(Request{
		ID:      "5",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   nestedSnap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(unknownID[:]),
		},
	})
	if invalidRes.Error == nil || invalidRes.Error.Code != "invalid_browse_name" {
		t.Fatalf("expected invalid_browse_name rejection for unknown dir without name, got %+v", invalidRes.Error)
	}
}

func TestReceiveSingleFolderAutoEnterWhitespaceUsesDisplayFallbackForMeta(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID, blankID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0xd0
	blankID[0], blankID[1], blankID[2], blankID[3] = 0x12, 0x34, 0x56, 0x78
	fileID[0] = 0xd2

	blankDirEntry, _ := catalog.NewDirectoryEntry(blankID, " ", catalog.ModifiedTime{})
	soleFile, _ := catalog.NewFileEntry(fileID, "cover.jpg", 64, catalog.ModifiedTime{})
	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID:  {DirectoryID: rootID, Entries: []catalog.Entry{blankDirEntry}},
		blankID: {DirectoryID: blankID, Entries: []catalog.Entry{soleFile}},
	})

	app := newApplication("sess-auto-blank", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			fakeSession.markConnected(rootID)
			return fakeSession, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open failed: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 1
	})
	if len(snap.ReceiveSession.Breadcrumbs) != 1 || snap.ReceiveSession.Breadcrumbs[0].Name != " " {
		t.Fatalf("auto-entered breadcrumb = %+v, want exact whitespace name", snap.ReceiveSession.Breadcrumbs)
	}
	if snap.ReceiveSession.Entries[0].CanonicalPath != " /cover.jpg" {
		t.Fatalf("auto-entered child canonical_path = %q, want %q", snap.ReceiveSession.Entries[0].CanonicalPath, " /cover.jpg")
	}
	displayName, _ := resolveReceiveDisplayMeta(&ReceiveInput{}, &receiveSessionRecord{
		breadcrumbs: snap.ReceiveSession.Breadcrumbs,
	}, nil)
	if displayName != "12345678" {
		t.Fatalf("resolveReceiveDisplayMeta display name = %q, want %q", displayName, "12345678")
	}
}
