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
	"github.com/windshare/windshare/engine/output"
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
				Retention:      engine.ReceiveRetentionCheckpoints,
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
		rx.CanResume || rx.CanRedownload || !rx.CanDiscard || rx.CanDismiss {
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
	// leaving a stale error field, matching cross-restart retained projection.
	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	stoppedSnap := app.snapshotLocked()
	app.mu.Unlock()
	stopped := stoppedSnap.Receives[0]
	if stopped.State != ReceiveTransferPartial || stopped.Continuation != ReceiveContinuationShareStopped ||
		!stopped.HasSourceDrift || stopped.Error != nil || stopped.RestartReusableBytes != 0 ||
		stopped.CanResume || stopped.CanRedownload || !stopped.CanDiscard {
		t.Fatalf("drift then share-stopped view = %+v", stopped)
	}
	logMu.Lock()
	sawStoppedLog := len(loggedContinuations) > 0 && loggedContinuations[len(loggedContinuations)-1] == ReceiveContinuationShareStopped
	logMu.Unlock()
	if !sawStoppedLog {
		t.Fatalf("expected host.receive_state log for Continuation -> share_stopped, got %v", loggedContinuations)
	}
}

func TestSourceChangedPreparationFailureAndShareStopPreservesLocalErrors(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xc1

	tasks := map[string]*fakeReceiveTask{
		"dl-prep-drift": newFakeReceiveTask(engine.TaskID("rx-prep-drift"), destRoot),
		"dl-local-err":  newFakeReceiveTask(engine.TaskID("rx-local-err"), destRoot),
	}
	order := []string{"dl-prep-drift", "dl-local-err"}
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			if len(req.Only) != 1 {
				return nil, errors.New("unexpected receive selection")
			}
			return tasks[req.Only[0]], nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	for i, opID := range order {
		if res := app.execute(Request{
			ID:          string(rune('1' + i)),
			Command:     "receive_download",
			OperationID: opID,
			Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "paths", Paths: []string{opID}},
		}); res.Error != nil {
			t.Fatalf("download %s: %+v", opID, res.Error)
		}
		app.mu.Lock()
		app.receives[opID].shareInstance = shareInstance
		app.mu.Unlock()
	}

	// Preparation hitting persisted ErrSourceChanged settles as Failed (no transfer
	// progress or checkpoint owned) with Continuation=SourceChanged and Error=nil.
	tasks["dl-prep-drift"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     output.ErrSourceChanged,
		Value: engine.ReceiveResult{
			Destination: destRoot,
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention:      engine.ReceiveRetentionNone,
				Reason:         engine.ReceiveRecoverySourceChanged,
				HasSourceDrift: true,
			},
		},
	})
	tasks["dl-local-err"].finish(engine.TaskResult[engine.ReceiveResult]{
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

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		if len(s.Receives) != 2 {
			return false
		}
		for _, r := range s.Receives {
			if r.State != ReceiveTransferFailed {
				return false
			}
		}
		return true
	})
	find := func(s Snapshot, id string) ReceiveView {
		for _, r := range s.Receives {
			if r.OperationID == id {
				return r
			}
		}
		t.Fatalf("missing receive %s in %+v", id, s.Receives)
		return ReceiveView{}
	}
	prepDrift := find(snap, "dl-prep-drift")
	if prepDrift.State != ReceiveTransferFailed || prepDrift.Continuation != ReceiveContinuationSourceChanged ||
		!prepDrift.HasSourceDrift || prepDrift.Error != nil || prepDrift.RestartReusableBytes != 0 ||
		prepDrift.CanResume || prepDrift.CanRedownload || prepDrift.CanDiscard || !prepDrift.CanDismiss {
		t.Fatalf("preparation source-changed view = %+v", prepDrift)
	}

	// Subsequent share stop must NOT erase an unrelated local failure error.
	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	stoppedSnap := app.snapshotLocked()
	app.mu.Unlock()
	localErr := find(stoppedSnap, "dl-local-err")
	if localErr.Continuation != ReceiveContinuationShareStopped || localErr.CanResume || localErr.CanRedownload ||
		localErr.Error == nil || localErr.Error.Message != "disk full" {
		t.Fatalf("local error after share stop = %+v", localErr)
	}
}

func TestRetainedSourceChangedPreservesContinuationAndBlocksResumeAcrossRestart(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	rootID[0] = 0xb1
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID},
	})
	destRoot := t.TempDir()

	var retainedOpID receivecontract.OperationID
	retainedOpID[0] = 0xb2
	var shareInstance catalog.ShareInstance
	shareInstance[0] = rootID[0]
	selection, err := transfer.NewPathSelectionRules([]string{"photos"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			t.Fatal("startReceive must not be called for retained source-changed download")
			return nil, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{
				Operations: []recovery.Operation{{
					ID:    retainedOpID,
					State: recovery.OperationSourceChanged,
					Retained: &recovery.RetainedMetadata{
						ShareInstance:   shareInstance,
						DestinationName: "photos",
						EntryKind:       recovery.OperationKindDirectory,
						Selection:       &selection,
						PublishedFiles:  3,
						PublishedBytes:  4_096,
						StagedBytes:     1_024,
					},
				}},
			}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Retained
	})
	ret := snap.Receives[0]
	if ret.State != ReceiveTransferPartial || ret.Continuation != ReceiveContinuationSourceChanged ||
		!ret.HasSourceDrift || ret.CanResume || ret.CanRedownload || !ret.CanDiscard ||
		ret.CompletedBytes != 5_120 || ret.RestartReusableBytes != 0 {
		t.Fatalf("retained source-changed view = %+v", ret)
	}

	if res := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL, Connectivity: "auto"}}); res.Error != nil {
		t.Fatalf("open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	sid := openSnap.ReceiveSession.SessionID

	if res := app.execute(Request{ID: "3", Command: "receive_resume", OperationID: retainedViewID(retainedOpID)}); res.Error == nil || res.Error.Code != "receive_needs_new_link" {
		t.Fatalf("resume retained source-changed error = %+v, want receive_needs_new_link", res.Error)
	}
	if res := app.execute(Request{
		ID:          "4",
		Command:     "receive_download",
		OperationID: "dl-dup",
		Receive:     &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"photos"}},
	}); res.Error == nil || res.Error.Code != "receive_needs_new_link" {
		t.Fatalf("download matching retained source-changed error = %+v, want receive_needs_new_link", res.Error)
	}
}
