package desktop

import (
	"context"
	"errors"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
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
