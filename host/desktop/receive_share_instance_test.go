package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestRawURLDownloadBackfillsShareInstanceForDedupStopAndReattach(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x81
	var shareInst catalog.ShareInstance
	shareInst[0] = rootID[0] // matches fakeReceiveSession.markConnected(rootID)
	var opID receivecontract.OperationID
	opID[0] = 0x91

	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()

	var (
		mu             sync.Mutex
		starts         int
		discardedOps   []receivecontract.OperationID
		backfillSource string
	)
	task := newFakeReceiveTask(engine.TaskID("rx-raw"), filepath.Join(destRoot, "photo.jpg"))
	task.onCancel = func(ft *fakeReceiveTask) {
		ft.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomeCancelled,
			Value: engine.ReceiveResult{
				ShareInstance: shareInst,
				Operation:     opID,
				Destination:   filepath.Join(destRoot, "photo.jpg"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
	}

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log: func(event string, payload any) {
			if event == "host.receive_share_instance_backfilled" {
				if fields, ok := payload.(map[string]any); ok {
					if src, ok := fields["source"].(string); ok {
						mu.Lock()
						backfillSource = src
						mu.Unlock()
					}
				}
			}
		},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			starts++
			mu.Unlock()
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			discardedOps = append(discardedOps, id)
			mu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// 1. Start raw-URL download without SessionID: shareInstance is initially unknown.
	if res := app.execute(Request{
		ID: "1", Command: "receive_download", OperationID: "dl-raw",
		Receive: &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photo.jpg"}},
	}); res.Error != nil {
		t.Fatalf("raw download: %+v", res.Error)
	}

	// 2. Engine snapshot delivers ShareInstance after handshake; host backfills and projects it.
	task.mu.Lock()
	task.state.ShareInstance = shareInst
	task.state.Operation = opID
	task.state.Phase = engine.ReceiveRunning
	task.signalLocked()
	task.mu.Unlock()

	wantInstHex := encodeIdentity(shareInst[:])
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading && s.Receives[0].ShareInstance == wantInstHex
	})
	mu.Lock()
	gotSource := backfillSource
	mu.Unlock()
	if gotSource != "task_snapshot" {
		t.Fatalf("backfill source = %q, want task_snapshot", gotSource)
	}

	// 3. Open session for the same share and trigger a matching session download:
	//    must deduplicate against the backfilled raw-URL transfer without starting a second task.
	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open session: %+v", res.Error)
	}
	sessSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded && s.ReceiveSession.ShareInstance == wantInstHex
	})
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-session-dup",
		Receive: &ReceiveInput{
			SessionID:     sessSnap.ReceiveSession.SessionID,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{"photo.jpg"},
		},
	}); res.Error != nil {
		t.Fatalf("deduplicated session download: %+v", res.Error)
	}
	mu.Lock()
	gotStarts := starts
	mu.Unlock()
	if gotStarts != 1 {
		t.Fatalf("expected deduplication against backfilled raw-URL download, starts=%d", gotStarts)
	}

	// 4. Pause dl-raw, then stop the share via session: dl-raw must converge to ShareStopped and auto-retire.
	if res := app.execute(Request{ID: "4", Command: "receive_pause", OperationID: "dl-raw"}); res.Error != nil {
		t.Fatalf("pause dl-raw: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused && s.Receives[0].CanDiscard
	})

	session.mu.Lock()
	session.state.State = engine.ReceiveSessionStopped
	session.state.Stop = engine.ReceiveStopEvidence{Source: engine.ReceiveShareStopSender, Instance: shareInst}
	session.signalLocked()
	session.mu.Unlock()

	// Discard is disabled as soon as cleanup starts. Dismiss becomes
	// available only after the host has retired the checkpoint.
	stoppedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 &&
			s.Receives[0].Continuation == ReceiveContinuationShareStopped &&
			!s.Receives[0].CanResume &&
			!s.Receives[0].CanDiscard &&
			s.Receives[0].CanDismiss
	})
	if stoppedSnap.Receives[0].State != ReceiveTransferFailed {
		t.Fatalf("expected paused zero-published raw download to settle Failed on ShareStopped, got %+v", stoppedSnap.Receives[0])
	}
	mu.Lock()
	retired := append([]receivecontract.OperationID(nil), discardedOps...)
	mu.Unlock()
	if len(retired) != 1 || retired[0] != opID {
		t.Fatalf("expected checkpoint auto-retire for %x, got %v", opID, retired)
	}
}

func TestRawURLTerminalShareStoppedBackfillsAndPropagatesToSibling(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x82
	var shareInst catalog.ShareInstance
	shareInst[0] = rootID[0]
	var siblingOpID receivecontract.OperationID
	siblingOpID[0] = 0x92

	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()

	siblingTask := newFakeReceiveTask(engine.TaskID("rx-sib"), filepath.Join(destRoot, "a.bin"))
	siblingTask.onCancel = func(ft *fakeReceiveTask) {
		ft.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomeCancelled,
			Value: engine.ReceiveResult{
				Operation:   siblingOpID,
				Destination: filepath.Join(destRoot, "a.bin"),
				Recovery: engine.ReceiveRecoveryOutcome{
					Retention: engine.ReceiveRetentionCheckpoints,
					Reason:    engine.ReceiveRecoveryTransferFailure,
				},
			},
		})
	}
	rawTask := newFakeReceiveTask(engine.TaskID("rx-raw-stop"), filepath.Join(destRoot, "b.bin"))
	rawTask.onCancel = func(ft *fakeReceiveTask) {
		ft.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomeCancelled,
			Value:   engine.ReceiveResult{Destination: filepath.Join(destRoot, "b.bin")},
		})
	}

	var startCount atomic.Int32
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			if startCount.Add(1) == 1 {
				return siblingTask, nil
			}
			return rawTask, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	sessSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.RootLoaded
	})
	if res := app.execute(Request{
		ID: "2", Command: "receive_download", OperationID: "dl-sib",
		Receive: &ReceiveInput{SessionID: sessSnap.ReceiveSession.SessionID, Destination: destRoot, SelectionMode: "paths", Paths: []string{"a.bin"}},
	}); res.Error != nil {
		t.Fatalf("start sibling: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-sib"
	})
	if res := app.execute(Request{ID: "3", Command: "receive_pause", OperationID: "dl-sib"}); res.Error != nil {
		t.Fatalf("pause sibling: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})

	// Start raw-URL download whose very first update is terminal ShareStopped carrying ShareInstance.
	if res := app.execute(Request{
		ID: "4", Command: "receive_download", OperationID: "dl-raw-stop",
		Receive: &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "paths", Paths: []string{"b.bin"}},
	}); res.Error != nil {
		t.Fatalf("start raw-stop: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })

	rawTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("share stopped"),
		Value: engine.ReceiveResult{
			ShareInstance: shareInst,
			Destination:   filepath.Join(destRoot, "b.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				ShareStop: engine.ReceiveShareStopSender,
			},
		},
	})

	// Backfill must happen before settlement so ShareStopped propagates to the paused sibling.
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		if len(s.Receives) != 2 {
			return false
		}
		for _, r := range s.Receives {
			if r.Continuation != ReceiveContinuationShareStopped || r.CanResume {
				return false
			}
		}
		return true
	})
	wantInstHex := encodeIdentity(shareInst[:])
	for _, r := range snap.Receives {
		if r.ShareInstance != wantInstHex {
			t.Fatalf("transfer %s missing share_instance: %+v", r.OperationID, r)
		}
	}
}

func TestDownloadStartedWhileConnectingBackfillsFromSessionAndRejectsFailedSession(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x83
	var shareInst catalog.ShareInstance
	shareInst[0] = rootID[0]

	connectingSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()
	task := newFakeReceiveTask(engine.TaskID("rx-conn"), filepath.Join(destRoot, "doc.pdf"))
	task.onCancel = func(ft *fakeReceiveTask) {
		ft.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomeCancelled,
			Value:   engine.ReceiveResult{Destination: filepath.Join(destRoot, "doc.pdf")},
		})
	}

	var (
		mu             sync.Mutex
		openCalls      int
		backfillSource string
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { connectingSession.Close(); return nil },
		log: func(event string, payload any) {
			if event == "host.receive_share_instance_backfilled" {
				if fields, ok := payload.(map[string]any); ok {
					if src, ok := fields["source"].(string); ok {
						mu.Lock()
						backfillSource = src
						mu.Unlock()
					}
				}
			}
		},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			mu.Lock()
			openCalls++
			call := openCalls
			mu.Unlock()
			if call == 1 {
				// Leave session in ReceiveSessionConnecting until test explicitly connects it.
				return connectingSession, nil
			}
			return nil, errors.New("relay unreachable")
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// 1. Open session and immediately start download while still Connecting (shareInstance zero).
	opened := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}})
	if opened.Error != nil || opened.Snapshot == nil || opened.Snapshot.ReceiveSession == nil {
		t.Fatalf("open connecting session: %+v", opened)
	}
	sid := opened.Snapshot.ReceiveSession.SessionID
	if opened.Snapshot.ReceiveSession.State != ReceiveSessionConnecting {
		t.Fatalf("expected Connecting session, got %+v", opened.Snapshot.ReceiveSession)
	}
	if res := app.execute(Request{
		ID: "2", Command: "receive_download", OperationID: "dl-while-connecting",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"doc.pdf"}},
	}); res.Error != nil {
		t.Fatalf("download while connecting: %+v", res.Error)
	}

	// 2. Session finishes handshake: dl-while-connecting must receive shareInstance from session snapshot
	//    even before the transfer task itself emits any ShareInstance.
	connectingSession.markConnected(rootID)
	wantInstHex := encodeIdentity(shareInst[:])
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].ShareInstance == wantInstHex
	})
	mu.Lock()
	gotSource := backfillSource
	mu.Unlock()
	if gotSource != "session_snapshot" {
		t.Fatalf("backfill source = %q, want session_snapshot", gotSource)
	}

	// 3. A failed receive session must reject new receive_download requests.
	if res := app.execute(Request{ID: "3", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open failing session: %+v", res.Error)
	}
	failedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionFailed
	})
	rejected := app.execute(Request{
		ID: "4", Command: "receive_download", OperationID: "dl-on-failed",
		Receive: &ReceiveInput{SessionID: failedSnap.ReceiveSession.SessionID, Destination: destRoot, SelectionMode: "all"},
	})
	if rejected.Error == nil {
		t.Fatal("expected receive_download on failed session to be rejected")
	}
}
