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

func TestReceiveConnectivitySwitchBypassesMismatchedSession(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x51
	var fileID catalog.FileID
	fileID[0] = 0x52
	fileEntry, err := catalog.NewFileEntry(fileID, "clip.mp4", 4_096, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry: %v", err)
	}
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{fileEntry}},
	})
	destRoot := t.TempDir()

	var opID receivecontract.OperationID
	opID[0] = 0x71

	var (
		mu       sync.Mutex
		requests []engine.ReceiveRequest
		attached []receiveSessionHandle
		tasks    []*fakeReceiveTask
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, req engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, sess receiveSessionHandle) (receiveTaskHandle, error) {
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "clip.mp4"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opID,
						Destination: filepath.Join(destRoot, "clip.mp4"),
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
			tasks = append(tasks, task)
			mu.Unlock()
			task.updateProgress(4_096, 1_024, 1_024, 512, engine.ContentPathRelay)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// Open session in auto mode.
	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL, Connectivity: "auto"}}); res.Error != nil {
		t.Fatalf("receive_open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	// 1) Download with relay-only while stage session is auto -> must NOT attach.
	if res := app.execute(Request{
		ID:          "2",
		Command:     "receive_download",
		OperationID: "dl-relay",
		Receive: &ReceiveInput{
			SessionID:     sid,
			Destination:   destRoot,
			SelectionMode: "all",
			Connectivity:  "relay-only",
		},
	}); res.Error != nil {
		t.Fatalf("receive_download relay-only: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})

	// Pause, then resume with auto -> policy now matches stage session, so it SHOULD attach.
	if res := app.execute(Request{ID: "3", Command: "receive_pause", OperationID: "dl-relay"}); res.Error != nil {
		t.Fatalf("receive_pause: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused && s.Receives[0].CanResume
	})
	if res := app.execute(Request{
		ID:          "4",
		Command:     "receive_resume",
		OperationID: "dl-relay",
		Receive:     &ReceiveInput{Connectivity: "auto"},
	}); res.Error != nil {
		t.Fatalf("receive_resume auto: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) == 2
	})

	// Pause again, then redownload with p2p-only -> must NOT attach and must carry p2p-only.
	if res := app.execute(Request{ID: "5", Command: "receive_pause", OperationID: "dl-relay"}); res.Error != nil {
		t.Fatalf("receive_pause 2: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})
	if res := app.execute(Request{
		ID:          "6",
		Command:     "receive_redownload",
		OperationID: "dl-relay",
		Receive:     &ReceiveInput{Connectivity: "p2p-only"},
	}); res.Error != nil {
		t.Fatalf("receive_redownload p2p-only: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) == 3
	})

	mu.Lock()
	defer mu.Unlock()
	if requests[0].Connectivity != engine.ConnectivityRelayOnly || attached[0] != nil {
		t.Fatalf("attempt 0: want standalone relay-only, got conn=%v attached=%v", requests[0].Connectivity, attached[0] != nil)
	}
	if requests[1].Connectivity != engine.ConnectivityAuto || attached[1] != session {
		t.Fatalf("attempt 1: want attached auto, got conn=%v attached=%v", requests[1].Connectivity, attached[1] == session)
	}
	if requests[2].Connectivity != engine.ConnectivityP2POnly || attached[2] != nil {
		t.Fatalf("attempt 2: want standalone p2p-only, got conn=%v attached=%v", requests[2].Connectivity, attached[2] != nil)
	}
}

func TestReceiveRetainedResumeHonorsOverriddenConnectivity(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0x61
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()

	var retainedOpID receivecontract.OperationID
	retainedOpID[0] = 0x88
	var shareInstance catalog.ShareInstance
	shareInstance[0] = rootID[0]
	selection, err := transfer.NewPathSelectionRules([]string{"archive.tar"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}

	var (
		mu      sync.Mutex
		gotReq  engine.ReceiveRequest
		gotSess receiveSessionHandle
		started bool
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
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
						ShareInstance:   shareInstance,
						DestinationName: "archive.tar",
						EntryKind:       recovery.OperationKindFile,
						Selection:       &selection,
						StagedBytes:     2_048,
					},
				}},
			}, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, sess receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			gotReq = req
			gotSess = sess
			started = true
			mu.Unlock()
			task := newFakeReceiveTask(engine.TaskID("rx-ret"), filepath.Join(destRoot, "archive.tar"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   retainedOpID,
						Destination: filepath.Join(destRoot, "archive.tar"),
					},
				})
			}
			task.updateProgress(8_192, 2_048, 2_048, 0, engine.ContentPathRelay)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL, Connectivity: "auto"}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Retained && s.Receives[0].CanResume
	})

	if res := app.execute(Request{
		ID:          "3",
		Command:     "receive_resume",
		OperationID: retainedViewID(destRoot, retainedOpID),
		Receive:     &ReceiveInput{Connectivity: "relay-only"},
	}); res.Error != nil {
		t.Fatalf("resume retained relay-only: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return started
	})

	mu.Lock()
	defer mu.Unlock()
	if gotReq.Connectivity != engine.ConnectivityRelayOnly || gotSess != nil {
		t.Fatalf("want standalone relay-only for retained resume, got conn=%v attached=%v", gotReq.Connectivity, gotSess != nil)
	}
}

func TestReceiveNonRetryableOutcomePausedDisablesResume(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0x99

	task := newFakeReceiveTask(engine.TaskID("rx-pause"), filepath.Join(destRoot, "data.bin"))
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-nonretry",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePaused,
		Value: engine.ReceiveResult{
			Operation:   opID,
			Destination: filepath.Join(destRoot, "data.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			}.WithInspectionRequired(),
		},
	})

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})
	rx := snap.Receives[0]
	if rx.Attention != "" || rx.RestartReusableBytes != 0 || rx.CanResume || !rx.CanRedownload || !rx.CanDiscard {
		t.Fatalf("inspection-required OutcomePaused must disable resume while preserving discard-first redownload: %+v", rx)
	}
	if res := app.execute(Request{ID: "2", Command: "receive_resume", OperationID: "dl-nonretry"}); res.Error == nil {
		t.Fatalf("expected receive_resume to reject inspection-required paused transfer")
	}
}

func TestReceiveSourceChangedDisablesResumeAndSameLinkRedownload(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xa1
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xa2

	var (
		logMu               sync.Mutex
		loggedContinuations []ReceiveContinuation
	)
	task := newFakeReceiveTask(engine.TaskID("rx-drift"), filepath.Join(destRoot, "photos"))
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log: func(event string, data any) {
			if event != "host.receive_state" {
				return
			}
			fields, ok := data.(map[string]any)
			if !ok {
				return
			}
			if status, ok := fields["continuation"].(ReceiveContinuation); ok {
				logMu.Lock()
				loggedContinuations = append(loggedContinuations, status)
				logMu.Unlock()
			}
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-drift",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	app.mu.Lock()
	app.receives["dl-drift"].shareInstance = shareInstance
	app.mu.Unlock()

	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePartial,
		Value: engine.ReceiveResult{
			Operation:   opID,
			Destination: filepath.Join(destRoot, "photos"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionDiscarded,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftExhausted,
			},
			ItemFailures: engine.ReceiveItemFailures{
				Directories: []engine.ReceiveDirectoryFailure{
					{Path: "photos/sub", Kind: engine.ReceiveDirectoryFailureSourceChanged},
				},
			},
		},
	})

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPartial
	})
	rx := snap.Receives[0]
	if !rx.HasSourceDrift || rx.Continuation != ReceiveContinuationSourceChanged ||
		rx.RestartReusableBytes != 0 || rx.Error != nil ||
		rx.CanResume || rx.CanRedownload || rx.CanDiscard || !rx.CanDismiss {
		t.Fatalf("pure source drift view = %+v", rx)
	}
	for _, req := range []Request{
		{ID: "2", Command: "receive_resume", OperationID: "dl-drift"},
		{ID: "3", Command: "receive_redownload", OperationID: "dl-drift"},
	} {
		res := app.execute(req)
		if res.Error == nil || res.Error.Code != "receive_needs_new_link" {
			t.Fatalf("command %s error = %+v, want receive_needs_new_link", req.Command, res.Error)
		}
	}
	// Auto-retired SourceChanged history holds no checkpoint or cleanup attention,
	// so deduplication must not block an explicit fresh download before Dismiss.
	app.mu.Lock()
	linkCap := app.receives["dl-drift"].capability
	rules, _ := transfer.NewSelectionRules(true, nil)
	ownerID, dedupErr := app.deduplicateReceiveDownloadLocked(
		"dl-drift-2", "", nil, shareInstance, linkCap,
		engine.ConnectivityAuto, destRoot, rules,
	)
	app.mu.Unlock()
	if ownerID != "" || dedupErr != nil {
		t.Fatalf("deduplicate auto-retired source-drift history = (%q, %v), want (empty, nil)", ownerID, dedupErr)
	}

	// Stopping the share afterwards must transition Continuation to ShareStopped without
	// leaving a stale error field, and block deduplication both before and after Dismiss.
	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	stoppedSnap := app.snapshotLocked()
	app.mu.Unlock()
	stopped := stoppedSnap.Receives[0]
	if stopped.State != ReceiveTransferPartial || stopped.Continuation != ReceiveContinuationShareStopped ||
		!stopped.HasSourceDrift || stopped.Error != nil || stopped.RestartReusableBytes != 0 ||
		stopped.CanResume || stopped.CanRedownload || stopped.CanDiscard || !stopped.CanDismiss {
		t.Fatalf("drift then share-stopped view = %+v", stopped)
	}
	if res := app.execute(Request{ID: "4", Command: "receive_dismiss", OperationID: "dl-drift"}); res.Error != nil {
		t.Fatalf("dismiss stopped drift transfer: %+v", res.Error)
	}
	app.mu.Lock()
	stoppedOwnerID, stoppedDedupErr := app.deduplicateReceiveDownloadLocked(
		"dl-drift-3", "", nil, shareInstance, linkCap,
		engine.ConnectivityAuto, destRoot, rules,
	)
	app.mu.Unlock()
	if stoppedOwnerID != "" || stoppedDedupErr == nil {
		t.Fatalf("deduplicate stopped share after dismiss = (%q, %v), want share_stopped rejection", stoppedOwnerID, stoppedDedupErr)
	}
	if reqErr, ok := stoppedDedupErr.(requestError); !ok || reqErr.code != "share_stopped" {
		t.Fatalf("deduplicate stopped share error = %#v, want share_stopped", stoppedDedupErr)
	}
	logMu.Lock()
	sawStoppedLog := len(loggedContinuations) > 0 && loggedContinuations[len(loggedContinuations)-1] == ReceiveContinuationShareStopped
	logMu.Unlock()
	if !sawStoppedLog {
		t.Fatalf("expected host.receive_state log for Continuation -> share_stopped, got %v", loggedContinuations)
	}
}

func TestShareStopPreservesLocalErrors(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xc1

	task := newFakeReceiveTask(engine.TaskID("rx-local-err"), destRoot)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-local-err",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "paths", Paths: []string{"dl-local-err"}},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	app.mu.Lock()
	app.receives["dl-local-err"].shareInstance = shareInstance
	app.mu.Unlock()

	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("disk full"),
		Value: engine.ReceiveResult{
			Destination: destRoot,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})

	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed
	})

	// Subsequent share stop must NOT erase an unrelated local failure error.
	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	stoppedSnap := app.snapshotLocked()
	app.mu.Unlock()
	localErr := stoppedSnap.Receives[0]
	if localErr.Continuation != ReceiveContinuationShareStopped || localErr.CanResume || localErr.CanRedownload ||
		localErr.Error == nil || localErr.Error.Message != "disk full" {
		t.Fatalf("local error after share stop = %+v", localErr)
	}
}

func TestShareStopAutoRetiresIdlePausedAndCrossRestartCheckpoints(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()

	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xb1
	var pausedOpID, inspectedOpID, retainedOpID, attentionOpID receivecontract.OperationID
	pausedOpID[0] = 0xb2
	inspectedOpID[0] = 0xb3
	retainedOpID[0] = 0xb4
	attentionOpID[0] = 0xb5

	selection, err := transfer.NewPathSelectionRules([]string{"photos"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}

	var (
		mu         sync.Mutex
		discarded  = make(map[receivecontract.OperationID]int)
		retainedOp = []recovery.Operation{
			{
				ID:    retainedOpID,
				State: recovery.OperationResumable,
				Retained: &recovery.RetainedMetadata{
					ShareInstance:   shareInstance,
					DestinationName: "photos",
					PhysicalName:    "photos",
					EntryKind:       recovery.OperationKindDirectory,
					Selection:       &selection,
					PublishedFiles:  12,
					PublishedBytes:  48_000,
					StagedBytes:     4_096,
				},
			},
			{
				ID:        attentionOpID,
				State:     recovery.OperationNeedsAttention,
				Attention: recovery.AttentionCleanup,
				Retained: &recovery.RetainedMetadata{
					ShareInstance:   shareInstance,
					DestinationName: "broken",
					EntryKind:       recovery.OperationKindDirectory,
					StagedBytes:     1_024,
				},
			},
		}
	)
	tasks := map[string]*fakeReceiveTask{
		"paused.bin":    newFakeReceiveTask(engine.TaskID("rx-paused"), filepath.Join(destRoot, "paused.bin")),
		"inspected.bin": newFakeReceiveTask(engine.TaskID("rx-inspected"), filepath.Join(destRoot, "inspected.bin")),
	}

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return tasks[req.Only[0]], nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]recovery.Operation, len(retainedOp))
			copy(out, retainedOp)
			return recovery.Snapshot{Operations: out}, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			discarded[id]++
			var remaining []recovery.Operation
			for _, op := range retainedOp {
				if op.ID != id {
					remaining = append(remaining, op)
				}
			}
			retainedOp = remaining
			mu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })

	for i, tc := range []struct {
		opID string
		path string
	}{
		{"dl-paused", "paused.bin"},
		{"dl-inspected", "inspected.bin"},
	} {
		if res := app.execute(Request{
			ID:          string(rune('2' + i)),
			Command:     "receive_download",
			OperationID: tc.opID,
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "paths", Paths: []string{tc.path}},
		}); res.Error != nil {
			t.Fatalf("download %s: %+v", tc.opID, res.Error)
		}
		app.mu.Lock()
		app.receives[tc.opID].shareInstance = shareInstance
		app.mu.Unlock()
	}

	tasks["paused.bin"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePaused,
		Value: engine.ReceiveResult{
			Operation:   pausedOpID,
			Destination: filepath.Join(destRoot, "paused.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	tasks["inspected.bin"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePaused,
		Value: engine.ReceiveResult{
			Operation:   inspectedOpID,
			Destination: filepath.Join(destRoot, "inspected.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			}.WithInspectionRequired(),
		},
	})

	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		pausedCount := 0
		for _, r := range s.Receives {
			if (r.OperationID == "dl-paused" || r.OperationID == "dl-inspected") && r.State == ReceiveTransferPaused {
				pausedCount++
			}
		}
		return pausedCount == 2
	})

	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	app.mu.Unlock()

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		retiredBoth := discarded[pausedOpID] == 1 && discarded[retainedOpID] == 1
		mu.Unlock()
		if !retiredBoth {
			return false
		}
		var foundPaused, foundRetained bool
		for _, r := range s.Receives {
			if r.OperationID == retainedViewID(destRoot, retainedOpID) {
				foundRetained = true
				if !r.CanDismiss || r.CanDiscard {
					return false
				}
			}
			if r.OperationID == "dl-paused" {
				foundPaused = true
				if !r.CanDismiss || r.CanDiscard {
					return false
				}
			}
		}
		return foundPaused && foundRetained
	})

	byID := make(map[string]ReceiveView, len(snap.Receives))
	for _, r := range snap.Receives {
		byID[r.OperationID] = r
	}
	pausedView, ok := byID["dl-paused"]
	if !ok || pausedView.State != ReceiveTransferFailed || pausedView.Continuation != ReceiveContinuationShareStopped ||
		pausedView.CompletedBytes != 0 ||
		pausedView.CanResume || pausedView.CanRedownload || pausedView.CanDiscard || !pausedView.CanDismiss {
		t.Fatalf("paused view after share stop = %+v (present=%t)", pausedView, ok)
	}
	retainedView, ok := byID[retainedViewID(destRoot, retainedOpID)]
	if !ok || !retainedView.Retained || retainedView.State != ReceiveTransferPartial ||
		retainedView.Continuation != ReceiveContinuationShareStopped ||
		retainedView.CanResume || retainedView.CanRedownload || retainedView.CanDiscard || !retainedView.CanDismiss ||
		retainedView.PublishedFiles != 12 || retainedView.PublishedBytes != 48_000 ||
		retainedView.CompletedBytes != 48_000 || retainedView.RestartReusableBytes != 0 ||
		retainedView.Destination != filepath.Join(destRoot, "photos") || retainedView.CreatedAt != 0 {
		t.Fatalf("cross-restart retained view after share stop = %+v (present=%t)", retainedView, ok)
	}
	if res := app.execute(Request{ID: "resume-stopped-retained", Command: "receive_resume", OperationID: retainedView.OperationID}); res.Error == nil || res.Error.Code != "share_stopped" {
		t.Fatalf("resume retired cross-restart transfer = %+v, want share_stopped", res.Error)
	}
	if res := app.execute(Request{ID: "redownload-stopped-retained", Command: "receive_redownload", OperationID: retainedView.OperationID}); res.Error == nil || res.Error.Code != "share_stopped" {
		t.Fatalf("redownload retired cross-restart transfer = %+v, want share_stopped", res.Error)
	}
	if res := app.execute(Request{ID: "dismiss-stopped-retained", Command: "receive_dismiss", OperationID: retainedView.OperationID}); res.Error != nil {
		t.Fatalf("dismiss retired cross-restart transfer: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "refresh-after-dismiss", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained after dismiss: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == retainedView.OperationID {
				return false
			}
		}
		return true
	})
	inspectedView, ok := byID["dl-inspected"]
	if !ok || inspectedView.State != ReceiveTransferFailed || inspectedView.Continuation != ReceiveContinuationShareStopped ||
		inspectedView.CanResume || inspectedView.CanRedownload || !inspectedView.CanDiscard || inspectedView.CanDismiss {
		t.Fatalf("inspected view after share stop = %+v (present=%t)", inspectedView, ok)
	}
	if _, ok := byID[retainedViewID(destRoot, attentionOpID)]; !ok {
		t.Fatalf("needs-attention retained op must not be auto-discarded: %+v", snap.Receives)
	}

	mu.Lock()
	defer mu.Unlock()
	if discarded[inspectedOpID] != 0 || discarded[attentionOpID] != 0 {
		t.Fatalf("inspection/attention checkpoints must not be auto-discarded: %v", discarded)
	}
}

func TestDeduplicateInterceptsRetainedAttentionRunningAndDiscarding(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0xd1
	var shareInstance catalog.ShareInstance
	shareInstance[0] = rootID[0]
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()
	selCleanup, _ := transfer.NewPathSelectionRules([]string{"cleanup-dir"})
	selRunning, _ := transfer.NewPathSelectionRules([]string{"running-dir"})
	selDiscarding, _ := transfer.NewPathSelectionRules([]string{"discard-dir"})
	var opCleanup, opRunning, opDiscarding receivecontract.OperationID
	opCleanup[0] = 0xd2
	opRunning[0] = 0xd3
	opDiscarding[0] = 0xd4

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
			t.Fatal("startReceive must not be called when retained op already blocks the target")
			return nil, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{Operations: []recovery.Operation{
				{
					ID: opCleanup, State: recovery.OperationCleanupPending, Attention: recovery.AttentionCleanup,
					Retained: &recovery.RetainedMetadata{
						ShareInstance: shareInstance, DestinationName: "cleanup-dir",
						EntryKind: recovery.OperationKindDirectory, Selection: &selCleanup, StagedBytes: 2_048,
					},
				},
				{
					ID: opRunning, State: recovery.OperationIncomplete, Running: true,
					Retained: &recovery.RetainedMetadata{
						ShareInstance: shareInstance, DestinationName: "running-dir",
						EntryKind: recovery.OperationKindDirectory, Selection: &selRunning, StagedBytes: 1_024,
					},
				},
				{
					ID: opDiscarding, State: recovery.OperationIncomplete,
					Retained: &recovery.RetainedMetadata{
						ShareInstance: shareInstance, DestinationName: "discard-dir",
						EntryKind: recovery.OperationKindDirectory, Selection: &selDiscarding,
					},
				},
			}}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 3 })

	app.mu.Lock()
	app.retainedDiscards[retainedViewID(destRoot, opDiscarding)] = struct{}{}
	app.mu.Unlock()

	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	resCleanup := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-cleanup",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"cleanup-dir"}},
	})
	if resCleanup.Error == nil || resCleanup.Error.Code != "output_needs_attention" ||
		resCleanup.Error.EngineCode != string(engine.FailureOutputNeedsAttention) {
		t.Fatalf("cleanup-pending dedup error = %+v, want output_needs_attention", resCleanup.Error)
	}

	resRunning := app.execute(Request{
		ID: "4", Command: "receive_download", OperationID: "dl-running",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"running-dir"}},
	})
	if resRunning.Error == nil || resRunning.Error.Code != "output_operation_already_running" ||
		resRunning.Error.EngineCode != string(engine.FailureOutputOperationAlreadyRunning) {
		t.Fatalf("running dedup error = %+v, want output_operation_already_running", resRunning.Error)
	}

	resDiscarding := app.execute(Request{
		ID: "5", Command: "receive_download", OperationID: "dl-discard",
		Receive: &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"discard-dir"}},
	})
	if resDiscarding.Error == nil {
		t.Fatal("discarding dedup must reject while discard is in flight")
	}
	for op, reply := range map[receivecontract.OperationID]Message{
		opCleanup: resCleanup, opRunning: resRunning, opDiscarding: resDiscarding,
	} {
		want := ReceiveBlocker{TransferID: retainedViewID(destRoot, op), ReceiveOperationID: encodeIdentity(op[:]), Revision: openSnap.Revision}
		if reply.DownloadTransferID != "" || reply.ReceiveBlocker == nil || *reply.ReceiveBlocker != want {
			t.Fatalf("rejection %s: accepted=%q blocker=%+v, want %+v", reply.ID, reply.DownloadTransferID, reply.ReceiveBlocker, want)
		}
	}
	if got := len(app.snapshot().Receives); got != 3 {
		t.Fatalf("deduplicated rejections must not add duplicate rows: got %d", got)
	}
}

func TestShareStopConvergesPausedAndActiveTransfersByPublishedFiles(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()

	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xf1
	var pausedDirOpID, retainedFileOpID, activeDirOpID, activeFileOpID, faultDirOpID receivecontract.OperationID
	pausedDirOpID[0] = 0xf2
	retainedFileOpID[0] = 0xf3
	activeDirOpID[0] = 0xf4
	activeFileOpID[0] = 0xf5
	faultDirOpID[0] = 0xf6

	fileSel, err := transfer.NewPathSelectionRules([]string{"movie.mp4"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}

	var (
		mu         sync.Mutex
		retainedOp = []recovery.Operation{{
			ID:    retainedFileOpID,
			State: recovery.OperationResumable,
			Retained: &recovery.RetainedMetadata{
				ShareInstance:     shareInstance,
				DestinationName:   "movie.mp4",
				PhysicalName:      "movie.mp4",
				EntryKind:         recovery.OperationKindFile,
				Selection:         &fileSel,
				StagedBytes:       2_048,
				PartialTotalBytes: 8_192,
			},
		}}
	)
	tasks := map[string]*fakeReceiveTask{
		"paused-dir":  newFakeReceiveTask(engine.TaskID("rx-pdir"), filepath.Join(destRoot, "paused-dir")),
		"cancelled":   newFakeReceiveTask(engine.TaskID("rx-can"), filepath.Join(destRoot, "cancelled")),
		"fault-dir":   newFakeReceiveTask(engine.TaskID("rx-fdir"), filepath.Join(destRoot, "fault-dir")),
		"active-dir":  newFakeReceiveTask(engine.TaskID("rx-adir"), filepath.Join(destRoot, "active-dir")),
		"active-file": newFakeReceiveTask(engine.TaskID("rx-afile"), filepath.Join(destRoot, "active-file")),
	}
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return tasks[req.Only[0]], nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]recovery.Operation, len(retainedOp))
			copy(out, retainedOp)
			return recovery.Snapshot{Operations: out}, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			var remaining []recovery.Operation
			for _, op := range retainedOp {
				if op.ID != id {
					remaining = append(remaining, op)
				}
			}
			retainedOp = remaining
			mu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "0", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 1 })

	for i, tc := range []struct {
		opID string
		path string
	}{
		{"dl-pdir", "paused-dir"},
		{"dl-can", "cancelled"},
		{"dl-fdir", "fault-dir"},
		{"dl-adir", "active-dir"},
		{"dl-afile", "active-file"},
	} {
		if res := app.execute(Request{
			ID:          string(rune('1' + i)),
			Command:     "receive_download",
			OperationID: tc.opID,
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "paths", Paths: []string{tc.path}},
		}); res.Error != nil {
			t.Fatalf("download %s: %+v", tc.opID, res.Error)
		}
		app.mu.Lock()
		app.receives[tc.opID].shareInstance = shareInstance
		app.mu.Unlock()
	}

	// 1) Clean paused directory with published files + staged bytes.
	tasks["paused-dir"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePaused,
		Value: engine.ReceiveResult{
			Operation:   pausedDirOpID,
			Destination: filepath.Join(destRoot, "paused-dir"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 10,
					DiscoveredBytes: 100_000,
					PublishedFiles:  4,
					PublishedBytes:  40_000,
					VerifiedBytes:   50_000,
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	// 2) Cancelled transfer must remain Cancelled after share stop.
	tasks["cancelled"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeCancelled,
		Value:   engine.ReceiveResult{Destination: filepath.Join(destRoot, "cancelled")},
	})
	// 3) Fault-paused directory with published files + disk full must become Failed and keep error.
	tasks["fault-dir"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome:      engine.OutcomePaused,
		FailureClass: engine.FailureLocal,
		Err:          errors.New("disk full"),
		Value: engine.ReceiveResult{
			Operation:   faultDirOpID,
			Destination: filepath.Join(destRoot, "fault-dir"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					PublishedFiles: 2,
					PublishedBytes: 10_000,
					VerifiedBytes:  12_000,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})

	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		var pdir, can, fdir bool
		for _, r := range s.Receives {
			switch r.OperationID {
			case "dl-pdir":
				pdir = r.State == ReceiveTransferPaused
			case "dl-can":
				can = r.State == ReceiveTransferCancelled
			case "dl-fdir":
				fdir = r.State == ReceiveTransferPaused
			}
		}
		return pdir && can && fdir
	})

	// 4) Active directory hits pure ShareStopped with engine-discarded scratch -> Partial + publishedBytes.
	tasks["active-dir"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureNetwork,
		Value: engine.ReceiveResult{
			Operation:     activeDirOpID,
			ShareInstance: shareInstance,
			Destination:   filepath.Join(destRoot, "active-dir"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 8,
					DiscoveredBytes: 80_000,
					PublishedFiles:  5,
					PublishedBytes:  25_000,
					VerifiedBytes:   30_000,
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionDiscarded,
				Reason:    engine.ReceiveRecoveryTransferFailure,
				ShareStop: engine.ReceiveShareStopSender,
			},
		},
	})
	// 5) Active single file hits pure ShareStopped with engine-discarded scratch -> Failed + 0 completedBytes.
	tasks["active-file"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureNetwork,
		Value: engine.ReceiveResult{
			Operation:     activeFileOpID,
			ShareInstance: shareInstance,
			Destination:   filepath.Join(destRoot, "active-file"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 1,
					DiscoveredBytes: 10_000,
					VerifiedBytes:   4_000,
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
				},
			},
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionDiscarded,
				Reason:    engine.ReceiveRecoveryTransferFailure,
				ShareStop: engine.ReceiveShareStopSender,
			},
		},
	})

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		ready := 0
		for _, r := range s.Receives {
			if r.CanDismiss && r.Continuation == ReceiveContinuationShareStopped {
				ready++
			}
		}
		return ready == 6
	})

	byID := make(map[string]ReceiveView, len(snap.Receives))
	for _, r := range snap.Receives {
		byID[r.OperationID] = r
	}
	if pdir := byID["dl-pdir"]; pdir.State != ReceiveTransferPartial || pdir.CompletedBytes != 40_000 || pdir.Error != nil {
		t.Fatalf("clean paused dir after share stop = %+v, want Partial with publishedBytes", pdir)
	}
	if can := byID["dl-can"]; can.State != ReceiveTransferCancelled {
		t.Fatalf("cancelled transfer must stay Cancelled after share stop: %+v", can)
	}
	if fdir := byID["dl-fdir"]; fdir.State != ReceiveTransferFailed || fdir.Error == nil || fdir.Error.Message != "disk full" {
		t.Fatalf("fault-paused dir after share stop = %+v, want Failed preserving disk full", fdir)
	}
	if retFile := byID[retainedViewID(destRoot, retainedFileOpID)]; retFile.State != ReceiveTransferFailed || retFile.CompletedBytes != 0 || !retFile.CanDismiss {
		t.Fatalf("cross-restart single file after share stop = %+v, want Failed with 0 completedBytes", retFile)
	}
	if adir := byID["dl-adir"]; adir.State != ReceiveTransferPartial || adir.CompletedBytes != 25_000 || adir.CanDiscard || !adir.CanDismiss {
		t.Fatalf("active dir after pure share stop = %+v, want Partial with publishedBytes", adir)
	}
	if afile := byID["dl-afile"]; afile.State != ReceiveTransferFailed || afile.CompletedBytes != 0 || afile.CanDiscard || !afile.CanDismiss {
		t.Fatalf("active file after pure share stop = %+v, want Failed with 0 completedBytes", afile)
	}
	if !isPureShareStopFailure(
		&receiveTransferRecord{continuation: ReceiveContinuationShareStopped},
		&engine.TaskResult[engine.ReceiveResult]{FailureClass: engine.FailureNetwork},
		&Failure{Code: "receive_failed", EngineCode: string(engine.FailureShareStopped)},
	) {
		t.Fatal("expected engine share_stopped network failure to qualify as pure share stop")
	}
	if isPureShareStopFailure(
		&receiveTransferRecord{continuation: ReceiveContinuationShareStopped},
		&engine.TaskResult[engine.ReceiveResult]{FailureClass: engine.FailureLocal},
		&Failure{Code: "receive_failed", EngineCode: string(engine.FailureShareStopped)},
	) {
		t.Fatal("local failure class must not be treated as pure share stop")
	}
}
