package desktop

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

func TestReceiveDownloadReplayIsIdempotentAcrossLifecycleAndRejectsConflicts(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileA, fileB catalog.FileID
	rootID[0] = 0x51
	fileA[0] = 0x52
	fileB[0] = 0x53
	entryA, err := catalog.NewFileEntry(fileA, "a.bin", 4_096, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry a: %v", err)
	}
	entryB, err := catalog.NewFileEntry(fileB, "b.bin", 4_096, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry b: %v", err)
	}
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{entryA, entryB}},
	})
	destRoot := t.TempDir()
	var opA, opRetained receivecontract.OperationID
	opA[0] = 0xa1
	opRetained[0] = 0xa9

	var (
		mu             sync.Mutex
		startCalls     int
		tasks          []*fakeReceiveTask
		idempotentLogs []map[string]any
		retainedOps    = []recovery.Operation{{
			ID:    opRetained,
			State: recovery.OperationIncomplete,
			Retained: &recovery.RetainedMetadata{
				DestinationName: "kept.bin",
				EntryKind:       recovery.OperationKindFile,
				StagedBytes:     512,
			},
		}}
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log: func(event string, data any) {
			if event == "host.receive_command_idempotent" {
				if fields, ok := data.(map[string]any); ok {
					mu.Lock()
					idempotentLogs = append(idempotentLogs, fields)
					mu.Unlock()
				}
			}
		},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]recovery.Operation, len(retainedOps))
			copy(out, retainedOps)
			return recovery.Snapshot{Operations: out}, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			startCalls++
			call := startCalls
			mu.Unlock()
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "a.bin"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opA,
						Destination: filepath.Join(destRoot, "a.bin"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
			}
			mu.Lock()
			tasks = append(tasks, task)
			mu.Unlock()
			if call == 1 || call == 2 {
				task.updateProgress(4_096, 1_024, 1_024, 512, engine.ContentPathDirect)
			}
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

	dlA := Request{
		ID:          "2",
		Command:     "receive_download",
		OperationID: "dl-a",
		Receive: &ReceiveInput{
			SessionID:     sid,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{"a.bin"},
		},
	}
	if res := app.execute(dlA); res.Error != nil {
		t.Fatalf("first receive_download: %+v", res.Error)
	}
	activeSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})

	// Exact replay while running must be an unchanged-revision no-op.
	if res := app.execute(dlA); res.Error != nil || res.Snapshot == nil || res.Snapshot.Revision != activeSnap.Revision {
		t.Fatalf("replay receive_download while running failed: %+v", res)
	}
	// Reusing the same operation_id with different params must be rejected.
	conflict := dlA
	conflict.Receive = &ReceiveInput{
		SessionID:     sid,
		Destination:   destRoot,
		SelectionMode: "paths",
		Paths:         []string{"b.bin"},
	}
	if res := app.execute(conflict); res.Error == nil {
		t.Fatal("expected conflicting receive_download operation_id to fail")
	}

	// Deduplicated download with a separate operation_id must also record an idempotent receipt.
	dlDedup := Request{
		ID:          "3",
		Command:     "receive_download",
		OperationID: "dl-dedup",
		Receive: &ReceiveInput{
			SessionID:     sid,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{"a.bin"},
		},
	}
	if res := app.execute(dlDedup); res.Error != nil {
		t.Fatalf("deduplicated receive_download: %+v", res.Error)
	}

	// Pause, then resume with a different connectivity override so tr.connectivity diverges
	// from the original request, and verify the original dl-a replay still succeeds.
	if res := app.execute(Request{ID: "4", Command: "receive_pause", OperationID: "dl-a"}); res.Error != nil {
		t.Fatalf("receive_pause: %+v", res.Error)
	}
	pausedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})
	// Replaying dl-dedup while dl-a is paused must NOT restart dl-a.
	if res := app.execute(dlDedup); res.Error != nil || res.DownloadTransferID != "dl-a" || res.Snapshot.Revision != pausedSnap.Revision {
		t.Fatalf("replaying deduplicated download mutated paused state: %+v", res)
	}
	// Conflicting reuse of deduplicated operation_id must still reject.
	dedupConflict := dlDedup
	dedupConflict.Receive = &ReceiveInput{
		SessionID:     sid,
		Destination:   destRoot,
		SelectionMode: "paths",
		Paths:         []string{"b.bin"},
	}
	if res := app.execute(dedupConflict); res.Error == nil {
		t.Fatal("expected conflicting reuse of deduplicated operation_id to fail")
	}

	if res := app.execute(Request{
		ID:          "5",
		Command:     "receive_resume",
		OperationID: "dl-a",
		Receive:     &ReceiveInput{Connectivity: "relay-only"},
	}); res.Error != nil {
		t.Fatalf("receive_resume relay-only: %+v", res.Error)
	}
	resumedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading && s.Revision > pausedSnap.Revision
	})
	if res := app.execute(dlA); res.Error != nil || res.Snapshot.Revision != resumedSnap.Revision {
		t.Fatalf("replay receive_download after connectivity override failed: %+v", res)
	}

	// Close the receive session and complete the transfer; replaying original dl-a
	// must succeed without requiring the closed session or restarting the completed transfer.
	if res := app.execute(Request{ID: "6", Command: "receive_close_session"}); res.Error != nil {
		t.Fatalf("receive_close_session: %+v", res.Error)
	}
	mu.Lock()
	secondTask := tasks[1]
	mu.Unlock()
	secondTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeSuccess,
		Value: engine.ReceiveResult{
			Operation:   opA,
			Destination: filepath.Join(destRoot, "a.bin"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 1, DiscoveredBytes: 4_096,
					PublishedFiles: 1, PublishedBytes: 4_096,
					Discovery: transfer.DiscoveryComplete, CountersExact: true,
				},
			},
		},
	})
	doneSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
	})
	if res := app.execute(dlA); res.Error != nil || res.Snapshot.Revision != doneSnap.Revision {
		t.Fatalf("replay receive_download after completion and session close failed: %+v", res)
	}

	// Dismissing dl-a removes it from a.receives, yet replaying dl-a must not resurrect it.
	if res := app.execute(Request{ID: "7", Command: "receive_dismiss", OperationID: "dl-a"}); res.Error != nil {
		t.Fatalf("receive_dismiss: %+v", res.Error)
	}
	afterDismiss := app.snapshot()
	if len(afterDismiss.Receives) != 0 {
		t.Fatalf("expected 0 receives after dismiss, got %d", len(afterDismiss.Receives))
	}
	if res := app.execute(dlA); res.Error != nil || res.Snapshot.Revision != afterDismiss.Revision || len(res.Snapshot.Receives) != 0 {
		t.Fatalf("replay receive_download after dismiss resurrected transfer: %+v", res)
	}
	if res := app.execute(conflict); res.Error == nil {
		t.Fatal("expected conflicting replay after dismiss to fail")
	}

	// Failed download replay must preserve Failed state without restarting.
	if res := app.execute(Request{ID: "8", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL, Connectivity: "auto"}}); res.Error != nil {
		t.Fatalf("reopen session: %+v", res.Error)
	}
	reopenSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})
	dlFail := Request{
		ID:          "9",
		Command:     "receive_download",
		OperationID: "dl-fail",
		Receive: &ReceiveInput{
			SessionID:     reopenSnap.ReceiveSession.SessionID,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{"b.bin"},
		},
	}
	if res := app.execute(dlFail); res.Error != nil {
		t.Fatalf("dl-fail: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(_ Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(tasks) == 3
	})
	mu.Lock()
	failTask := tasks[2]
	mu.Unlock()
	failTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Err:     errors.New("disk full"),
		Value: engine.ReceiveResult{
			Recovery: engine.ReceiveRecoveryOutcome{Retention: engine.ReceiveRetentionNone},
		},
	})
	failedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-fail" && s.Receives[0].State == ReceiveTransferFailed
	})
	if res := app.execute(dlFail); res.Error != nil || res.Snapshot.Revision != failedSnap.Revision ||
		res.Snapshot.Receives[0].State != ReceiveTransferFailed {
		t.Fatalf("replay of failed download mutated state: %+v", res)
	}

	// Materialized retained row without a download digest must reject operation_id collision.
	if res := app.execute(Request{ID: "10", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })
	app.mu.Lock()
	app.markShareInstanceStoppedLocked(catalog.ShareInstance{})
	app.receives[retainedViewID(destRoot, opRetained)] = &receiveTransferRecord{
		id:              retainedViewID(destRoot, opRetained),
		destinationRoot: destRoot,
		state:           ReceiveTransferFailed,
	}
	app.mu.Unlock()
	if res := app.execute(Request{
		ID:          "11",
		Command:     "receive_download",
		OperationID: retainedViewID(destRoot, opRetained),
		Receive:     dlFail.Receive,
	}); res.Error == nil {
		t.Fatal("expected receive_download colliding with retained row to fail")
	}

	mu.Lock()
	finalStarts := startCalls
	logCount := len(idempotentLogs)
	mu.Unlock()
	if finalStarts != 3 {
		t.Fatalf("startReceive calls = %d, want 3 (dl-a, resume dl-a, dl-fail)", finalStarts)
	}
	if logCount == 0 {
		t.Fatal("expected host.receive_command_idempotent logs for replayed downloads")
	}
}

func TestReceiveReceiptRingEvictsOldestWithoutBlockingCapacity(t *testing.T) {
	ring := newReceiveReceipts[receiveDownloadReceipt](3)
	d1 := receiveDownloadReceipt{digest: downloadDigest{1}, transferID: "owner-1"}
	d2 := receiveDownloadReceipt{digest: downloadDigest{2}, transferID: "owner-2"}
	d3 := receiveDownloadReceipt{digest: downloadDigest{3}, transferID: "owner-3"}
	d4 := receiveDownloadReceipt{digest: downloadDigest{4}, transferID: "owner-4"}

	ring.record("dl-1", d1)
	ring.record("dl-2", d2)
	ring.record("dl-3", d3)
	ring.record("dl-4", d4)

	if _, ok := ring.lookup("dl-1"); ok {
		t.Fatal("oldest receipt dl-1 should have been evicted")
	}
	for id, want := range map[string]receiveDownloadReceipt{"dl-2": d2, "dl-3": d3, "dl-4": d4} {
		if got, ok := ring.lookup(id); !ok || got != want {
			t.Fatalf("lookup(%q) = (%v, %t), want (%v, true)", id, got, ok, want)
		}
	}
	// Re-recording an existing key updates in place without evicting another entry.
	d2Updated := receiveDownloadReceipt{digest: [32]byte{22}, transferID: "owner-new"}
	ring.record("dl-2", d2Updated)
	if got, ok := ring.lookup("dl-2"); !ok || got != d2Updated {
		t.Fatalf("updated lookup(dl-2) = (%v, %t)", got, ok)
	}
	if _, ok := ring.lookup("dl-3"); !ok {
		t.Fatal("updating an existing receipt must not evict dl-3")
	}
}

func TestReceivePauseDismissAndDiscardReplaySemantics(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0x61
	fileID[0] = 0x62
	entry, err := catalog.NewFileEntry(fileID, "movie.mkv", 16_384, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry: %v", err)
	}
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{entry}},
	})
	destRoot := t.TempDir()
	var opID, extRunningOp, retainedIdleOp receivecontract.OperationID
	opID[0] = 0xd1
	extRunningOp[0] = 0xd2
	retainedIdleOp[0] = 0xd3

	var (
		mu             sync.Mutex
		releasePause   = make(chan struct{})
		discardStarted = make(chan struct{})
		releaseDiscard = make(chan struct{})
		discardCalls   int
		startCalls     int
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
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{Operations: []recovery.Operation{
				{
					ID:      extRunningOp,
					State:   recovery.OperationIncomplete,
					Running: true,
					Retained: &recovery.RetainedMetadata{
						DestinationName: "external.bin",
						EntryKind:       recovery.OperationKindFile,
					},
				},
				{
					ID:    retainedIdleOp,
					State: recovery.OperationIncomplete,
					Retained: &recovery.RetainedMetadata{
						DestinationName: "idle.bin",
						EntryKind:       recovery.OperationKindFile,
					},
				},
			}}, nil
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			startCalls++
			call := startCalls
			mu.Unlock()
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "movie.mkv"))
			task.onCancel = func(ft *fakeReceiveTask) {
				go func() {
					if call == 1 {
						<-releasePause
					}
					ft.finish(engine.TaskResult[engine.ReceiveResult]{
						Outcome: engine.OutcomeCancelled,
						Value: engine.ReceiveResult{
							Operation:   opID,
							Destination: filepath.Join(destRoot, "movie.mkv"),
							Recovery: engine.ReceiveRecoveryOutcome{
								Retention: engine.ReceiveRetentionCheckpoints,
								Reason:    engine.ReceiveRecoveryTransferFailure,
							},
						},
					})
				}()
			}
			mu.Lock()
			tasks = append(tasks, task)
			mu.Unlock()
			task.updateProgress(16_384, 4_096, 4_096, 1_024, engine.ContentPathDirect)
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			discardCalls++
			call := discardCalls
			mu.Unlock()
			if call == 1 {
				close(discardStarted)
				<-releaseDiscard
			}
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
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

	if res := app.execute(Request{ID: "2", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })

	// Unknown pause ID must still be rejected.
	if res := app.execute(Request{ID: "3", Command: "receive_pause", OperationID: "missing"}); res.Error == nil {
		t.Fatal("pause of unknown operation_id must fail")
	}
	// Empty dismiss/discard IDs must be rejected; dismissing a cross-restart retained row must be rejected.
	if res := app.execute(Request{ID: "4", Command: "receive_dismiss", OperationID: ""}); res.Error == nil {
		t.Fatal("dismiss with empty operation_id must fail")
	}
	if res := app.execute(Request{ID: "5", Command: "receive_discard", OperationID: ""}); res.Error == nil {
		t.Fatal("discard with empty operation_id must fail")
	}
	if res := app.execute(Request{ID: "6", Command: "receive_dismiss", OperationID: retainedViewID(destRoot, retainedIdleOp)}); res.Error == nil {
		t.Fatal("dismiss of retained checkpoint row must fail")
	}
	// Discarding an externally running retained operation must still be rejected as busy.
	if res := app.execute(Request{ID: "7", Command: "receive_discard", OperationID: retainedViewID(destRoot, extRunningOp)}); res.Error == nil {
		t.Fatal("discard of external-running retained row must fail")
	}

	// Start download; dismiss and discard must be rejected while actively downloading.
	if res := app.execute(Request{
		ID:          "8",
		Command:     "receive_download",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"movie.mkv"}},
	}); res.Error != nil {
		t.Fatalf("receive_download: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-1" && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})
	if res := app.execute(Request{ID: "9", Command: "receive_dismiss", OperationID: "dl-1"}); res.Error == nil {
		t.Fatal("dismiss of active download must fail")
	}
	if res := app.execute(Request{ID: "10", Command: "receive_discard", OperationID: "dl-1"}); res.Error == nil {
		t.Fatal("discard of active download must fail")
	}

	// Pause once, queue a restart while pausing, then pause again: second pause must clear restartOnSettle,
	// and a third replayed pause must be an unchanged-revision no-op.
	if res := app.execute(Request{ID: "11", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("first pause: %+v", res.Error)
	}
	if res := app.execute(Request{
		ID:          "12",
		Command:     "receive_download",
		OperationID: "dl-queued",
		Receive:     &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"movie.mkv"}},
	}); res.Error != nil {
		t.Fatalf("queue restart while pausing: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "13", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("pause clearing queued restart: %+v", res.Error)
	}
	pausingRev := app.snapshot().Revision
	if res := app.execute(Request{ID: "14", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil || res.Snapshot.Revision != pausingRev {
		t.Fatalf("replay pause while already pausing failed: %+v", res)
	}
	close(releasePause)
	pausedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-1" && r.State == ReceiveTransferPaused {
				return true
			}
		}
		return false
	})
	mu.Lock()
	startsAfterPause := startCalls
	mu.Unlock()
	if startsAfterPause != 1 {
		t.Fatalf("pause did not clear queued restartOnSettle: starts=%d, want 1", startsAfterPause)
	}
	// Replay pause after already Paused must be an unchanged-revision no-op.
	if res := app.execute(Request{ID: "15", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil || res.Snapshot.Revision != pausedSnap.Revision {
		t.Fatalf("replay pause while already paused failed: %+v", res)
	}
	// Dismissing checkpointed paused transfer must still reject.
	if res := app.execute(Request{ID: "16", Command: "receive_dismiss", OperationID: "dl-1"}); res.Error == nil {
		t.Fatal("dismiss of checkpointed transfer must fail")
	}

	// Start manual discard; duplicate discard while in flight must be idempotent,
	// while redownload and dismiss must still reject.
	if res := app.execute(Request{ID: "17", Command: "receive_discard", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("first discard: %+v", res.Error)
	}
	<-discardStarted
	discardingRev := app.snapshot().Revision
	if res := app.execute(Request{ID: "18", Command: "receive_discard", OperationID: "dl-1"}); res.Error != nil || res.Snapshot.Revision != discardingRev {
		t.Fatalf("replay discard while manual discard in flight failed: %+v", res)
	}
	if res := app.execute(Request{ID: "19", Command: "receive_redownload", OperationID: "dl-1"}); res.Error == nil {
		t.Fatal("redownload during manual discard must fail")
	}
	if res := app.execute(Request{ID: "20", Command: "receive_dismiss", OperationID: "dl-1"}); res.Error == nil {
		t.Fatal("dismiss during manual discard must fail")
	}
	close(releaseDiscard)
	afterDiscard := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-1" {
				return false
			}
		}
		return true
	})
	// Replaying discard after row removal must be an unchanged-revision no-op without calling discardReceive again.
	if res := app.execute(Request{ID: "21", Command: "receive_discard", OperationID: "dl-1"}); res.Error != nil || res.Snapshot.Revision != afterDiscard.Revision {
		t.Fatalf("replay discard after removal failed: %+v", res)
	}
	mu.Lock()
	finalDiscards := discardCalls
	mu.Unlock()
	if finalDiscards != 1 {
		t.Fatalf("discardReceive calls = %d, want 1", finalDiscards)
	}

	// Completed download: discard must reject (no checkpoint), dismiss succeeds, replayed dismiss is idempotent.
	if res := app.execute(Request{
		ID:          "22",
		Command:     "receive_download",
		OperationID: "dl-done",
		Receive:     &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"movie.mkv"}},
	}); res.Error != nil {
		t.Fatalf("start dl-done: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(_ Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(tasks) == 2
	})
	mu.Lock()
	doneTask := tasks[1]
	mu.Unlock()
	doneTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeSuccess,
		Value: engine.ReceiveResult{
			Destination: filepath.Join(destRoot, "movie.mkv"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 1, DiscoveredBytes: 16_384,
					PublishedFiles: 1, PublishedBytes: 16_384,
					Discovery: transfer.DiscoveryComplete, CountersExact: true,
				},
			},
		},
	})
	completedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-done" && r.State == ReceiveTransferCompleted {
				return true
			}
		}
		return false
	})
	if res := app.execute(Request{ID: "23", Command: "receive_pause", OperationID: "dl-done"}); res.Error != nil || res.Snapshot.Revision != completedSnap.Revision {
		t.Fatalf("replay pause on completed transfer failed: %+v", res)
	}
	if res := app.execute(Request{ID: "24", Command: "receive_discard", OperationID: "dl-done"}); res.Error == nil {
		t.Fatal("discard of completed transfer without checkpoint must fail")
	}
	if res := app.execute(Request{ID: "25", Command: "receive_dismiss", OperationID: "dl-done"}); res.Error != nil {
		t.Fatalf("first dismiss: %+v", res.Error)
	}
	afterDismiss := app.snapshot()
	if res := app.execute(Request{ID: "26", Command: "receive_dismiss", OperationID: "dl-done"}); res.Error != nil || res.Snapshot.Revision != afterDismiss.Revision {
		t.Fatalf("replayed dismiss after removal failed: %+v", res)
	}
}

func TestReceiveResumeAndRedownloadReplaySemantics(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0x71
	fileID[0] = 0x72
	entry, err := catalog.NewFileEntry(fileID, "bundle.zip", 8_192, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry: %v", err)
	}
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{entry}},
	})
	destRoot := t.TempDir()
	var opID, retainedOpID receivecontract.OperationID
	opID[0] = 0xe1
	retainedOpID[0] = 0xe2

	rules, err := transfer.NewPathSelectionRules([]string{"bundle.zip"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}
	var (
		mu             sync.Mutex
		discardStarted = make(chan struct{})
		releaseDiscard = make(chan struct{})
		discardCalls   int
		startRequests  []engine.ReceiveRequest
		tasks          []*fakeReceiveTask
		shareInstance  catalog.ShareInstance
		idempotentLogs []map[string]any
	)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log: func(event string, data any) {
			if event == "host.receive_command_idempotent" {
				if fields, ok := data.(map[string]any); ok {
					mu.Lock()
					idempotentLogs = append(idempotentLogs, fields)
					mu.Unlock()
				}
			}
		},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			mu.Lock()
			shareInstance = session.Snapshot().ShareInstance
			mu.Unlock()
			return session, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			mu.Lock()
			inst := shareInstance
			mu.Unlock()
			return recovery.Snapshot{Operations: []recovery.Operation{{
				ID:    retainedOpID,
				State: recovery.OperationResumable,
				Retained: &recovery.RetainedMetadata{
					ShareInstance:   inst,
					DestinationName: "retained.zip",
					EntryKind:       recovery.OperationKindFile,
					Selection:       &rules,
					StagedBytes:     2_048,
				},
			}}}, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "bundle.zip"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opID,
						Destination: filepath.Join(destRoot, "bundle.zip"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
			}
			mu.Lock()
			startRequests = append(startRequests, req)
			tasks = append(tasks, task)
			mu.Unlock()
			task.updateProgress(8_192, 2_048, 2_048, 512, engine.ContentPathDirect)
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			discardCalls++
			call := discardCalls
			mu.Unlock()
			if call == 1 {
				close(discardStarted)
				<-releaseDiscard
			}
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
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

	// Start dl-1, pause it, then resume with relay-only.
	if res := app.execute(Request{
		ID:          "2",
		Command:     "receive_download",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{SessionID: sid, Destination: destRoot, SelectionMode: "paths", Paths: []string{"bundle.zip"}},
	}); res.Error != nil {
		t.Fatalf("receive_download: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	if res := app.execute(Request{ID: "3", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("pause: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})

	resumeReq := Request{
		ID:          "4",
		Command:     "receive_resume",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{Connectivity: "relay-only"},
	}
	if res := app.execute(resumeReq); res.Error != nil {
		t.Fatalf("first resume: %+v", res.Error)
	}
	resumedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	// Replaying resume with same connectivity or omitted override must be an unchanged-revision no-op.
	if res := app.execute(resumeReq); res.Error != nil || res.Snapshot.Revision != resumedSnap.Revision {
		t.Fatalf("replay resume with same connectivity failed: %+v", res)
	}
	if res := app.execute(Request{ID: "5", Command: "receive_resume", OperationID: "dl-1"}); res.Error != nil || res.Snapshot.Revision != resumedSnap.Revision {
		t.Fatalf("replay resume without connectivity override failed: %+v", res)
	}
	// Mismatched connectivity override while running must still be rejected as busy.
	if res := app.execute(Request{
		ID:          "6",
		Command:     "receive_resume",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{Connectivity: "p2p-only"},
	}); res.Error == nil {
		t.Fatal("resume with different connectivity while running must fail")
	}
	// Redownload while a normal resume is running must still be rejected as busy.
	if res := app.execute(Request{ID: "7", Command: "receive_redownload", OperationID: "dl-1"}); res.Error == nil {
		t.Fatal("redownload while normal resume is active must fail")
	}

	// Pause again, then trigger redownload (enters pre-discard first).
	if res := app.execute(Request{ID: "8", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("second pause: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})
	redownloadReq := Request{
		ID:          "9",
		Command:     "receive_redownload",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{Connectivity: "relay-only"},
	}
	if res := app.execute(redownloadReq); res.Error != nil {
		t.Fatalf("first redownload: %+v", res.Error)
	}
	<-discardStarted
	preDiscardRev := app.snapshot().Revision
	// Replaying redownload during pre-discard with matching connectivity must be idempotent.
	if res := app.execute(redownloadReq); res.Error != nil || res.Snapshot.Revision != preDiscardRev {
		t.Fatalf("replay redownload during pre-discard failed: %+v", res)
	}
	if res := app.execute(Request{ID: "10", Command: "receive_redownload", OperationID: "dl-1"}); res.Error != nil || res.Snapshot.Revision != preDiscardRev {
		t.Fatalf("replay redownload without override during pre-discard failed: %+v", res)
	}
	// Mismatched connectivity or manual discard during redownload pre-discard must reject.
	if res := app.execute(Request{
		ID:          "11",
		Command:     "receive_redownload",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{Connectivity: "p2p-only"},
	}); res.Error == nil {
		t.Fatal("redownload with different connectivity during pre-discard must fail")
	}
	if res := app.execute(Request{ID: "12", Command: "receive_discard", OperationID: "dl-1"}); res.Error == nil {
		t.Fatal("manual discard during redownload pre-discard must fail")
	}

	// Release discard so fresh redownload starts; replay redownload while running must stay idempotent.
	close(releaseDiscard)
	redownloadingSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		n := len(tasks)
		mu.Unlock()
		return n == 3 && len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	if res := app.execute(redownloadReq); res.Error != nil || res.Snapshot.Revision != redownloadingSnap.Revision {
		t.Fatalf("replay redownload while fresh redownload running failed: %+v", res)
	}
	if res := app.execute(Request{
		ID:          "13",
		Command:     "receive_redownload",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{Connectivity: "p2p-only"},
	}); res.Error == nil {
		t.Fatal("redownload with different connectivity while running must fail")
	}

	// Finish dl-1 as Completed; replayed resume and redownload must be idempotent no-ops.
	mu.Lock()
	redownloadTask := tasks[2]
	mu.Unlock()
	redownloadTask.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeSuccess,
		Value: engine.ReceiveResult{
			Destination: filepath.Join(destRoot, "bundle.zip"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 1, DiscoveredBytes: 8_192,
					PublishedFiles: 1, PublishedBytes: 8_192,
					Discovery: transfer.DiscoveryComplete, CountersExact: true,
				},
			},
		},
	})
	completedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
	})
	if res := app.execute(resumeReq); res.Error != nil || res.Snapshot.Revision != completedSnap.Revision {
		t.Fatalf("replay resume after completion failed: %+v", res)
	}
	if res := app.execute(redownloadReq); res.Error != nil || res.Snapshot.Revision != completedSnap.Revision ||
		len(res.Snapshot.Receives) != 1 || res.Snapshot.Receives[0].State != ReceiveTransferCompleted {
		t.Fatalf("replay redownload after completion failed: %+v", res)
	}
	if res := app.execute(Request{ID: "13a", Command: "receive_redownload", OperationID: "dl-1"}); res.Error != nil || res.Snapshot.Revision != completedSnap.Revision {
		t.Fatalf("replay redownload without override after completion failed: %+v", res)
	}
	if res := app.execute(Request{
		ID:          "13b",
		Command:     "receive_redownload",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{Connectivity: "p2p-only"},
	}); res.Error != nil || res.Snapshot.Revision != completedSnap.Revision {
		t.Fatalf("replay redownload with different connectivity after completion failed: %+v", res)
	}
	if res := app.execute(Request{
		ID:          "13c",
		Command:     "receive_redownload",
		OperationID: "dl-1",
		Receive:     &ReceiveInput{Connectivity: "invalid-mode"},
	}); res.Error == nil {
		t.Fatal("redownload with invalid connectivity on completed transfer must still reject")
	}

	// Retained promotion replay: first resume promotes retained op, replay while running stays idempotent.
	if res := app.execute(Request{ID: "14", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("refresh retained: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })
	retainedResume := Request{ID: "15", Command: "receive_resume", OperationID: retainedViewID(destRoot, retainedOpID)}
	if res := app.execute(retainedResume); res.Error != nil {
		t.Fatalf("first retained resume: %+v", res.Error)
	}
	promotedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == retainedViewID(destRoot, retainedOpID) && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})
	if res := app.execute(retainedResume); res.Error != nil || res.Snapshot.Revision != promotedSnap.Revision {
		t.Fatalf("replay promoted retained resume failed: %+v", res)
	}

	mu.Lock()
	totalStarts := len(startRequests)
	totalDiscards := discardCalls
	var sawRedownloadCompletedLog bool
	for _, entry := range idempotentLogs {
		if entry["command"] == "receive_redownload" &&
			entry["reason"] == "already_completed" &&
			entry["state"] == ReceiveTransferCompleted {
			sawRedownloadCompletedLog = true
			break
		}
	}
	mu.Unlock()
	if totalStarts != 4 || totalDiscards != 1 {
		t.Fatalf("unexpected side effects: starts=%d (want 4), discards=%d (want 1)", totalStarts, totalDiscards)
	}
	if !sawRedownloadCompletedLog {
		t.Fatal("expected host.receive_command_idempotent log for receive_redownload already_completed")
	}

	// Even after the share stops, replaying resume or redownload on an already-Completed row stays an idempotent no-op.
	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	stoppedCompletedRev := app.snapshotLocked().Revision
	app.mu.Unlock()
	if res := app.execute(resumeReq); res.Error != nil || res.Snapshot.Revision != stoppedCompletedRev {
		t.Fatalf("replay resume on completed transfer after share stop failed: %+v", res)
	}
	if res := app.execute(redownloadReq); res.Error != nil || res.Snapshot.Revision != stoppedCompletedRev {
		t.Fatalf("replay redownload on completed transfer after share stop failed: %+v", res)
	}
}

func TestControlRecoversAfterLostReceiveDownloadReply(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0x81
	fileID[0] = 0x82
	entry, err := catalog.NewFileEntry(fileID, "deck.pdf", 4_096, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry: %v", err)
	}
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{entry}},
	})
	destRoot := t.TempDir()
	started := make(chan struct{})
	var starts atomic.Int32
	app := newApplication("session", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		log:             func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			if starts.Add(1) == 1 {
				close(started)
			}
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(destRoot, "deck.pdf"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Destination: filepath.Join(destRoot, "deck.pdf"),
					},
				})
			}
			task.updateProgress(4_096, 1_024, 1_024, 512, engine.ContentPathDirect)
			return task, nil
		},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{ID: "open-1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL, Connectivity: "auto"}}); res.Error != nil {
		t.Fatalf("receive_open: %+v", res.Error)
	}
	openSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.RootLoaded
	})

	srv, err := listen(app, "secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	address := "ws://" + srv.address + "/control"
	options := &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer secret"}}}

	conn, _, err := websocket.Dial(ctx, address, options)
	if err != nil {
		t.Fatal(err)
	}
	var initial Message
	if err := wsjson.Read(ctx, conn, &initial); err != nil {
		t.Fatal(err)
	}
	downloadReq := Request{
		ID:          "1",
		Command:     "receive_download",
		OperationID: "receive:1",
		Receive: &ReceiveInput{
			SessionID:     openSnap.ReceiveSession.SessionID,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{"deck.pdf"},
		},
	}
	if err := wsjson.Write(ctx, conn, downloadReq); err != nil {
		t.Fatal(err)
	}
	// Wait until host admitted the download, then drop the socket before reading its reply.
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("host did not start receive transfer")
	}
	_ = conn.CloseNow()

	conn, _, err = websocket.Dial(ctx, address, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	if err := wsjson.Read(ctx, conn, &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Snapshot == nil || len(initial.Snapshot.Receives) != 1 || initial.Snapshot.Receives[0].OperationID != "receive:1" {
		t.Fatalf("reconnect snapshot missing live receive transfer: %+v", initial.Snapshot)
	}
	// Replay the exact unacknowledged request over the reconnected control socket.
	if err := wsjson.Write(ctx, conn, downloadReq); err != nil {
		t.Fatal(err)
	}
	var reply Message
	for {
		if err := wsjson.Read(ctx, conn, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.ID == downloadReq.ID {
			break
		}
	}
	if reply.Error != nil || reply.Snapshot == nil || starts.Load() != 1 {
		t.Fatalf("replayed receive_download failed or duplicated: err=%+v snapshot=%v starts=%d", reply.Error, reply.Snapshot != nil, starts.Load())
	}
}
