package desktop

import (
	"context"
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

func TestReceiveSingleFileSourceChangedAuthoritativeAcrossDismissReopenAndRetained(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileID catalog.FileID
	var shareInstance catalog.ShareInstance
	var retainedOpID, transferOpID receivecontract.OperationID
	rootID[0] = 0x91
	shareInstance[0] = rootID[0]
	fileID[0] = 0x92
	retainedOpID[0] = 0x93
	transferOpID[0] = 0x94
	fileEntry, err := catalog.NewFileEntry(fileID, "video.mp4", 4096, catalog.ModifiedTime{})
	if err != nil {
		t.Fatalf("NewFileEntry: %v", err)
	}
	destRoot := t.TempDir()
	selRules, err := transfer.NewPathSelectionRules([]string{"video.mp4"})
	if err != nil {
		t.Fatalf("NewPathSelectionRules: %v", err)
	}

	var (
		mu         sync.Mutex
		startCalls int
		sessions   []*fakeReceiveSession
	)
	task := newFakeReceiveTask(engine.TaskID("rx-single"), filepath.Join(destRoot, "video.mp4"))
	task.onCancel = func(ft *fakeReceiveTask) {
		ft.finish(engine.TaskResult[engine.ReceiveResult]{
			Outcome: engine.OutcomeCancelled,
			Value: engine.ReceiveResult{
				Operation:   transferOpID,
				Destination: filepath.Join(destRoot, "video.mp4"),
			},
		})
	}
	task.updateProgress(4096, 0, 0, 0, engine.ContentPathDirect)
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close: func(context.Context) error {
			mu.Lock()
			defer mu.Unlock()
			for _, s := range sessions {
				s.Close()
			}
			return nil
		},
		log: func(string, any) {},
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			s := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
				rootID: {DirectoryID: rootID, Entries: []catalog.Entry{fileEntry}},
			})
			s.markConnected(rootID)
			mu.Lock()
			sessions = append(sessions, s)
			mu.Unlock()
			return s, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			return recovery.Snapshot{Operations: []recovery.Operation{{
				ID:    retainedOpID,
				State: recovery.OperationResumable,
				Retained: &recovery.RetainedMetadata{
					ShareInstance:     shareInstance,
					DestinationName:   "video.mp4",
					PhysicalName:      "video.mp4",
					EntryKind:         recovery.OperationKindFile,
					Selection:         &selRules,
					StagedBytes:       2048,
					PartialTotalBytes: 4096,
				},
			}}}, nil
		},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			startCalls++
			mu.Unlock()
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
		return s.ReceiveSession != nil && s.ReceiveSession.SingleFile != nil && len(s.Receives) == 1 && s.Receives[0].CanResume
	})
	sid := openSnap.ReceiveSession.SessionID
	if openSnap.ReceiveSession.SingleFileSourceChanged {
		t.Fatalf("healthy single-file session should not be marked source_changed: %+v", openSnap.ReceiveSession)
	}

	// Start a direct single-file download to a fresh destination root so it does
	// not collide with the retained checkpoint, then settle it as SourceChanged.
	otherDest := t.TempDir()
	if res := app.execute(Request{
		ID: "3", Command: "receive_download", OperationID: "dl-single",
		Receive: &ReceiveInput{SessionID: sid, Destination: otherDest, SelectionMode: "paths", Paths: []string{"video.mp4"}},
	}); res.Error != nil {
		t.Fatalf("start single-file download: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-single" && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})

	task.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeFailed,
		Value: engine.ReceiveResult{
			Operation:   transferOpID,
			Destination: filepath.Join(otherDest, "video.mp4"),
			Recovery: engine.ReceiveRecoveryOutcome{
				Retention:   engine.ReceiveRetentionDiscarded,
				Reason:      engine.ReceiveRecoveryTransferFailure,
				SourceDrift: engine.ReceiveSourceDriftExhausted,
			},
		},
	})

	settled := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.SingleFileSourceChanged
	})
	var sawRetainedDrifted bool
	for _, r := range settled.Receives {
		if r.OperationID == retainedViewID(destRoot, retainedOpID) {
			sawRetainedDrifted = r.State == ReceiveTransferFailed &&
				r.Continuation == ReceiveContinuationSourceChanged &&
				!r.CanResume && r.RestartReusableBytes == 0
		}
	}
	if !sawRetainedDrifted {
		t.Fatalf("expected retained single-file op to project Failed+SourceChanged without CanResume, got %+v", settled.Receives)
	}

	// Resume on retained op and fresh download both before and after Dismiss must reject.
	if res := app.execute(Request{ID: "4", Command: "receive_resume", OperationID: retainedViewID(destRoot, retainedOpID)}); res.Error == nil || res.Error.Code != "receive_needs_new_link" {
		t.Fatalf("retained resume error = %+v, want receive_needs_new_link", res.Error)
	}
	if res := app.execute(Request{
		ID: "5", Command: "receive_download", OperationID: "dl-again-before-dismiss",
		Receive: &ReceiveInput{SessionID: sid, Destination: otherDest, SelectionMode: "paths", Paths: []string{"video.mp4"}},
	}); res.Error == nil || res.Error.Code != "receive_needs_new_link" {
		t.Fatalf("single-file redownload before dismiss = %+v, want receive_needs_new_link", res.Error)
	}
	if res := app.execute(Request{ID: "6", Command: "receive_dismiss", OperationID: "dl-single"}); res.Error != nil {
		t.Fatalf("dismiss single-file transfer: %+v", res.Error)
	}
	if res := app.execute(Request{
		ID: "7", Command: "receive_download", OperationID: "dl-again-after-dismiss",
		Receive: &ReceiveInput{SessionID: sid, Destination: otherDest, SelectionMode: "paths", Paths: []string{"video.mp4"}},
	}); res.Error == nil || res.Error.Code != "receive_needs_new_link" {
		t.Fatalf("single-file redownload after dismiss = %+v, want receive_needs_new_link", res.Error)
	}

	// Reopening the same single-file link must immediately project SingleFileSourceChanged.
	if res := app.execute(Request{ID: "8", Command: "receive_close_session"}); res.Error != nil {
		t.Fatalf("close session: %+v", res.Error)
	}
	if res := app.execute(Request{ID: "9", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("reopen: %+v", res.Error)
	}
	reopened := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.SessionID != sid && s.ReceiveSession.SingleFile != nil
	})
	if !reopened.ReceiveSession.SingleFileSourceChanged {
		t.Fatalf("reopened single-file session should retain SingleFileSourceChanged=true: %+v", reopened.ReceiveSession)
	}
	if res := app.execute(Request{
		ID: "10", Command: "receive_download", OperationID: "dl-after-reopen",
		Receive: &ReceiveInput{SessionID: reopened.ReceiveSession.SessionID, Destination: otherDest, SelectionMode: "paths", Paths: []string{"video.mp4"}},
	}); res.Error == nil || res.Error.Code != "receive_needs_new_link" {
		t.Fatalf("download after reopen = %+v, want receive_needs_new_link", res.Error)
	}

	// ShareStopped still takes precedence over SourceChanged once the share ends.
	app.mu.Lock()
	app.markShareInstanceStoppedLocked(shareInstance)
	app.mu.Unlock()
	if res := app.execute(Request{
		ID: "11", Command: "receive_download", OperationID: "dl-after-stop",
		Receive: &ReceiveInput{SessionID: reopened.ReceiveSession.SessionID, Destination: otherDest, SelectionMode: "paths", Paths: []string{"video.mp4"}},
	}); res.Error == nil || res.Error.Code != "share_stopped" {
		t.Fatalf("download after share stop = %+v, want share_stopped", res.Error)
	}
	mu.Lock()
	calls := startCalls
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected only the initial transfer to launch, got %d startReceive calls", calls)
	}
}
