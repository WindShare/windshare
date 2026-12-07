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
		OperationID: retainedViewID(retainedOpID),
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
				Reason:    engine.ReceiveRecoveryNeedsInspection,
			},
		},
	})

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})
	rx := snap.Receives[0]
	if rx.CanResume || !rx.CanRedownload || !rx.CanDiscard {
		t.Fatalf("non-retryable OutcomePaused must not allow resume: %+v", rx)
	}
	if res := app.execute(Request{ID: "2", Command: "receive_resume", OperationID: "dl-nonretry"}); res.Error == nil {
		t.Fatalf("expected receive_resume to reject non-retryable paused transfer")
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
				Retention:      engine.ReceiveRetentionDiscarded,
				Reason:         engine.ReceiveRecoverySourceChanged,
				HasSourceDrift: true,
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
	app.mu.Lock()
	rules, _ := transfer.NewSelectionRules(true, nil)
	deduped, dedupErr := app.deduplicateReceiveDownloadLocked(
		"dl-drift-2", "", nil, shareInstance, app.receives["dl-drift"].capability,
		engine.ConnectivityAuto, destRoot, rules,
	)
	app.mu.Unlock()
	if !deduped || dedupErr == nil {
		t.Fatalf("deduplicate exhausted source-drift transfer = (%t, %v), want rejection", deduped, dedupErr)
	}
	if reqErr, ok := dedupErr.(requestError); !ok || reqErr.code != "receive_needs_new_link" {
		t.Fatalf("deduplicate error = %#v, want requestError{code: receive_needs_new_link}", dedupErr)
	}

	// Stopping the share afterwards must transition Continuation to ShareStopped without
	// leaving a stale error field.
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
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID) (recovery.DiscardReport, error) {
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
				Reason:    engine.ReceiveRecoveryNeedsInspection,
			},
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
			if r.OperationID == retainedViewID(retainedOpID) {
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
	if !ok || pausedView.Continuation != ReceiveContinuationShareStopped ||
		pausedView.CanResume || pausedView.CanRedownload || pausedView.CanDiscard || !pausedView.CanDismiss {
		t.Fatalf("paused view after share stop = %+v (present=%t)", pausedView, ok)
	}
	retainedView, ok := byID[retainedViewID(retainedOpID)]
	if !ok || !retainedView.Retained || retainedView.State != ReceiveTransferPaused ||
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
	if !ok || inspectedView.Continuation != ReceiveContinuationShareStopped ||
		inspectedView.CanResume || inspectedView.CanRedownload || !inspectedView.CanDiscard || inspectedView.CanDismiss {
		t.Fatalf("inspected view after share stop = %+v (present=%t)", inspectedView, ok)
	}
	if _, ok := byID[retainedViewID(attentionOpID)]; !ok {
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
	for _, ret := range app.retainedOps {
		if ret.opID == opDiscarding {
			ret.discarding = true
		}
	}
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
	if got := len(app.snapshot().Receives); got != 3 {
		t.Fatalf("deduplicated rejections must not add duplicate rows: got %d", got)
	}
}

func TestBlockedPreparationReconcilesAtomicallyIntoAuthoritativeRetainedOp(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xe1
	var blockingOp receivecontract.OperationID
	blockingOp[0] = 0xe2
	selection, _ := transfer.NewPathSelectionRules([]string{"photos"})

	var (
		mu             sync.Mutex
		scanCall       int
		releaseScan    = make(chan struct{})
		scanStarted    = make(chan struct{})
		diskOperations []recovery.Operation
	)
	task := newFakeReceiveTask(engine.TaskID("rx-blocked"), destRoot)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			scanCall++
			call := scanCall
			mu.Unlock()
			if call == 2 {
				close(scanStarted)
				<-releaseScan
			}
			mu.Lock()
			defer mu.Unlock()
			out := make([]recovery.Operation, len(diskOperations))
			copy(out, diskOperations)
			return recovery.Snapshot{Operations: out}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// Establish retainedRoot with an initially empty scan (simulating CLI creating the
	// cleanup-pending operation afterwards).
	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("initial refresh: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(_ Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return scanCall >= 1
	})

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
		ID: "2", Command: "receive_download", OperationID: "dl-race",
		Receive: &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	app.mu.Lock()
	app.receives["dl-race"].shareInstance = shareInstance
	app.mu.Unlock()

	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("existing operation needs attention"),
		Value: engine.ReceiveResult{
			BlockingOperation: blockingOp,
			OutputAttention:   recovery.AttentionCleanup,
			Destination:       destRoot,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryNeedsInspection,
			},
		},
	})

	// While the reconciliation scan is still running, Transfers must NOT flash a
	// duplicate Failed shell; the attempt stays Preparing until scan completes.
	<-scanStarted
	mid := app.snapshot()
	if len(mid.Receives) != 1 || mid.Receives[0].OperationID != "dl-race" || mid.Receives[0].State != ReceiveTransferPreparing {
		t.Fatalf("mid-reconcile snapshot = %+v, want single Preparing attempt", mid.Receives)
	}

	close(releaseScan)
	finalSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Retained
	})
	ret := finalSnap.Receives[0]
	if ret.OperationID != retainedViewID(blockingOp) || ret.State != ReceiveTransferFailed ||
		ret.Attention != "cleanup_pending" || !ret.CanDiscard || ret.CanDismiss ||
		ret.PublishedFiles != 3 || ret.CompletedBytes != 5_120 {
		t.Fatalf("reconciled view = %+v, want single authoritative cleanup_pending retained row", ret)
	}
}

func TestBlockedPreparationFallbackWhenOutsideRetainedRootOrScanMisses(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	retainedDir := t.TempDir()
	otherDir := t.TempDir()
	var blockingOther, blockingMissing receivecontract.OperationID
	blockingOther[0] = 0xf1
	blockingMissing[0] = 0xf2
	selection, _ := transfer.NewPathSelectionRules([]string{"other"})

	var (
		mu        sync.Mutex
		scanErr   error
		otherDisk []recovery.Operation
	)
	tasks := map[string]*fakeReceiveTask{
		"other":   newFakeReceiveTask(engine.TaskID("rx-other"), otherDir),
		"missing": newFakeReceiveTask(engine.TaskID("rx-missing"), retainedDir),
	}
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return tasks[req.Only[0]], nil
		},
		listRetainedReceives: func(_ context.Context, root string) (recovery.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			if scanErr != nil {
				return recovery.Snapshot{}, scanErr
			}
			if sameDestinationRoot(root, otherDir) {
				out := make([]recovery.Operation, len(otherDisk))
				copy(out, otherDisk)
				return recovery.Snapshot{Operations: out}, nil
			}
			return recovery.Snapshot{}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: retainedDir}}); res.Error != nil {
		t.Fatalf("refresh: %+v", res.Error)
	}

	// 1. Destination outside retainedRoot: keeps Failed fallback visible (non-retryable for NeedsInspection).
	if res := app.execute(Request{
		ID: "2", Command: "receive_download", OperationID: "dl-other",
		Receive: &ReceiveInput{URL: fullURL, Destination: otherDir, SelectionMode: "paths", Paths: []string{"other"}},
	}); res.Error != nil {
		t.Fatalf("download other: %+v", res.Error)
	}
	tasks["other"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("needs attention"),
		Value: engine.ReceiveResult{
			BlockingOperation: blockingOther,
			Destination:       otherDir,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryNeedsInspection,
			},
		},
	})
	otherSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-other" && s.Receives[0].State == ReceiveTransferFailed
	})
	if otherSnap.Receives[0].CanResume || !otherSnap.Receives[0].CanDismiss {
		t.Fatalf("non-retainedRoot fallback view = %+v, want Failed with CanResume=false CanDismiss=true", otherSnap.Receives[0])
	}

	// 2. Destination inside retainedRoot, but retained scan fails: must settle to Failed, never hang in Preparing.
	mu.Lock()
	scanErr = errors.New("scan io error")
	mu.Unlock()
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-missing",
		Receive: &ReceiveInput{URL: fullURL, Destination: retainedDir, SelectionMode: "paths", Paths: []string{"missing"}},
	}); res.Error != nil {
		t.Fatalf("download missing: %+v", res.Error)
	}
	tasks["missing"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("already running"),
		Value: engine.ReceiveResult{
			BlockingOperation: blockingMissing,
			Destination:       retainedDir,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionNone,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-missing" && r.State == ReceiveTransferFailed && r.CanResume {
				return true
			}
		}
		return false
	})

	// 3. Switching retainedRoot to otherDir later loads blockingOther and retires the old Failed shell.
	mu.Lock()
	scanErr = nil
	otherDisk = []recovery.Operation{{
		ID: blockingOther, State: recovery.OperationNeedsAttention, Attention: recovery.AttentionDestination,
		Retained: &recovery.RetainedMetadata{
			DestinationName: "other", EntryKind: recovery.OperationKindDirectory, Selection: &selection,
		},
	}}
	mu.Unlock()
	if res := app.execute(Request{ID: "4", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: otherDir}}); res.Error != nil {
		t.Fatalf("switch retainedRoot: %+v", res.Error)
	}
	switchedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		hasRet := false
		for _, r := range s.Receives {
			if r.OperationID == "dl-other" {
				return false
			}
			if r.OperationID == retainedViewID(blockingOther) {
				hasRet = true
			}
		}
		return hasRet
	})
	if len(switchedSnap.Receives) != 2 {
		t.Fatalf("expected dl-missing fallback + blockingOther retained after root switch, got %+v", switchedSnap.Receives)
	}
}
