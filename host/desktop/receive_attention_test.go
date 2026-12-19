package desktop

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestUnverifiedCheckpointDoesNotInflateReceiveProgress(t *testing.T) {
	const root = "downloads"
	op := recovery.Operation{
		ID: receivecontract.OperationID{1}, State: recovery.OperationIncomplete,
		Retained: &recovery.RetainedMetadata{
			EntryKind: recovery.OperationKindFile, PartialFiles: 1,
			UnverifiedBytes: 5, PartialTotalBytes: 10,
		},
	}
	app := &Application{}
	refresh := func() {
		app.applyRetainedSnapshotLocked(root, recovery.Snapshot{Operations: []recovery.Operation{op}})
	}
	check := func(saved, unverified uint64) {
		t.Helper()
		views := app.projectReceivesLocked()
		if len(views) != 1 || !views[0].CanDiscard || views[0].CheckpointProgress != checkpointPresent ||
			views[0].UnverifiedBytes != unverified ||
			views[0].CompletedBytes != 0 || views[0].PendingResumeBytes != saved || views[0].RestartReusableBytes != saved || views[0].DiscoveredBytes != 10 {
			t.Fatalf("expected %d saved, %d unverified, got %+v", saved, unverified, views)
		}
	}
	refresh()
	check(0, 5)
	tr := app.claimRetainedLocked(app.retainedOps[retainedViewID(root, op.ID)])
	tr.state = ReceiveTransferPaused
	app.receives = map[string]*receiveTransferRecord{tr.id: tr}
	check(0, 5)

	// CLI retries may restore or invalidate a checkpoint while the desktop is idle.
	op.State = recovery.OperationResumable
	op.Retained.StagedBytes, op.Retained.UnverifiedBytes = 5, 0
	refresh()
	check(5, 0)
	op.State = recovery.OperationIncomplete
	op.Retained.StagedBytes, op.Retained.UnverifiedBytes = 0, 5
	refresh()
	check(0, 5)
}

func TestInMemoryReceiveDiscardCleanupPendingProjectsAttentionAndAllowsRetry(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xd1
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xd2

	var (
		mu               sync.Mutex
		discardCalls     int
		loggedAttentions []string
	)
	task := newFakeReceiveTask(engine.TaskID("rx-clean"), filepath.Join(destRoot, "archive.bin"))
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
			if attn, ok := fields["attention"].(string); ok && attn != "" {
				mu.Lock()
				loggedAttentions = append(loggedAttentions, attn)
				mu.Unlock()
			}
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			discardCalls++
			call := discardCalls
			mu.Unlock()
			if call == 1 {
				// Mirror real osfs native Discard: returns DiscardCleanupPending alongside the OS removal error.
				return recovery.DiscardReport{
					ID:        id,
					Status:    recovery.DiscardCleanupPending,
					Attention: recovery.AttentionCleanup,
				}, errors.New("sharing violation")
			}
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-clean",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	app.mu.Lock()
	app.receives["dl-clean"].shareInstance = shareInstance
	app.mu.Unlock()

	task.updateProgress(10_000, 4_000, 4_000, 0, engine.ContentPathRelay)
	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomePaused,
		Value: engine.ReceiveResult{
			Operation:   opID,
			Destination: filepath.Join(destRoot, "archive.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused && s.Receives[0].CanDiscard
	})

	if res := app.execute(Request{ID: "2", Command: "receive_discard", OperationID: "dl-clean"}); res.Error != nil {
		t.Fatalf("first discard: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Attention == receiveAttentionCleanupPending
	})
	rx := snap.Receives[0]
	if rx.State != ReceiveTransferFailed || rx.CanResume || rx.CanRedownload || !rx.CanDiscard || rx.CanDismiss ||
		rx.RestartReusableBytes != 0 || rx.Error != nil ||
		rx.CleanupError == nil || rx.CleanupError.Code != receiveDiscardCleanupPendingCode ||
		rx.CleanupScope != receiveCleanupScopeOutput {
		t.Fatalf("in-memory cleanup_pending view = %+v", rx)
	}

	for _, req := range []Request{
		{ID: "3", Command: "receive_resume", OperationID: "dl-clean"},
		{ID: "4", Command: "receive_redownload", OperationID: "dl-clean"},
	} {
		res := app.execute(req)
		if res.Error == nil || res.Error.Code != "output_needs_attention" {
			t.Fatalf("command %s error = %+v, want output_needs_attention", req.Command, res.Error)
		}
	}

	app.mu.Lock()
	rules, _ := transfer.NewSelectionRules(true, nil)
	ownerID, dedupErr := app.deduplicateReceiveDownloadLocked(
		"dl-clean-2", "", nil, shareInstance, app.receives["dl-clean"].capability,
		engine.ConnectivityAuto, destRoot, rules,
	)
	app.mu.Unlock()
	if ownerID != "" || dedupErr == nil {
		t.Fatalf("deduplicate cleanup_pending transfer = (%q, %v), want rejection", ownerID, dedupErr)
	}
	if reqErr, ok := dedupErr.(requestError); !ok || reqErr.code != "output_needs_attention" {
		t.Fatalf("deduplicate error = %#v, want output_needs_attention", dedupErr)
	}

	mu.Lock()
	sawAttentionLog := len(loggedAttentions) > 0 && loggedAttentions[len(loggedAttentions)-1] == receiveAttentionCleanupPending
	mu.Unlock()
	if !sawAttentionLog {
		t.Fatalf("expected host.receive_state log with attention=%q, got %v", receiveAttentionCleanupPending, loggedAttentions)
	}

	if res := app.execute(Request{ID: "5", Command: "receive_discard", OperationID: "dl-clean"}); res.Error != nil {
		t.Fatalf("retry discard: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 0
	})
}

func TestShareStopAutoRetireCleanupPendingSetsAttentionAndPreservesLocalError(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xd3
	var pausedOpID, failedOpID receivecontract.OperationID
	pausedOpID[0] = 0xd4
	failedOpID[0] = 0xd5

	tasks := map[string]*fakeReceiveTask{
		"paused.bin": newFakeReceiveTask(engine.TaskID("rx-p"), filepath.Join(destRoot, "paused.bin")),
		"failed.bin": newFakeReceiveTask(engine.TaskID("rx-f"), filepath.Join(destRoot, "failed.bin")),
	}
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return tasks[req.Only[0]], nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			return recovery.DiscardReport{
				ID:        id,
				Status:    recovery.DiscardCleanupPending,
				Attention: recovery.AttentionCleanup,
			}, errors.New("file in use")
		},
	})
	t.Cleanup(func() { _ = app.close() })

	for i, tc := range []struct {
		opID string
		path string
	}{
		{"dl-paused", "paused.bin"},
		{"dl-failed", "failed.bin"},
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
	tasks["failed.bin"].finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("disk full"),
		Value: engine.ReceiveResult{
			Operation:   failedOpID,
			Destination: filepath.Join(destRoot, "failed.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 2 && s.Receives[0].CanDiscard && s.Receives[1].CanDiscard
	})

	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	app.mu.Unlock()

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		if len(s.Receives) != 2 {
			return false
		}
		for _, r := range s.Receives {
			if r.Attention != receiveAttentionCleanupPending || !r.CanDiscard {
				return false
			}
		}
		return true
	})
	byID := make(map[string]ReceiveView, len(snap.Receives))
	for _, r := range snap.Receives {
		byID[r.OperationID] = r
	}
	paused := byID["dl-paused"]
	if paused.Continuation != ReceiveContinuationShareStopped || paused.State != ReceiveTransferFailed ||
		paused.Error != nil || paused.CleanupError == nil || paused.CleanupError.Code != "discard_cleanup_pending" ||
		paused.CleanupScope != receiveCleanupScopeOutput || paused.RestartReusableBytes != 0 {
		t.Fatalf("paused after failed stop auto-retire = %+v", paused)
	}
	failed := byID["dl-failed"]
	if failed.Continuation != ReceiveContinuationShareStopped || failed.State != ReceiveTransferFailed ||
		failed.Error == nil || failed.Error.Message != "disk full" ||
		failed.CleanupError == nil || failed.CleanupError.Code != "discard_cleanup_pending" ||
		failed.CleanupScope != receiveCleanupScopeOutput || failed.RestartReusableBytes != 0 {
		t.Fatalf("failed after failed stop auto-retire must preserve local error and orthogonal cleanup error = %+v", failed)
	}
}

func TestShareStopAutoRetireDiscardErrorPreservesLocalErrorInCleanupSlot(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xd9
	var opID receivecontract.OperationID
	opID[0] = 0xda

	task := newFakeReceiveTask(engine.TaskID("rx-f-err"), filepath.Join(destRoot, "failed.bin"))
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, _ receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			return recovery.DiscardReport{}, errors.New("access denied")
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-failed",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	app.mu.Lock()
	app.receives["dl-failed"].shareInstance = shareInstance
	app.mu.Unlock()

	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("disk full"),
		Value: engine.ReceiveResult{
			Operation:   opID,
			Destination: filepath.Join(destRoot, "failed.bin"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].CanDiscard
	})

	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	app.mu.Unlock()

	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].CleanupError != nil
	})
	rx := snap.Receives[0]
	if rx.Continuation != ReceiveContinuationShareStopped || rx.State != ReceiveTransferFailed ||
		rx.Error == nil || rx.Error.Message != "disk full" ||
		rx.CleanupError.Code != "discard_failed" || rx.CleanupScope != receiveCleanupScopeOutput || !rx.CanDiscard {
		t.Fatalf("auto-retire discard failure view = %+v", rx)
	}
}

func TestRedownloadPreDiscardCleanupPendingStopsInsteadOfLaunchingFreshDownload(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0xd6

	var (
		mu         sync.Mutex
		startCalls int
	)
	task := newFakeReceiveTask(engine.TaskID("rx-rd"), filepath.Join(destRoot, "data.bin"))
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			startCalls++
			mu.Unlock()
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			return recovery.DiscardReport{
				ID:        id,
				Status:    recovery.DiscardCleanupPending,
				Attention: recovery.AttentionCleanup,
			}, errors.New("locked")
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "dl-rd",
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
			},
		},
	})
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].CanRedownload
	})

	if res := app.execute(Request{ID: "2", Command: "receive_redownload", OperationID: "dl-rd"}); res.Error != nil {
		t.Fatalf("redownload: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Attention == receiveAttentionCleanupPending
	})
	rx := snap.Receives[0]
	if rx.State != ReceiveTransferFailed || rx.CanResume || rx.CanRedownload || !rx.CanDiscard ||
		rx.Error != nil || rx.CleanupError == nil || rx.CleanupError.Code != receiveDiscardCleanupPendingCode ||
		rx.CleanupScope != receiveCleanupScopeOutput {
		t.Fatalf("redownload cleanup_pending view = %+v", rx)
	}
	mu.Lock()
	defer mu.Unlock()
	if startCalls != 1 {
		t.Fatalf("startReceive calls = %d, want 1 (must not launch fresh redownload over cleanup_pending)", startCalls)
	}
}

func TestRetainedScanMirrorsCleanupPendingOntoOwnedInMemoryTransferAndRetainedDiscardHandlesErrorWithReport(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	var ownedOpID, retainedOpID receivecontract.OperationID
	ownedOpID[0] = 0xd7
	retainedOpID[0] = 0xd8

	var (
		mu          sync.Mutex
		retainedOps []recovery.Operation
	)
	task := newFakeReceiveTask(engine.TaskID("rx-owned"), filepath.Join(destRoot, "dir"))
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
			defer mu.Unlock()
			out := make([]recovery.Operation, len(retainedOps))
			copy(out, retainedOps)
			return recovery.Snapshot{Operations: out}, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			for i := range retainedOps {
				if retainedOps[i].ID == id {
					retainedOps[i].State = recovery.OperationCleanupPending
					retainedOps[i].Attention = recovery.AttentionCleanup
				}
			}
			mu.Unlock()
			return recovery.DiscardReport{
				ID:        id,
				Status:    recovery.DiscardCleanupPending,
				Attention: recovery.AttentionCleanup,
			}, errors.New("handle busy")
		},
	})
	t.Cleanup(func() { _ = app.close() })

	mu.Lock()
	retainedOps = []recovery.Operation{
		{
			ID:    retainedOpID,
			State: recovery.OperationResumable,
			Retained: &recovery.RetainedMetadata{
				DestinationName: "old.bin",
				EntryKind:       recovery.OperationKindFile,
				StagedBytes:     2_048,
			},
		},
	}
	mu.Unlock()
	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == retainedViewID(destRoot, retainedOpID)
	})

	// 1. Cross-restart retained discard returning BOTH DiscardCleanupPending and OS err must classify as cleanup_pending.
	if res := app.execute(Request{ID: "2", Command: "receive_discard", OperationID: retainedViewID(destRoot, retainedOpID)}); res.Error != nil {
		t.Fatalf("discard retained: %+v", res.Error)
	}
	retSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Attention == receiveAttentionCleanupPending
	})
	retView := retSnap.Receives[0]
	if retView.State != ReceiveTransferFailed || retView.CanResume || !retView.CanDiscard ||
		retView.RestartReusableBytes != 0 || retView.Error != nil ||
		retView.CleanupError == nil || retView.CleanupError.Code != receiveDiscardCleanupPendingCode ||
		retView.CleanupScope != receiveCleanupScopeOutput {
		t.Fatalf("retained cleanup_pending view = %+v", retView)
	}

	// 2. External on-disk cleanup_pending (e.g., CLI discard failure while paused in memory) mirrors onto owned transfer.
	if res := app.execute(Request{
		ID:          "3",
		Command:     "receive_download",
		OperationID: "dl-owned",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("download: %+v", res.Error)
	}
	mu.Lock()
	retainedOps = append(retainedOps, recovery.Operation{
		ID:        ownedOpID,
		State:     recovery.OperationCleanupPending,
		Attention: recovery.AttentionCleanup,
		Retained: &recovery.RetainedMetadata{
			DestinationName: "dir",
			EntryKind:       recovery.OperationKindDirectory,
		},
	})
	mu.Unlock()
	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome:      engine.OutcomeFailed,
		FailureClass: engine.FailureLocal,
		CleanupError: errors.New("cleanup failed"),
		CleanupClass: engine.FailureLocal,
		Value: engine.ReceiveResult{
			Operation:   ownedOpID,
			Destination: filepath.Join(destRoot, "dir"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCheckpoints,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			}.WithInspectionRequired(),
		},
	})
	ownedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-owned" && r.Attention == receiveAttentionCleanupPending {
				return true
			}
		}
		return false
	})
	for _, r := range ownedSnap.Receives {
		if r.OperationID == "dl-owned" {
			if r.State != ReceiveTransferFailed || r.CanResume || r.CanRedownload || !r.CanDiscard || r.RestartReusableBytes != 0 {
				t.Fatalf("owned transfer after retained scan sync = %+v", r)
			}
			return
		}
	}
	t.Fatalf("dl-owned missing from snapshot")
}

func TestShareStopCrossRestartAutoRetireCleanupPendingAndRetryDiscard(t *testing.T) {
	destRoot := t.TempDir()
	var shareInstance catalog.ShareInstance
	shareInstance[0] = 0xe1
	var retainedOpID receivecontract.OperationID
	retainedOpID[0] = 0xe2
	selection, err := transfer.NewPathSelectionRules([]string{"archive"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}

	var (
		mu             sync.Mutex
		discardCalls   int
		allowDiscardOK bool
		sentinelOpID   receivecontract.OperationID
		retainedOps    = []recovery.Operation{{
			ID:    retainedOpID,
			State: recovery.OperationResumable,
			Retained: &recovery.RetainedMetadata{
				ShareInstance:   shareInstance,
				DestinationName: "archive",
				PhysicalName:    "archive",
				EntryKind:       recovery.OperationKindDirectory,
				Selection:       &selection,
				PublishedFiles:  7,
				PublishedBytes:  14_000,
				StagedBytes:     2_048,
			},
		}}
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]recovery.Operation, len(retainedOps))
			copy(out, retainedOps)
			return recovery.Snapshot{Operations: out}, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			defer mu.Unlock()
			discardCalls++
			if !allowDiscardOK {
				retainedOps[0].State = recovery.OperationCleanupPending
				retainedOps[0].Attention = recovery.AttentionCleanup
				return recovery.DiscardReport{
					ID:        id,
					Status:    recovery.DiscardCleanupPending,
					Attention: recovery.AttentionCleanup,
				}, errors.New("file locked")
			}
			retainedOps = nil
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == retainedViewID(destRoot, retainedOpID)
	})

	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	app.mu.Unlock()

	pendingSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Attention == receiveAttentionCleanupPending && s.Receives[0].CanDiscard
	})
	view := pendingSnap.Receives[0]
	if view.OperationID != retainedViewID(destRoot, retainedOpID) || !view.Retained ||
		view.State != ReceiveTransferFailed || view.Continuation != ReceiveContinuationShareStopped ||
		view.CanDismiss || view.PublishedFiles != 7 || view.Destination != filepath.Join(destRoot, "archive") ||
		view.Error != nil || view.CleanupError == nil || view.CleanupError.Code != "discard_cleanup_pending" ||
		view.CleanupScope != receiveCleanupScopeOutput {
		t.Fatalf("cross-restart cleanup_pending view = %+v", view)
	}

	// A follow-up retained scan must NOT loop auto-discard against the owned cleanup_pending row.
	sentinelOpID[0] = 0xe3
	mu.Lock()
	retainedOps = append(retainedOps, recovery.Operation{
		ID:    sentinelOpID,
		State: recovery.OperationResumable,
		Retained: &recovery.RetainedMetadata{
			DestinationName: "unrelated",
			EntryKind:       recovery.OperationKindFile,
		},
	})
	mu.Unlock()
	if res := app.execute(Request{ID: "2", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == retainedViewID(destRoot, sentinelOpID) {
				return true
			}
		}
		return false
	})
	mu.Lock()
	callsBeforeManual := discardCalls
	allowDiscardOK = true
	mu.Unlock()
	if callsBeforeManual != 1 {
		t.Fatalf("auto-retire discard calls = %d, want 1", callsBeforeManual)
	}

	if res := app.execute(Request{ID: "3", Command: "receive_discard", OperationID: view.OperationID}); res.Error != nil {
		t.Fatalf("manual retry discard: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == view.OperationID {
				return false
			}
		}
		return true
	})
}

func TestSettlementCleanupPendingProjectsImmediatelyWithoutRetainedScan(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	sourceChangedFault, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	outputNoSpaceFault, err := transferfault.NewOutput(transferfault.ScopeOutputPause, transferfault.OutputNoSpace)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name             string
		defensive        bool
		outcome          engine.Outcome
		failureClass     engine.FailureClass
		primaryErr       error
		cleanupErr       error
		recovery         engine.ReceiveRecoveryOutcome
		wantContinuation ReceiveContinuation
		wantSourceDrift  bool
		wantErrCode      string
		wantCleanupCode  string
		wantCommandCode  string
	}{
		{
			name:         "source changed auto-discard failure",
			outcome:      engine.OutcomeFailed,
			failureClass: engine.FailureSourceDrift,
			primaryErr:   transferfault.Wrap(sourceChangedFault, errors.New("source changed")),
			cleanupErr:   errors.New("sharing violation"),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionCleanupPending,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftExhausted,
			},
			wantContinuation: ReceiveContinuationSourceChanged,
			wantSourceDrift:  true,
			wantCleanupCode:  "receive_cleanup_failed",
			wantCommandCode:  "receive_needs_new_link",
		},
		{
			name:         "share stopped auto-discard failure",
			outcome:      engine.OutcomeFailed,
			failureClass: engine.FailureNetwork,
			primaryErr:   relayset.ErrReceiverShareStopped,
			cleanupErr:   errors.New("sharing violation"),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCleanupPending,
				Reason:    engine.ReceiveRecoveryTransferFailure,
				ShareStop: engine.ReceiveShareStopRelays,
			},
			wantContinuation: ReceiveContinuationShareStopped,
			wantSourceDrift:  false,
			wantCleanupCode:  "receive_cleanup_failed",
			wantCommandCode:  "share_stopped",
		},
		{
			name:         "local primary failure plus cleanup pending preserves both",
			outcome:      engine.OutcomeFailed,
			failureClass: engine.FailureLocal,
			primaryErr:   transferfault.Wrap(outputNoSpaceFault, errors.New("disk full")),
			cleanupErr:   errors.New("sharing violation"),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCleanupPending,
				Reason:    engine.ReceiveRecoveryTransferFailure,
			},
			wantContinuation: ReceiveContinuationReady,
			wantSourceDrift:  false,
			wantErrCode:      string(engine.FailureOutputNoSpace),
			wantCleanupCode:  "receive_cleanup_failed",
			wantCommandCode:  "output_needs_attention",
		},
		{
			name:         "post-completion cleanup pending without CleanupError synthesizes discard_cleanup_pending",
			outcome:      engine.OutcomeFailed,
			failureClass: engine.FailureLocal,
			primaryErr:   engine.ReceiveFailure{Code: engine.ReceiveFailureOutputNeedsAttention},
			recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCleanupPending,
				Reason:    engine.ReceiveRecoveryTransferCompleted,
			},
			wantContinuation: ReceiveContinuationReady,
			wantSourceDrift:  false,
			wantErrCode:      string(engine.FailureOutputNeedsAttention),
			wantCleanupCode:  "discard_cleanup_pending",
			wantCommandCode:  "output_needs_attention",
		},
		{
			// Host-side fail-closed guard: task.Settlement.Valid() rejects
			// OutcomePaused with CleanupError, but even a non-conforming
			// snapshot with RetentionCleanupPending must settle as Failed.
			name:         "defensive: non-failed outcome with cleanup pending still fails closed",
			defensive:    true,
			outcome:      engine.OutcomePaused,
			failureClass: engine.FailureLocal,
			cleanupErr:   errors.New("sharing violation"),
			recovery: engine.ReceiveRecoveryOutcome{
				Retention: engine.ReceiveRetentionCleanupPending,
				Reason:    engine.ReceiveRecoveryTransferCompleted,
			},
			wantContinuation: ReceiveContinuationReady,
			wantSourceDrift:  false,
			wantCleanupCode:  "receive_cleanup_failed",
			wantCommandCode:  "output_needs_attention",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opID receivecontract.OperationID
			opID[0] = 0xe1
			task := newFakeReceiveTask(engine.TaskID("rx-direct"), filepath.Join(destRoot, "payload.bin"))
			// Intentionally omit listRetainedReceives so settlement cannot rely on
			// an async retained scan to backfill attention or clear CanRedownload.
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
				OperationID: "dl-direct",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			task.updateProgress(8_192, 4_096, 4_096, 0, engine.ContentPathRelay)
			var cleanupClass engine.FailureClass
			if tc.cleanupErr != nil {
				cleanupClass = engine.FailureLocal
			}
			result := engine.TaskResult[engine.ReceiveResult]{
				Outcome:      tc.outcome,
				FailureClass: tc.failureClass,
				Err:          tc.primaryErr,
				CleanupError: tc.cleanupErr,
				CleanupClass: cleanupClass,
				Value: engine.ReceiveResult{
					Operation:   opID,
					Destination: filepath.Join(destRoot, "payload.bin"),
					Transfer: transfer.JobResult{
						Progress: transfer.ReceiveProgressSnapshot{
							RestartReusableBytes: 4_096,
						},
					},
					Recovery: tc.recovery,
				},
			}
			if !tc.defensive && !result.Settlement.Valid() {
				t.Fatalf("test fixture violates orthogonal Settlement contract: %+v", result.Settlement)
			}
			task.finish(result)

			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferFailed
			})
			rx := snap.Receives[0]
			wantErr := tc.wantErrCode != ""
			if rx.Continuation != tc.wantContinuation || rx.Attention != receiveAttentionCleanupPending ||
				rx.HasSourceDrift != tc.wantSourceDrift || rx.CanResume || rx.CanRedownload ||
				!rx.CanDiscard || rx.CanDismiss || rx.RestartReusableBytes != 0 ||
				(rx.Error != nil) != wantErr ||
				(wantErr && rx.Error.EngineCode != tc.wantErrCode) ||
				rx.CleanupError == nil || rx.CleanupError.Code != tc.wantCleanupCode ||
				rx.CleanupScope != receiveCleanupScopeOutput {
				t.Fatalf("direct settlement view = %+v (wantErrCode=%q, wantCleanupCode=%q)", rx, tc.wantErrCode, tc.wantCleanupCode)
			}
			for _, cmd := range []string{"receive_resume", "receive_redownload"} {
				res := app.execute(Request{ID: cmd, Command: cmd, OperationID: "dl-direct"})
				if res.Error == nil || res.Error.Code != tc.wantCommandCode {
					t.Fatalf("%s error = %+v, want code %q", cmd, res.Error, tc.wantCommandCode)
				}
			}
		})
	}
}

func TestReceiveNonIdleNonRetryableProjectionRetainsCheckpointsWithoutAutoDiscard(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	destRoot := t.TempDir()
	sourceChanged, err := transferfault.NewSource(transferfault.ScopeFileLocal, transferfault.SourceRevisionChanged)
	if err != nil {
		t.Fatal(err)
	}
	terminalTransport, err := transferfault.NewSession(transferfault.ScopeSessionTerminal, transferfault.SessionTransport)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name             string
		input            engine.ReceiveSettlementInput
		wantState        ReceiveTransferState
		wantContinuation ReceiveContinuation
		wantErrCode      string
	}{
		{
			name: "share stopped non-idle skips host auto-retire without synthesizing fake attention",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePaused,
					TerminationFault: terminalTransport,
				},
				ConnectionError: relayset.ErrReceiverShareStopped,
			},
			wantState:        ReceiveTransferFailed,
			wantContinuation: ReceiveContinuationShareStopped,
			wantErrCode:      string(engine.FailureShareStopped),
		},
		{
			name: "source exhausted non-idle deduplicates error and keeps CanDiscard without fake attention",
			input: engine.ReceiveSettlementInput{
				Result: transfer.JobResult{
					Outcome:          transfer.DirectTreeOutcomePartial,
					SourceDriftFault: sourceChanged,
					Files:            []transfer.FileJobFailure{{Path: "photo.jpg", Stage: transfer.FailureRevisionOpen, Fault: sourceChanged}},
					Progress: transfer.ReceiveProgressSnapshot{
						Discovery: transfer.DiscoveryComplete, CountersExact: true,
						DiscoveredFiles: 2, PublishedFiles: 1,
						FileOutcomes: transfer.FileOutcomeSummary{DownloadedFiles: 1, FailedFiles: 1},
					},
				},
			},
			wantState:        ReceiveTransferPartial,
			wantContinuation: ReceiveContinuationSourceChanged,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opID receivecontract.OperationID
			opID[0] = 0xeb
			tc.input.Operation = opID
			// A known instance makes share-stop propagation visit the settling transfer too.
			tc.input.ShareInstance = catalog.ShareInstance{0xec}
			tc.input.Destination = filepath.Join(destRoot, "photo.jpg")
			settled, settleErr := engine.SettleReceive(tc.input)
			if settleErr != nil {
				t.Fatal(settleErr)
			}
			// Mirror settleRetainedOutput when !control.Idle() blocks auto-retire.
			settled.Value.Recovery.Retention = engine.ReceiveRetentionCheckpoints
			settled.Value.Recovery = settled.Value.Recovery.WithInspectionRequired()
			if !settled.Settlement.Valid() {
				t.Fatalf("settled violates orthogonal Settlement contract: %+v", settled.Settlement)
			}

			var (
				mu           sync.Mutex
				discardCalls int
			)
			task := newFakeReceiveTask(engine.TaskID("rx-non-idle"), filepath.Join(destRoot, "photo.jpg"))
			app := newApplication("sess", dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log:             func(string, any) {},
				startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					return task, nil
				},
				discardReceive: func(_ context.Context, _ string, _ receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
					mu.Lock()
					discardCalls++
					mu.Unlock()
					return recovery.DiscardReport{Status: recovery.Discarded}, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })

			if res := app.execute(Request{
				ID:          "1",
				Command:     "receive_download",
				OperationID: "dl-non-idle",
				Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
			}); res.Error != nil {
				t.Fatalf("download: %+v", res.Error)
			}
			task.finish(engine.TaskResult[engine.ReceiveResult]{Completion: settled})
			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == tc.wantState
			})
			rx := snap.Receives[0]
			wantErr := tc.wantErrCode != ""
			if rx.Continuation != tc.wantContinuation || rx.Attention != "" ||
				rx.RestartReusableBytes != 0 ||
				(rx.Error != nil) != wantErr || (wantErr && rx.Error.EngineCode != tc.wantErrCode) ||
				rx.CleanupError != nil || rx.CleanupScope != "" || rx.CanResume || rx.CanRedownload || !rx.CanDiscard || rx.CanDismiss {
				t.Fatalf("non-idle view = %+v, want continuation=%v attention=\"\" errCode=%q CanDiscard=true", rx, tc.wantContinuation, tc.wantErrCode)
			}
			mu.Lock()
			gotDiscards := discardCalls
			mu.Unlock()
			if gotDiscards != 0 {
				t.Fatalf("discardReceive calls = %d, want 0 when needsInspection is true", gotDiscards)
			}
		})
	}
}
