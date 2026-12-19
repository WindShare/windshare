package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestReceiveDownloadDeduplicatesRunningAndPausedTransfers(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0x71
	fileID[0] = 0x72
	fileEntry, err := catalog.NewFileEntry(fileID, "report.pdf", 8_192, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry: %v", err)
	}
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{fileEntry}},
	})
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xC1

	var (
		mu       sync.Mutex
		requests []engine.ReceiveRequest
		attached []receiveSessionHandle
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, sess receiveSessionHandle) (receiveTaskHandle, error) {
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "report.pdf"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opID,
						Destination: filepath.Join(destRoot, "report.pdf"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
			}
			mu.Lock()
			requests = append(requests, req)
			attached = append(attached, sess)
			mu.Unlock()
			task.updateProgress(8_192, 2_048, 2_048, 1_024, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL, Connectivity: "auto"}}); res.Error != nil {
		t.Fatalf("receive_open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	if res := app.execute(Request{
		ID: "2", Command: "receive_download", OperationID: "dl-1",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"report.pdf"}},
	}); res.Error != nil || res.DownloadTransferID != "dl-1" {
		t.Fatalf("first download: owner=%q error=%+v", res.DownloadTransferID, res.Error)
	}
	activeSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	firstAttempt := activeSnap.Receives[0].Attempt
	if firstAttempt == 0 {
		t.Fatal("live transfer is missing its attempt")
	}
	if activeSnap.Receives[0].TargetPath != "report.pdf" {
		t.Fatalf("expected target_path report.pdf, got %q", activeSnap.Receives[0].TargetPath)
	}

	// Triggering the same download while already running must be idempotent.
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-dup",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"report.pdf"}},
	}); res.Error != nil || res.DownloadTransferID != "dl-1" {
		t.Fatalf("duplicate running download should be idempotent, got owner=%q error=%+v", res.DownloadTransferID, res.Error)
	}
	mu.Lock()
	runningCount := len(requests)
	mu.Unlock()
	if got := app.snapshot().Receives[0].Attempt; got != firstAttempt {
		t.Fatalf("joining the running download changed attempt from %d to %d", firstAttempt, got)
	}
	if runningCount != 1 || len(app.snapshot().Receives) != 1 {
		t.Fatalf("duplicate running trigger spawned extra task: requests=%d receives=%d", runningCount, len(app.snapshot().Receives))
	}

	// Pause, then trigger receive_download again with relay-only: must resume dl-1 in place.
	if res := app.execute(Request{ID: "4", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("pause: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused && s.Receives[0].CanResume
	})
	if res := app.execute(Request{
		ID: "5", Command: "receive_download", OperationID: "dl-2",
		Receive: &ReceiveInput{
			SessionID: sid, Destination: destRoot, SelectionMode: "paths",
			Paths: []string{"report.pdf"}, Connectivity: "relay-only",
		},
	}); res.Error != nil || res.DownloadTransferID != "dl-1" {
		t.Fatalf("re-download paused target: owner=%q error=%+v", res.DownloadTransferID, res.Error)
	}
	resumedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) == 2 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	if got := resumedSnap.Receives[0].Attempt; got != firstAttempt+1 {
		t.Fatalf("resuming should advance the attempt once, got %d after %d", got, firstAttempt)
	}
	if resumedSnap.Receives[0].OperationID != "dl-1" {
		t.Fatalf("expected in-place resume of dl-1, got %q", resumedSnap.Receives[0].OperationID)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests[1].Admission != engine.ReceiveResumeExisting || requests[1].OperationID != opID ||
		requests[1].Connectivity != engine.ConnectivityRelayOnly || attached[1] != nil {
		t.Fatalf("unexpected resumed request: %+v attached=%v", requests[1], attached[1] != nil)
	}
}

func TestReceiveDownloadDuringPausingRestartsOnSettle(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x73
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xC2

	releasePause := make(chan struct{})
	var (
		mu       sync.Mutex
		requests []engine.ReceiveRequest
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			requests = append(requests, req)
			attempt := len(requests)
			mu.Unlock()
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "bundle"))
			finishCancel := func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opID,
						Destination: filepath.Join(destRoot, "bundle"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
			}
			if attempt == 1 {
				task.onCancel = func(ft *fakeReceiveTask) {
					go func() {
						<-releasePause
						finishCancel(ft)
					}()
				}
			} else {
				task.onCancel = finishCancel
			}
			task.updateProgress(10_000, 1_000, 1_000, 500, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	if res := app.execute(Request{
		ID: "2", Command: "receive_download", OperationID: "dl-1",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("start: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})

	if res := app.execute(Request{ID: "3", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("pause: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPausing
	})

	// Request the same download again while Pausing: must queue restart on settle.
	if res := app.execute(Request{
		ID: "4", Command: "receive_download", OperationID: "dl-2",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "all", Connectivity: "relay-only"},
	}); res.Error != nil {
		t.Fatalf("redownload during pausing: %+v", res.Error)
	}
	close(releasePause)

	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) == 2 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	mu.Lock()
	defer mu.Unlock()
	if requests[1].Connectivity != engine.ConnectivityRelayOnly || requests[1].Admission != engine.ReceiveResumeExisting {
		t.Fatalf("unexpected restart after pause: %+v", requests[1])
	}
}

func TestReceiveOperationSnapshotReclaimsSupersededRecord(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var sharedOpID receivecontract.OperationID
	sharedOpID[0] = 0xC3

	var (
		mu    sync.Mutex
		count int
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			count++
			attempt := count
			mu.Unlock()
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "archive.zip"))
			task.mu.Lock()
			task.state.Operation = sharedOpID
			task.mu.Unlock()
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   sharedOpID,
						Destination: filepath.Join(destRoot, "archive.zip"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
			}
			_ = attempt
			task.updateProgress(10_000, 3_000, 3_000, 1_000, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// Start dl-1 by raw URL (shareInstance unknown upfront) and pause it.
	if res := app.execute(Request{
		ID: "1", Command: "receive_download", OperationID: "dl-1",
		Receive: &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("dl-1 start: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	if res := app.execute(Request{ID: "2", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("dl-1 pause: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})

	// Start dl-2 by raw URL: engine reopens sharedOpID, so dl-1 MUST be evicted.
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-2",
		Receive: &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("dl-2 start: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-2" && s.Receives[0].State == ReceiveTransferDownloading
	})
	if snap.Receives[0].ReceiveOperationID != encodeIdentity(sharedOpID[:]) {
		t.Fatalf("unexpected operation id: %+v", snap.Receives[0])
	}
}

func TestReceiveDownloadPromotesMatchingRetainedOperation(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x74
	var shareInst catalog.ShareInstance
	shareInst[0] = rootID[0]
	var retainedOpID receivecontract.OperationID
	retainedOpID[0] = 0xC4

	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()
	rules, err := transfer.NewPathSelectionRules([]string{"album/photo.jpg"})
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu     sync.Mutex
		gotReq engine.ReceiveRequest
		starts int
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{
				Operations: []recovery.Operation{{
					ID:    retainedOpID,
					State: recovery.OperationResumable,
					Retained: &recovery.RetainedMetadata{
						ShareInstance:   shareInst,
						DestinationName: "photo.jpg",
						EntryKind:       recovery.OperationKindFile,
						Selection:       &rules,
						StagedBytes:     4_096,
					},
				}},
			}, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			gotReq = req
			starts++
			mu.Unlock()
			task := newFakeReceiveTask(engine.TaskID("rx-ret"), filepath.Join(destRoot, "photo.jpg"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   retainedOpID,
						Destination: filepath.Join(destRoot, "photo.jpg"),
					},
				})
			}
			task.updateProgress(8_192, 4_096, 4_096, 1_024, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	readySnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded &&
			len(s.Receives) == 1 && s.Receives[0].Retained && s.Receives[0].CanResume
	})
	if readySnap.Receives[0].TargetPath != "album/photo.jpg" {
		t.Fatalf("retained view missing target_path: %+v", readySnap.Receives[0])
	}

	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-1",
		Receive: &ReceiveInput{
			SessionID: readySnap.ReceiveSession.SessionID, Destination: destRoot,
			SelectionMode: "paths", Paths: []string{"album/photo.jpg"},
		},
	}); res.Error != nil || res.DownloadTransferID != retainedViewID(destRoot, retainedOpID) {
		t.Fatalf("download matching retained target: owner=%q error=%+v", res.DownloadTransferID, res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && !s.Receives[0].Retained && s.Receives[0].State == ReceiveTransferDownloading
	})
	if snap.Receives[0].OperationID != retainedViewID(destRoot, retainedOpID) || snap.Receives[0].TargetPath != "album/photo.jpg" {
		t.Fatalf("expected promoted retained transfer, got %+v", snap.Receives[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if starts != 1 || gotReq.Admission != engine.ReceiveResumeExisting || gotReq.OperationID != retainedOpID {
		t.Fatalf("unexpected start request: starts=%d req=%+v", starts, gotReq)
	}
}

func TestReceiveBrowseRejectedAndPageErrorClearedWhenShareStopped(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID, subID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0x75
	subID[0] = 0x76
	fileID[0] = 0x77
	subEntry, _ := catalog.NewDirectoryEntry(subID, "docs", catalog.ModifiedTime{})
	fileEntry, _ := catalog.NewFileEntry(fileID, "readme.txt", 128, catalog.ModifiedTime{})
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{subEntry, fileEntry}},
	})

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	rootSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && len(s.ReceiveSession.Entries) == 2
	})

	// Trigger a browse error first so pageError is populated.
	session.mu.Lock()
	session.pageErr = errors.New("temporary failure")
	session.mu.Unlock()
	if res := app.execute(Request{
		ID: "2", Command: "receive_browse",
		Receive: &ReceiveInput{SessionID: rootSnap.ReceiveSession.SessionID, DirectoryID: encodeIdentity(subID[:]), Name: "docs"},
	}); res.Error != nil {
		t.Fatalf("browse command: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.PageError != nil
	})

	// Sender stops sharing: stale pageError clears and further browse commands are rejected.
	session.mu.Lock()
	session.state.State = engine.ReceiveSessionStopped
	session.signalLocked()
	session.mu.Unlock()
	stoppedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionStopped
	})
	if stoppedSnap.ReceiveSession.PageError != nil {
		t.Fatalf("expected stale pageError cleared on stop, got %+v", stoppedSnap.ReceiveSession.PageError)
	}

	callsBefore := session.pageCalls.Load()
	if res := app.execute(Request{
		ID: "3", Command: "receive_browse",
		Receive: &ReceiveInput{SessionID: stoppedSnap.ReceiveSession.SessionID, DirectoryID: encodeIdentity(subID[:]), Name: "docs"},
	}); res.Error == nil {
		t.Fatalf("expected receive_browse on stopped session to be rejected")
	}
	if session.pageCalls.Load() != callsBefore {
		t.Fatalf("stopped session should not invoke ListDirectoryPage")
	}
}

func TestShareStoppedPropagatesToPausedRetainedAndSettlingTransfers(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x78
	var shareInst catalog.ShareInstance
	shareInst[0] = rootID[0]
	var otherInst catalog.ShareInstance
	otherInst[0] = 0x99

	var pausedOpID, settlingOpID, retainedOpID, otherRetainedOpID receivecontract.OperationID
	pausedOpID[0] = 0xD1
	settlingOpID[0] = 0xD2
	retainedOpID[0] = 0xD3
	otherRetainedOpID[0] = 0xD4

	fileA, _ := catalog.NewFileEntry(catalog.FileID{0x11}, "a.bin", 4_096, catalog.ModifiedTime{})
	fileB, _ := catalog.NewFileEntry(catalog.FileID{0x12}, "b.bin", 4_096, catalog.ModifiedTime{})
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{fileA, fileB}},
	})
	destRoot := t.TempDir()
	retainedRules, _ := transfer.NewPathSelectionRules([]string{"retained.bin"})
	otherRules, _ := transfer.NewPathSelectionRules([]string{"other.bin"})

	releaseSettlingPause := make(chan struct{})
	var (
		mu     sync.Mutex
		starts int
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{
				Operations: []recovery.Operation{
					{
						ID:    retainedOpID,
						State: recovery.OperationResumable,
						Retained: &recovery.RetainedMetadata{
							ShareInstance:   shareInst,
							DestinationName: "retained.bin",
							EntryKind:       recovery.OperationKindFile,
							Selection:       &retainedRules,
							StagedBytes:     2_048,
						},
					},
					{
						ID:    otherRetainedOpID,
						State: recovery.OperationResumable,
						Retained: &recovery.RetainedMetadata{
							ShareInstance:   otherInst,
							DestinationName: "other.bin",
							EntryKind:       recovery.OperationKindFile,
							Selection:       &otherRules,
							StagedBytes:     1_024,
						},
					},
				},
			}, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			starts++
			n := starts
			mu.Unlock()
			name := "a.bin"
			opID := pausedOpID
			if len(req.Only) == 1 {
				name = req.Only[0]
			}
			if n == 2 {
				opID = settlingOpID
			}
			task := newFakeReceiveTask(engine.TaskID("rx-"+name), filepath.Join(destRoot, name))
			task.mu.Lock()
			task.state.Operation = opID
			task.mu.Unlock()
			finishCancelled := func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opID,
						Destination: filepath.Join(destRoot, name),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
			}
			if n == 2 {
				task.onCancel = func(ft *fakeReceiveTask) {
					go func() {
						<-releaseSettlingPause
						finishCancelled(ft)
					}()
				}
			} else {
				task.onCancel = finishCancelled
			}
			task.updateProgress(4_096, 1_024, 1_024, 512, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && len(s.Receives) == 2
	})
	sid := openSnap.ReceiveSession.SessionID

	// Start dl-a and pause it completely.
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-a",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"a.bin"}},
	}); res.Error != nil {
		t.Fatalf("dl-a: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-a" && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})
	if res := app.execute(Request{ID: "4", Command: "receive_pause", OperationID: "dl-a"}); res.Error != nil {
		t.Fatalf("pause dl-a: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-a" && r.State == ReceiveTransferPaused && r.CanResume {
				return true
			}
		}
		return false
	})

	// Start dl-b and hold it mid-Pausing while the share stops.
	if res := app.execute(Request{
		ID: "5", Command: "receive_download", OperationID: "dl-b",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"b.bin"}},
	}); res.Error != nil {
		t.Fatalf("dl-b: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-b" && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})
	if res := app.execute(Request{ID: "6", Command: "receive_pause", OperationID: "dl-b"}); res.Error != nil {
		t.Fatalf("pause dl-b: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-b" && r.State == ReceiveTransferPausing {
				return true
			}
		}
		return false
	})

	// Sender stops the share.
	session.mu.Lock()
	session.state.Stop = engine.ReceiveStopEvidence{Source: engine.ReceiveShareStopSender, Instance: shareInst}
	session.state.State = engine.ReceiveSessionStopped
	session.signalLocked()
	session.mu.Unlock()

	stoppedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		if s.ReceiveSession == nil || s.ReceiveSession.State != ReceiveSessionStopped {
			return false
		}
		for _, r := range s.Receives {
			if r.OperationID == "dl-a" && r.Continuation == ReceiveContinuationShareStopped {
				return true
			}
		}
		return false
	})
	findView := func(snap Snapshot, id string) ReceiveView {
		t.Helper()
		for _, r := range snap.Receives {
			if r.OperationID == id {
				return r
			}
		}
		t.Fatalf("receive view %q not found in %+v", id, snap.Receives)
		return ReceiveView{}
	}

	dlA := findView(stoppedSnap, "dl-a")
	if dlA.State != ReceiveTransferFailed || dlA.Continuation != ReceiveContinuationShareStopped || dlA.CanResume || dlA.CanRedownload || !dlA.CanDiscard || dlA.RestartReusableBytes != 0 {
		t.Fatalf("paused transfer should lock on share stop: %+v", dlA)
	}
	retSame := findView(stoppedSnap, retainedViewID(destRoot, retainedOpID))
	if retSame.State != ReceiveTransferFailed || retSame.Continuation != ReceiveContinuationShareStopped || retSame.CanResume || !retSame.CanDiscard || retSame.RestartReusableBytes != 0 {
		t.Fatalf("retained transfer for stopped share should stay share_stopped: %+v", retSame)
	}
	retOther := findView(stoppedSnap, retainedViewID(destRoot, otherRetainedOpID))
	if retOther.Continuation != ReceiveContinuationReopenNeeded {
		t.Fatalf("unrelated retained transfer must stay untouched: %+v", retOther)
	}

	// Release dl-b's pause settlement: even though its cancel result lacks ShareStopped,
	// it must consult ShareInstance authority and settle non-retryable without remaining Paused.
	close(releaseSettlingPause)
	settledSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-b" && r.State == ReceiveTransferFailed {
				return true
			}
		}
		return false
	})
	dlB := findView(settledSnap, "dl-b")
	if dlB.State != ReceiveTransferFailed || dlB.Continuation != ReceiveContinuationShareStopped || dlB.CanResume || dlB.CanRedownload || dlB.RestartReusableBytes != 0 {
		t.Fatalf("transfer settling after share stop must stay non-retryable: %+v", dlB)
	}

	// Rescanning retained checkpoints on disk must not regress ShareStopped back to ReopenNeeded.
	if res := app.execute(Request{ID: "7", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("rescan retained: %+v", res.Error)
	}
	rescanSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == retainedViewID(destRoot, retainedOpID) {
				return r.Continuation == ReceiveContinuationShareStopped
			}
		}
		return false
	})
	if rescanRet := findView(rescanSnap, retainedViewID(destRoot, retainedOpID)); rescanRet.Continuation != ReceiveContinuationShareStopped {
		t.Fatalf("disk rescan regressed stopped retained record: %+v", rescanRet)
	}

	// Resume, redownload, retained promote, and new download all return share_stopped.
	for _, req := range []Request{
		{ID: "8", Command: "receive_resume", OperationID: "dl-a"},
		{ID: "9", Command: "receive_redownload", OperationID: "dl-a"},
		{ID: "10", Command: "receive_resume", OperationID: retainedViewID(destRoot, retainedOpID)},
		{ID: "11", Command: "receive_download", OperationID: "dl-c", Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"a.bin"}}},
	} {
		res := app.execute(req)
		if res.Error == nil || res.Error.Code != "share_stopped" {
			t.Fatalf("command %s expected share_stopped error, got %+v", req.Command, res.Error)
		}
	}
}

func TestTransferShareStoppedSettlementPropagatesToSiblingPausedAndRetained(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x79
	var shareInst catalog.ShareInstance
	shareInst[0] = rootID[0]
	var opA, opB, retID receivecontract.OperationID
	opA[0], opB[0], retID[0] = 0xE1, 0xE2, 0xE3

	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()
	retRules, _ := transfer.NewPathSelectionRules([]string{"ret.bin"})

	var taskB *fakeReceiveTask
	var mu sync.Mutex
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{
				Operations: []recovery.Operation{{
					ID:    retID,
					State: recovery.OperationResumable,
					Retained: &recovery.RetainedMetadata{
						ShareInstance:   shareInst,
						DestinationName: "ret.bin",
						EntryKind:       recovery.OperationKindFile,
						Selection:       &retRules,
						StagedBytes:     512,
					},
				}},
			}, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			name := req.Only[0]
			task := newFakeReceiveTask(engine.TaskID("rx-"+name), filepath.Join(destRoot, name))
			if name == "a.bin" {
				task.mu.Lock()
				task.state.Operation = opA
				task.mu.Unlock()
				task.onCancel = func(ft *fakeReceiveTask) {
					ft.finish(engine.TaskResult[engine.ReceiveResult]{
						Outcome: engine.OutcomeCancelled,
						Value: engine.ReceiveResult{
							Operation:   opA,
							Destination: filepath.Join(destRoot, name),
							Recovery: engine.ReceiveRecoveryOutcome{
								Retention: engine.ReceiveRetentionCheckpoints,
								Reason:    engine.ReceiveRecoveryTransferFailure,
							},
						},
					})
				}
			} else {
				task.mu.Lock()
				task.state.Operation = opB
				task.mu.Unlock()
				mu.Lock()
				taskB = task
				mu.Unlock()
			}
			task.updateProgress(2_048, 512, 512, 256, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	_ = app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}})
	_ = app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}})
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && len(s.Receives) == 1
	})
	sid := openSnap.ReceiveSession.SessionID

	_ = app.execute(Request{ID: "3", Command: "receive_download", OperationID: "dl-a", Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"a.bin"}}})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-a" && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})
	_ = app.execute(Request{ID: "4", Command: "receive_pause", OperationID: "dl-a"})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-a" && r.State == ReceiveTransferPaused && r.CanResume {
				return true
			}
		}
		return false
	})

	_ = app.execute(Request{ID: "5", Command: "receive_download", OperationID: "dl-b", Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"b.bin"}}})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-b" && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})

	mu.Lock()
	b := taskB
	mu.Unlock()
	b.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("sender stopped"),
		Value: engine.ReceiveResult{
			Operation:     opB,
			ShareInstance: shareInst,
			Destination:   filepath.Join(destRoot, "b.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionDiscarded,
				Reason:    engine.ReceiveRecoveryTransferFailure,
				ShareStop: engine.ReceiveShareStopSender,
			},
		},
	})

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		var aStopped, retStopped bool
		for _, r := range s.Receives {
			if r.OperationID == "dl-a" && r.Continuation == ReceiveContinuationShareStopped && !r.CanResume && !r.CanRedownload {
				aStopped = true
			}
			if r.OperationID == retainedViewID(destRoot, retID) && r.Continuation == ReceiveContinuationShareStopped && !r.CanResume {
				retStopped = true
			}
		}
		return aStopped && retStopped
	})
	if len(snap.Receives) != 3 {
		t.Fatalf("expected 3 receives, got %d", len(snap.Receives))
	}
}

func TestReceiveDownloadAllowsFreshAttemptAfterAutoRetiredSourceChanged(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID, dirID catalog.DirectoryID
	rootID[0], dirID[0] = 0x7A, 0x7B
	dirEntry, err := catalog.NewDirectoryEntry(dirID, "photos", catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewDirectoryEntry: %v", err)
	}
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{dirEntry}},
	})
	destRoot := t.TempDir()
	var op1, op2 receivecontract.OperationID
	op1[0], op2[0] = 0xE4, 0xE5

	var (
		mu       sync.Mutex
		requests []engine.ReceiveRequest
		tasks    []*fakeReceiveTask
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			attempt := len(requests) + 1
			requests = append(requests, req)
			dest := filepath.Join(destRoot, "photos")
			opID := op1
			if attempt > 1 {
				dest = filepath.Join(destRoot, "photos (2)")
				opID = op2
			}
			task := newFakeReceiveTask(engine.TaskID("rx-photos"), dest)
			task.mu.Lock()
			task.state.Operation = opID
			task.mu.Unlock()
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opID,
						Destination: dest,
					},
				})
			}
			tasks = append(tasks, task)
			mu.Unlock()
			task.updateProgress(100_000, 99_000, 99_000, 1_000, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("receive_open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	if res := app.execute(Request{
		ID: "2", Command: "receive_download", OperationID: "dl-1",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	}); res.Error != nil {
		t.Fatalf("dl-1 start: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})

	mu.Lock()
	firstTask := tasks[0]
	mu.Unlock()
	firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePartial,
		Value: engine.ReceiveResult{
			Operation:   op1,
			Destination: filepath.Join(destRoot, "photos"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 100,
					DiscoveredBytes: 100_000,
					PublishedFiles:  99,
					PublishedBytes:  99_000,
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionDiscarded,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftExhausted,
			},
			ItemFailures: engine.ReceiveItemFailures{
				Files: []engine.ReceiveFileFailure{
					{Path: "photos/50.jpg", Kind: engine.ReceiveFileFailureSourceChanged},
				},
			},
		},
	})

	settledSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPartial
	})
	if settledSnap.Receives[0].CanRedownload || settledSnap.Receives[0].CanResume || !settledSnap.Receives[0].CanDismiss {
		t.Fatalf("settled partial source-drift row should keep recovery disabled and stay dismissible: %+v", settledSnap.Receives[0])
	}

	// Without dismissing dl-1, an explicit fresh download from Explorer must start
	// a new transfer while preserving dl-1's published output record.
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-2",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	}); res.Error != nil {
		t.Fatalf("fresh download after auto-retired source drift should succeed without Dismiss, got %+v", res.Error)
	}
	runningSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		if len(s.Receives) != 2 {
			return false
		}
		var sawNew, sawOld bool
		for _, r := range s.Receives {
			if r.OperationID == "dl-2" && r.State == ReceiveTransferDownloading {
				sawNew = true
			}
			if r.OperationID == "dl-1" && r.State == ReceiveTransferPartial && r.PublishedFiles == 99 {
				sawOld = true
			}
		}
		return sawNew && sawOld
	})
	if runningSnap.Receives[0].OperationID != "dl-2" {
		t.Fatalf("active fresh download should sort ahead of historical partial row, got %+v", runningSnap.Receives)
	}

	// While dl-2 is active, another trigger for the same target must still deduplicate.
	if res := app.execute(Request{
		ID: "4", Command: "receive_download", OperationID: "dl-3",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	}); res.Error != nil {
		t.Fatalf("duplicate while fresh download active should be idempotent, got %+v", res.Error)
	}
	mu.Lock()
	reqCount := len(requests)
	secondAdmission := requests[1].Admission
	mu.Unlock()
	if reqCount != 2 || secondAdmission != engine.ReceiveCreateOrResume {
		t.Fatalf("unexpected fresh download requests: count=%d secondAdmission=%v", reqCount, secondAdmission)
	}
}

func TestReceiveDownloadProtectsSourceChangedWithPendingAttentionOrRetainedCheckpoint(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	capLink, err := engine.ResolveReceiveLink(engine.ReceiveLinkInput{URL: fullURL})
	if err != nil {
		t.Fatalf("ResolveReceiveLink: %v", err)
	}
	destRoot := t.TempDir()
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0x7C
	rules, err := transfer.NewPathSelectionRules([]string{"photos"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	app.mu.Lock()
	app.receives["dl-attn"] = &receiveTransferRecord{
		id:              "dl-attn",
		shareInstance:   shareInstance,
		capability:      capLink,
		selectionRules:  rules,
		destinationRoot: destRoot,
		state:           ReceiveTransferFailed,
		continuation:    ReceiveContinuationSourceChanged,
		retention:       engine.ReceiveRetentionCheckpoints,
		attention:       receiveAttentionCleanupPending,
	}
	ownerID, dedupErr := app.deduplicateReceiveDownloadLocked(
		"dl-next", "", nil, shareInstance, capLink, engine.ConnectivityAuto, destRoot, rules,
	)
	app.mu.Unlock()
	if ownerID != "" || dedupErr == nil {
		t.Fatalf("expected cleanup_pending SourceChanged record to deduplicate")
	}
	if reqErr, ok := dedupErr.(requestError); !ok || reqErr.code != "output_needs_attention" {
		t.Fatalf("cleanup_pending SourceChanged dedup error = %#v, want output_needs_attention", dedupErr)
	}

	app.mu.Lock()
	app.receives["dl-attn"].attention = ""
	ownerID, dedupErr = app.deduplicateReceiveDownloadLocked(
		"dl-next-2", "", nil, shareInstance, capLink, engine.ConnectivityAuto, destRoot, rules,
	)
	app.mu.Unlock()
	if ownerID != "" || dedupErr == nil {
		t.Fatalf("expected retained-checkpoint SourceChanged record to deduplicate")
	}
	if reqErr, ok := dedupErr.(requestError); !ok || reqErr.code != "receive_requires_attention" {
		t.Fatalf("retained SourceChanged dedup error = %#v, want receive_requires_attention", dedupErr)
	}
}
