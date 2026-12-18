package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestResumeAfterBusyPreparationKeepsSelectedOperation(t *testing.T) {
	requests := make(chan engine.ReceiveRequest, 1)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		log:             func(string, any) {},
		close:           func(context.Context) error { return nil },
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			requests <- req
			return nil, context.Canceled
		},
	})
	t.Cleanup(func() { _ = app.close() })
	root := t.TempDir()
	id := receivecontract.OperationID{0xa2}
	destination := filepath.Join(root, "photos-2")
	task := newFakeReceiveTask("resume", root)
	const saved = 16 << 10
	tr := &receiveTransferRecord{
		id: "redownload", receiveOpID: id, destinationRoot: root, destination: destination,
		retention:       engine.ReceiveRetentionCheckpoints,
		receiveProgress: receiveProgress{checkpoint: checkpointPresent, completedBytes: saved, restartReusableBytes: saved},
		state:           ReceiveTransferPreparing, activeAdmission: engine.ReceiveResumeExisting, task: task,
	}
	busy, err := fault.NewOutput(fault.ScopeOutputPause, fault.OutputFileAlreadyActive)
	if err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.receives[tr.id] = tr
	app.applyReceiveTaskSnapshotLocked(tr, task, task.Snapshot())
	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureLocal,
		Err:          engine.ReceiveFailure{Fault: busy},
		Value: engine.ReceiveResult{
			Recovery: engine.ReceiveRecoveryOutcome{Reason: engine.ReceiveRecoveryTransferFailure},
		},
	})
	app.applyReceiveTaskSnapshotLocked(tr, task, task.Snapshot())
	view := projectReceiveView(tr)
	app.mu.Unlock()
	if !view.CanResume || !view.CanDiscard || view.Error == nil || view.Error.EngineCode != string(engine.FailureOutputBusy) ||
		view.CompletedBytes != saved || view.RestartReusableBytes != saved || view.Destination != destination {
		t.Errorf("lost retained state after busy preparation: %+v", view)
	}
	if res := app.execute(Request{ID: "retry", Command: "receive_resume", OperationID: tr.id}); res.Error != nil {
		t.Fatalf("resume: %+v", res.Error)
	}
	req := <-requests
	if req.Admission != engine.ReceiveResumeExisting || req.OperationID != id {
		t.Fatalf("retry would fall back to a different download: admission=%v id=%x", req.Admission, req.OperationID)
	}
}

func TestResumePreparationSettlesExistingCheckpoint(t *testing.T) {
	const published, staged = 30 << 20, 20 << 20
	root := t.TempDir()
	id := receivecontract.OperationID{0x46}
	destination := filepath.Join(root, "photos-2")
	settle := func(t *testing.T, result engine.TaskResult[engine.ReceiveResult]) (ReceiveView, int32) {
		t.Helper()
		var discards atomic.Int32
		app := newApplication("sess", dependencies{
			defaultFrontend: "https://front.example",
			log:             func(string, any) {},
			close:           func(context.Context) error { return nil },
			discardReceive: func(_ context.Context, dir string, op receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				if dir != root || op != id {
					t.Errorf("discard targeted %q / %x, want %q / %x", dir, op, root, id)
				}
				discards.Add(1)
				return recovery.DiscardReport{ID: op, Status: recovery.Discarded}, nil
			},
		})
		t.Cleanup(func() { _ = app.close() })
		tr := newReceiveTransferFromRetained(&retainedReceiveRecord{
			id: retainedViewID(root, id), root: root, opID: id, shareInstance: catalog.ShareInstance{1},
			physicalName: "photos-2",
			receiveProgress: progressFromInventory(&recovery.RetainedMetadata{
				PublishedFiles: 2, PublishedBytes: published, StagedBytes: staged,
			}),
		})
		task := newFakeReceiveTask("resume", root)
		tr.task, tr.activeAdmission, tr.state = task, engine.ReceiveResumeExisting, ReceiveTransferPreparing
		task.finish(result)
		app.mu.Lock()
		app.receives[tr.id] = tr
		app.applyReceiveTaskSnapshotLocked(tr, task, task.Snapshot())
		app.mu.Unlock()
		app.work.Wait()
		return projectReceiveView(tr), discards.Load()
	}

	var stopped engine.TaskResult[engine.ReceiveResult]
	stopped.Outcome = engine.OutcomeFailed
	stopped.FailureClass = engine.FailureNetwork
	stopped.Err = engine.ReceiveFailure{Code: engine.ReceiveFailureShareStopped}
	stopped.Value.ShareInstance = catalog.ShareInstance{1}
	stopped.Value.Recovery = engine.ReceiveRecoveryOutcome{
		Reason: engine.ReceiveRecoveryTransferFailure, ShareStop: engine.ReceiveShareStopSender,
	}

	t.Run("share stopped retires only unfinished data", func(t *testing.T) {
		view, discards := settle(t, stopped)
		if discards != 1 || view.State != ReceiveTransferPartial || view.Continuation != ReceiveContinuationShareStopped ||
			view.Destination != destination || view.PublishedFiles != 2 || view.PublishedBytes != published ||
			view.CompletedBytes != published || view.RestartReusableBytes != 0 ||
			view.CanResume || view.CanRedownload || view.CanDiscard || !view.CanDismiss {
			t.Fatalf("discards=%d, want one retirement and only published progress: %+v", discards, view)
		}
	})

	t.Run("output inspection takes precedence over share stop", func(t *testing.T) {
		result := stopped
		result.CleanupError = errors.New("output close failed")
		result.CleanupClass = engine.FailureLocal
		result.Value.CleanupScope = engine.ReceiveCleanupOutput
		result.Value.Recovery = result.Value.Recovery.WithInspectionRequired()
		view, discards := settle(t, result)
		if discards != 0 || view.State != ReceiveTransferFailed || view.Continuation != ReceiveContinuationShareStopped ||
			view.CleanupError == nil || view.CompletedBytes != published || view.PendingResumeBytes != staged || view.RestartReusableBytes != 0 ||
			view.CanResume || view.CanRedownload || !view.CanDiscard || view.CanDismiss {
			t.Fatalf("discards=%d, want inspection without retirement: %+v", discards, view)
		}
	})

	t.Run("inspection retains the selected operation", func(t *testing.T) {
		var result engine.TaskResult[engine.ReceiveResult]
		result.Outcome = engine.OutcomeFailed
		result.FailureClass = engine.FailureLocal
		result.Err = engine.ReceiveFailure{Code: engine.ReceiveFailureOutputNeedsAttention}
		result.Value.BlockingOperation = id
		result.Value.Recovery.Reason = engine.ReceiveRecoveryOutputAttention
		view, discards := settle(t, result)
		if discards != 0 || view.ReceiveOperationID != encodeIdentity(id[:]) || view.Destination != destination ||
			view.PublishedFiles != 2 || view.CompletedBytes != published || view.PendingResumeBytes != staged || view.RestartReusableBytes != 0 ||
			view.CanResume || !view.CanRedownload || !view.CanDiscard || view.CanDismiss {
			t.Fatalf("discards=%d, want owned checkpoint pending inspection: %+v", discards, view)
		}
	})

	t.Run("no matching operation releases the checkpoint claim", func(t *testing.T) {
		var result engine.TaskResult[engine.ReceiveResult]
		result.Outcome = engine.OutcomeFailed
		result.FailureClass = engine.FailureLocal
		result.Err = errors.Join(engine.ReceiveFailure{Code: engine.ReceiveFailureRetainedOutputMissing}, errors.New("no matching operation"))
		result.Value.Recovery.Reason = engine.ReceiveRecoveryTransferFailure
		view, discards := settle(t, result)
		if discards != 0 || view.CanDiscard || !view.CanDismiss || view.CompletedBytes != 0 || view.PublishedFiles != 0 {
			t.Fatalf("discards=%d, want no claim on missing checkpoint: %+v", discards, view)
		}
	})
}

func TestBlockedPreparationSettlesFailedHonestlyAndDefersSubsequentDownloadToRetained(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0xe1
	var shareInstance catalog.ShareInstance
	shareInstance[0] = rootID[0]
	var blockingOp receivecontract.OperationID
	blockingOp[0] = 0xe2
	selection, _ := transfer.NewPathSelectionRules([]string{"photos"})

	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()

	var (
		mu             sync.Mutex
		scanCall       int
		startCalls     int
		releaseScan    = make(chan struct{})
		scanStarted    = make(chan struct{})
		diskOperations []recovery.Operation
		tasks          []*fakeReceiveTask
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
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			task := newFakeReceiveTask(engine.TaskID("rx-blocked"), destRoot)
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomeCancelled})
			}
			mu.Lock()
			startCalls++
			tasks = append(tasks, task)
			mu.Unlock()
			return task, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			scanCall++
			call := scanCall
			mu.Unlock()
			if call == 3 {
				close(scanStarted)
				<-releaseScan
			}
			mu.Lock()
			defer mu.Unlock()
			out := make([]recovery.Operation, len(diskOperations))
			copy(out, diskOperations)
			return recovery.Snapshot{Operations: out}, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			diskOperations = nil
			mu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// Establish discoveryRoot and open session with an initially empty disk scan
	// (simulating an external CLI leaving a cleanup-pending operation afterwards).
	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("initial refresh: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		scans := scanCall
		mu.Unlock()
		return scans >= 2 && s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	mu.Lock()
	diskOperations = []recovery.Operation{{
		ID: blockingOp, State: recovery.OperationCleanupPending, Attention: recovery.AttentionCleanup,
		Retained: &recovery.RetainedMetadata{
			ShareInstance: shareInstance, DestinationName: "photos", PhysicalName: "photos",
			EntryKind: recovery.OperationKindDirectory, Selection: &selection,
			PublishedFiles: 3, PublishedBytes: 4_096, StagedBytes: 1_024,
		},
	}}
	mu.Unlock()

	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-race",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(_ Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(tasks) == 1
	})

	mu.Lock()
	firstTask := tasks[0]
	mu.Unlock()
	firstTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("existing operation needs attention"),
		Value: engine.ReceiveResult{
			BlockingOperation: blockingOp,
			OutputAttention:   recovery.AttentionCleanup,
			Destination:       destRoot,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryOutputAttention,
			},
		},
	})

	// Even while the retained refresh scan is still in flight, the rejected attempt
	// must settle honestly to Failed (never pretending to be Preparing/running),
	// treat late/replayed Pause as an idempotent no-op without mutating Failed state,
	// and reject Redownload.
	<-scanStarted
	mid := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-race" && s.Receives[0].State == ReceiveTransferFailed
	})
	rx := mid.Receives[0]
	if rx.CanPause || rx.CanResume || rx.CanRedownload || rx.CanDiscard || !rx.CanDismiss || rx.Error == nil {
		t.Fatalf("blocked preparation mid-scan view = %+v, want Failed with explicit error and CanDismiss only", rx)
	}
	if res := app.execute(Request{ID: "4", Command: "receive_pause", OperationID: "dl-race"}); res.Error != nil ||
		res.Snapshot == nil || res.Snapshot.Revision != mid.Revision ||
		len(res.Snapshot.Receives) != 1 || res.Snapshot.Receives[0].State != ReceiveTransferFailed ||
		res.Snapshot.Receives[0].Error == nil || res.Snapshot.Receives[0].CanPause || !res.Snapshot.Receives[0].CanDismiss {
		t.Fatalf("receive_pause on already-failed blocked attempt must be an unchanged-revision no-op, got %+v", res)
	}
	if res := app.execute(Request{ID: "5", Command: "receive_redownload", OperationID: "dl-race"}); res.Error == nil {
		t.Fatal("receive_redownload must reject an unowned needs-inspection failure")
	}

	// Once the scan finishes, both the authoritative cleanup_pending retained row
	// and the explicit dismissible Failed record stay visible until dismissed or retried.
	close(releaseScan)
	loadedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 2
	})
	byID := make(map[string]ReceiveView, len(loadedSnap.Receives))
	for _, view := range loadedSnap.Receives {
		byID[view.OperationID] = view
	}
	ret, ok := byID[retainedViewID(destRoot, blockingOp)]
	if !ok || !ret.Retained || ret.State != ReceiveTransferFailed || ret.Attention != "cleanup_pending" || !ret.CanDiscard || ret.CanDismiss {
		t.Fatalf("loaded retained view = %+v (present=%t)", ret, ok)
	}
	failedAttempt, ok := byID["dl-race"]
	if !ok || failedAttempt.State != ReceiveTransferFailed || failedAttempt.Error == nil {
		t.Fatalf("explicit failed attempt must stay visible after scan: %+v (present=%t)", failedAttempt, ok)
	}

	// Re-triggering download while cleanup_pending is present must reject synchronously
	// instead of blindly restarting the unowned failed attempt.
	resBlocked := app.execute(Request{
		ID: "6", Command: "receive_download", OperationID: "dl-race-2",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	})
	if resBlocked.Error == nil || resBlocked.Error.Code != "output_needs_attention" {
		t.Fatalf("follow-up download while cleanup_pending exists = %+v, want output_needs_attention", resBlocked.Error)
	}
	mu.Lock()
	startsWhileBlocked := startCalls
	mu.Unlock()
	if startsWhileBlocked != 1 {
		t.Fatalf("startReceive calls while blocked = %d, want 1", startsWhileBlocked)
	}

	// After the user clears the blocking retained op, clicking download again cleanly
	// reuses and restarts dl-race in place.
	if res := app.execute(Request{ID: "7", Command: "receive_discard", OperationID: retainedViewID(destRoot, blockingOp)}); res.Error != nil {
		t.Fatalf("discard retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-race"
	})
	if res := app.execute(Request{
		ID: "8", Command: "receive_download", OperationID: "dl-race-3",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	}); res.Error != nil {
		t.Fatalf("download after cleanup discarded: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		starts := startCalls
		mu.Unlock()
		return starts == 2 && len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-race" && s.Receives[0].State == ReceiveTransferPreparing
	})
}

func TestUnownedFailedAttemptDefersToRunningAndResumableRetainedOps(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0xf1
	var shareInstance catalog.ShareInstance
	shareInstance[0] = rootID[0]
	var runningOp, resumableOp receivecontract.OperationID
	runningOp[0] = 0xf2
	resumableOp[0] = 0xf3
	selRunning, _ := transfer.NewPathSelectionRules([]string{"running-dir"})
	selResumable, _ := transfer.NewPathSelectionRules([]string{"resumable-dir"})

	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()

	var (
		mu             sync.Mutex
		diskOperations []recovery.Operation
		startedReqs    []engine.ReceiveRequest
		tasks          = make(map[string]*fakeReceiveTask)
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
			key := encodeIdentity(req.OperationID[:])
			if len(req.Only) > 0 {
				key = req.Only[0]
			}
			task := newFakeReceiveTask(engine.TaskID("rx-"+key), destRoot)
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{Outcome: engine.OutcomeCancelled})
			}
			mu.Lock()
			startedReqs = append(startedReqs, req)
			tasks[key] = task
			mu.Unlock()
			return task, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]recovery.Operation, len(diskOperations))
			copy(out, diskOperations)
			return recovery.Snapshot{Operations: out}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	// 1. AlreadyRunning preparation rejection settles to Failed with CanResume=true,
	// triggers retained refresh, and subsequent downloads defer to external_running.
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-running",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"running-dir"}},
	}); res.Error != nil {
		t.Fatalf("download running-dir: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(_ Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return tasks["running-dir"] != nil
	})
	mu.Lock()
	diskOperations = []recovery.Operation{{
		ID: runningOp, State: recovery.OperationIncomplete, Running: true,
		Retained: &recovery.RetainedMetadata{
			ShareInstance: shareInstance, DestinationName: "running-dir",
			EntryKind: recovery.OperationKindDirectory, Selection: &selRunning, StagedBytes: 1_024,
		},
	}}
	runTask := tasks["running-dir"]
	mu.Unlock()

	runTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("already running"),
		Value: engine.ReceiveResult{
			BlockingOperation: runningOp,
			Destination:       destRoot,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		hasFailed, hasRet := false, false
		for _, r := range s.Receives {
			if r.OperationID == "dl-running" && r.State == ReceiveTransferFailed && r.CanResume && r.CanDismiss && !r.CanPause {
				hasFailed = true
			}
			if r.OperationID == retainedViewID(destRoot, runningOp) && r.ExternalRunning {
				hasRet = true
			}
		}
		return hasFailed && hasRet
	})
	resRunning := app.execute(Request{
		ID: "4", Command: "receive_download", OperationID: "dl-running-2",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"running-dir"}},
	})
	if resRunning.Error == nil || resRunning.Error.Code != "output_operation_already_running" {
		t.Fatalf("follow-up download while external_running = %+v, want output_operation_already_running", resRunning.Error)
	}

	// 2. When a resumable retained op later appears for the same target as an unowned
	// failed attempt, receive_download promotes the retained op and evicts the stale shell.
	if res := app.execute(Request{
		ID: "5", Command: "receive_download", OperationID: "dl-resumable",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"resumable-dir"}},
	}); res.Error != nil {
		t.Fatalf("download resumable-dir: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(_ Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return tasks["resumable-dir"] != nil
	})
	mu.Lock()
	diskOperations = append(diskOperations, recovery.Operation{
		ID: resumableOp, State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{
			ShareInstance: shareInstance, DestinationName: "resumable-dir",
			EntryKind: recovery.OperationKindDirectory, Selection: &selResumable, StagedBytes: 2_048,
		},
	})
	resumableTask := tasks["resumable-dir"]
	mu.Unlock()
	resumableTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("transient network failure"),
		Value: engine.ReceiveResult{
			Destination: destRoot,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		hasFailed, hasRet := false, false
		for _, r := range s.Receives {
			if r.OperationID == "dl-resumable" && r.State == ReceiveTransferFailed {
				hasFailed = true
			}
			if r.OperationID == retainedViewID(destRoot, resumableOp) && r.Retained && r.CanResume {
				hasRet = true
			}
		}
		return hasFailed && hasRet
	})
	mu.Lock()
	startsBeforePromote := len(startedReqs)
	mu.Unlock()
	if res := app.execute(Request{
		ID: "6", Command: "receive_download", OperationID: "dl-resumable-2",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"resumable-dir"}},
	}); res.Error != nil {
		t.Fatalf("promote resumable over unowned failed attempt: %+v", res.Error)
	}
	promotedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		started := len(startedReqs)
		mu.Unlock()
		if started <= startsBeforePromote {
			return false
		}
		hasPromoted := false
		for _, r := range s.Receives {
			if r.OperationID == "dl-resumable" {
				return false
			}
			if r.OperationID == retainedViewID(destRoot, resumableOp) && !r.Retained && r.State == ReceiveTransferPreparing {
				hasPromoted = true
			}
		}
		return hasPromoted
	})
	for _, r := range promotedSnap.Receives {
		if r.OperationID == "dl-resumable" {
			t.Fatalf("stale unowned failed attempt was not evicted on retained promotion: %+v", promotedSnap.Receives)
		}
	}
	mu.Lock()
	startCount := len(startedReqs)
	lastReq := startedReqs[startCount-1]
	mu.Unlock()
	if startCount != startsBeforePromote+1 {
		t.Fatalf("startReceive calls = %d, want %d", startCount, startsBeforePromote+1)
	}
	if lastReq.Admission != engine.ReceiveResumeExisting || lastReq.OperationID != resumableOp {
		t.Fatalf("promoted request = %+v, want ReceiveResumeExisting for %x", lastReq, resumableOp.Bytes())
	}
}
