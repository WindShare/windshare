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
	}); res.Error != nil {
		t.Fatalf("first download: %+v", res.Error)
	}
	activeSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	if activeSnap.Receives[0].TargetPath != "report.pdf" {
		t.Fatalf("expected target_path report.pdf, got %q", activeSnap.Receives[0].TargetPath)
	}

	// Triggering the same download while already running must be idempotent.
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-dup",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"report.pdf"}},
	}); res.Error != nil {
		t.Fatalf("duplicate running download should be idempotent, got %+v", res.Error)
	}
	mu.Lock()
	runningCount := len(requests)
	mu.Unlock()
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
	}); res.Error != nil {
		t.Fatalf("re-download paused target: %+v", res.Error)
	}
	resumedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) == 2 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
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
	}); res.Error != nil {
		t.Fatalf("download matching retained target: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && !s.Receives[0].Retained && s.Receives[0].State == ReceiveTransferDownloading
	})
	if snap.Receives[0].OperationID != retainedViewID(retainedOpID) || snap.Receives[0].TargetPath != "album/photo.jpg" {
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
