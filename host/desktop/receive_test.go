package desktop

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

type fakeReceiveSession struct {
	id        engine.TaskID
	mu        sync.Mutex
	state     engine.ReceiveSessionSnapshot
	events    chan engine.Observation
	changed   chan struct{}
	done      chan struct{}
	closed    atomic.Bool
	pages     map[catalog.DirectoryID]engine.ReceiveDirectoryPage
	pageErr   error
	pageCalls atomic.Int32
}

func newFakeReceiveSession(pages map[catalog.DirectoryID]engine.ReceiveDirectoryPage) *fakeReceiveSession {
	return &fakeReceiveSession{
		id:      "engine:rs1",
		state:   engine.ReceiveSessionSnapshot{State: engine.ReceiveSessionConnecting, Connectivity: engine.ConnectivityAuto},
		events:  make(chan engine.Observation, 4),
		changed: make(chan struct{}),
		done:    make(chan struct{}),
		pages:   pages,
	}
}

func (f *fakeReceiveSession) ID() engine.TaskID { return f.id }
func (f *fakeReceiveSession) Snapshot() engine.ReceiveSessionSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}
func (f *fakeReceiveSession) Changes() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed
}
func (f *fakeReceiveSession) Done() <-chan struct{}                   { return f.done }
func (f *fakeReceiveSession) Observations() <-chan engine.Observation { return f.events }

func (f *fakeReceiveSession) ListDirectoryPage(_ context.Context, dir catalog.DirectoryID, pageIndex uint32, _ bool) (engine.ReceiveDirectoryPage, error) {
	f.pageCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pageErr != nil {
		return engine.ReceiveDirectoryPage{}, f.pageErr
	}
	if dir.IsZero() {
		dir = f.state.SyntheticRoot
	}
	page, ok := f.pages[dir]
	if !ok {
		return engine.ReceiveDirectoryPage{}, errors.New("directory not found")
	}
	page.DirectoryID = dir
	page.PageIndex = pageIndex
	return page, nil
}

func (f *fakeReceiveSession) Close() {
	if !f.closed.CompareAndSwap(false, true) {
		return
	}
	f.mu.Lock()
	f.state.State = engine.ReceiveSessionClosed
	f.state.Result = &engine.TaskResult[engine.ReceiveSessionResult]{
		Outcome:      engine.OutcomeCancelled,
		Observations: observationstream.Completion{},
	}
	close(f.events)
	close(f.done)
	f.signalLocked()
	f.mu.Unlock()
}

func (f *fakeReceiveSession) markConnected(root catalog.DirectoryID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var instance catalog.ShareInstance
	instance[0] = 0x42
	f.state.State = engine.ReceiveSessionConnected
	f.state.ShareInstance = instance
	f.state.SyntheticRoot = root
	f.signalLocked()
}

func (f *fakeReceiveSession) signalLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

type fakeReceiveTask struct {
	id        engine.TaskID
	mu        sync.Mutex
	state     engine.ReceiveSnapshot
	events    chan engine.Observation
	changed   chan struct{}
	done      chan struct{}
	cancelled atomic.Bool
	finished  bool
	onCancel  func(*fakeReceiveTask)
}

func newFakeReceiveTask(id engine.TaskID, dest string) *fakeReceiveTask {
	return &fakeReceiveTask{
		id:      id,
		state:   engine.ReceiveSnapshot{State: engine.TaskRunning, Phase: engine.ReceivePreparing, Destination: dest},
		events:  make(chan engine.Observation, 4),
		changed: make(chan struct{}),
		done:    make(chan struct{}),
	}
}

func (f *fakeReceiveTask) ID() engine.TaskID { return f.id }
func (f *fakeReceiveTask) Snapshot() engine.ReceiveSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}
func (f *fakeReceiveTask) Changes() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed
}
func (f *fakeReceiveTask) Done() <-chan struct{}                   { return f.done }
func (f *fakeReceiveTask) Observations() <-chan engine.Observation { return f.events }

func (f *fakeReceiveTask) Cancel() {
	f.cancelled.Store(true)
	if f.onCancel != nil {
		f.onCancel(f)
	}
}

func (f *fakeReceiveTask) updateProgress(discovered, completed, reusable, bps uint64, path engine.ContentPath) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state.Phase = engine.ReceiveRunning
	f.state.ContentPath = path
	f.state.BytesPerSecond = bps
	f.state.Progress = transfer.ReceiveProgressSnapshot{
		DiscoveredFiles:      1,
		DiscoveredBytes:      discovered,
		VerifiedBytes:        completed,
		RestartReusableBytes: reusable,
		Discovery:            transfer.DiscoveryComplete,
		CountersExact:        true,
	}
	f.signalLocked()
}

func (f *fakeReceiveTask) finish(result engine.TaskResult[engine.ReceiveResult]) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finished {
		return
	}
	f.finished = true
	f.state.State = engine.TaskFinished
	f.state.Phase = engine.ReceiveFinished
	f.state.BytesPerSecond = 0
	if !result.Value.Operation.IsZero() {
		f.state.Operation = result.Value.Operation
	}
	if result.Value.Destination != "" {
		f.state.Destination = result.Value.Destination
	}
	f.state.Progress = result.Value.Transfer.Progress
	f.state.Result = &result
	close(f.events)
	close(f.done)
	f.signalLocked()
}

func (f *fakeReceiveTask) signalLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func waitSnapshotCondition(t *testing.T, app *Application, pred func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap := app.snapshot()
		if pred(snap) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for snapshot condition; last=%+v", app.snapshot())
	return Snapshot{}
}

func testReceiveLinks(t *testing.T) (fullURL, baseURL, separateKey string) {
	t.Helper()
	pub := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)).Public().(ed25519.PublicKey)
	secret := make([]byte, link.ReadSecretBytes)
	secret[0] = 0xAB
	capLink, err := link.NewSenderAuthenticated(secret, pub, []string{"https://relay.example"})
	if err != nil {
		t.Fatalf("new capability: %v", err)
	}
	fullURL, err = capLink.URL("https://front.example")
	if err != nil {
		t.Fatalf("capability URL: %v", err)
	}
	parts := strings.SplitN(fullURL, "#", 2)
	if len(parts) != 2 {
		t.Fatalf("expected fragment in URL %q", fullURL)
	}
	return fullURL, parts[0], parts[1]
}

func TestReceiveOpenSeparateKeyAndProgressiveBrowse(t *testing.T) {
	fullURL, baseURL, key := testReceiveLinks(t)
	var rootID, albumID catalog.DirectoryID
	var fileID, nestedID catalog.FileID
	rootID[0] = 0x01
	albumID[0] = 0x02
	fileID[0] = 0x11
	nestedID[0] = 0x12

	rootDirEntry, _ := catalog.NewDirectoryEntry(albumID, "album", catalog.ModifiedTime{})
	rootFileEntry, _ := catalog.NewFileEntry(fileID, "readme.txt", 128, catalog.ModifiedTime{})
	nestedFileEntry, _ := catalog.NewFileEntry(nestedID, "track.flac", 4096, catalog.ModifiedTime{})

	fakeSession := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID:  {DirectoryID: rootID, Entries: []catalog.Entry{rootDirEntry, rootFileEntry}},
		albumID: {DirectoryID: albumID, Entries: []catalog.Entry{nestedFileEntry}},
	})

	var logMu sync.Mutex
	var logs []string
	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { fakeSession.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			go func() {
				time.Sleep(15 * time.Millisecond)
				fakeSession.markConnected(rootID)
			}()
			return fakeSession, nil
		},
		log: func(event string, payload any) {
			raw, _ := json.Marshal(payload)
			logMu.Lock()
			logs = append(logs, event+":"+string(raw))
			logMu.Unlock()
		},
	})
	t.Cleanup(func() { _ = app.close() })

	// 1. Invalid URL rejected with structured code.
	bad := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: "not-a-url"}})
	if bad.Error == nil || bad.Error.Code != "invalid_receive_link" {
		t.Fatalf("expected invalid_receive_link, got %+v", bad.Error)
	}

	// 2. Keyless URL transitions stage to needs_key.
	needsKey := app.execute(Request{ID: "2", Command: "receive_open", Receive: &ReceiveInput{URL: baseURL}})
	if needsKey.Error != nil || needsKey.Snapshot == nil || needsKey.Snapshot.ReceiveSession == nil {
		t.Fatalf("expected needs_key snapshot, got %+v", needsKey)
	}
	if needsKey.Snapshot.ReceiveSession.State != ReceiveSessionNeedsKey {
		t.Fatalf("expected needs_key, got %q", needsKey.Snapshot.ReceiveSession.State)
	}

	// 3. Wrong key rejected while stage remains needs_key.
	wrongKey := app.execute(Request{ID: "3", Command: "receive_open", Receive: &ReceiveInput{SeparateKey: "not-valid-key"}})
	if wrongKey.Error == nil || wrongKey.Error.Code != "invalid_receive_key" {
		t.Fatalf("expected invalid_receive_key, got %+v", wrongKey.Error)
	}

	// 4. Correct separate key (omitting URL to verify pendingURL fallback) connects and loads root page 0.
	opened := app.execute(Request{ID: "4", Command: "receive_open", Receive: &ReceiveInput{SeparateKey: key}})
	if opened.Error != nil {
		t.Fatalf("receive_open with key failed: %+v", opened.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && !s.ReceiveSession.LoadingPage && len(s.ReceiveSession.Entries) == 2
	})
	if snap.ReceiveSession.SingleFile != nil {
		t.Fatalf("multi-entry root should not be single file: %+v", snap.ReceiveSession.SingleFile)
	}
	if snap.ReceiveSession.Entries[1].CanonicalPath != "readme.txt" {
		t.Fatalf("unexpected root canonical path: %+v", snap.ReceiveSession.Entries[1])
	}

	// 5. Browse into subdir "album" and verify breadcrumb + canonical path.
	browseRes := app.execute(Request{
		ID:      "5",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   snap.ReceiveSession.SessionID,
			DirectoryID: encodeIdentity(albumID[:]),
			Name:        "album",
		},
	})
	if browseRes.Error != nil {
		t.Fatalf("browse album failed: %+v", browseRes.Error)
	}
	subSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && !s.ReceiveSession.LoadingPage && len(s.ReceiveSession.Breadcrumbs) == 2 && len(s.ReceiveSession.Entries) == 1
	})
	if subSnap.ReceiveSession.Entries[0].CanonicalPath != "album/track.flac" {
		t.Fatalf("expected canonical path album/track.flac, got %q", subSnap.ReceiveSession.Entries[0].CanonicalPath)
	}

	// 6. Jump back to root via breadcrumb index 0.
	rootIdx := 0
	backRes := app.execute(Request{
		ID:      "6",
		Command: "receive_browse",
		Receive: &ReceiveInput{SessionID: subSnap.ReceiveSession.SessionID, BreadcrumbIndex: &rootIdx},
	})
	if backRes.Error != nil {
		t.Fatalf("browse back failed: %+v", backRes.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && !s.ReceiveSession.LoadingPage && len(s.ReceiveSession.Breadcrumbs) == 1 && len(s.ReceiveSession.Entries) == 2
	})

	// 7. Privacy check: raw URL & separate key must never appear in logs.
	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if strings.Contains(joined, key) || strings.Contains(joined, fullURL) {
		t.Fatalf("support logs leaked secret key or URL")
	}
}

func TestReceiveDownloadPauseResumeDiscardAndMultiSessionLifecycle(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootA, rootB catalog.DirectoryID
	var fileA catalog.FileID
	rootA[0] = 0x21
	rootB[0] = 0x22
	fileA[0] = 0x31
	singleEntry, _ := catalog.NewFileEntry(fileA, "movie.mkv", 10_000, catalog.ModifiedTime{})

	sessionA := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootA: {DirectoryID: rootA, Entries: []catalog.Entry{singleEntry}},
	})
	sessionB := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootB: {DirectoryID: rootB, Entries: []catalog.Entry{singleEntry}},
	})
	var openCount atomic.Int32

	destRoot := t.TempDir()
	var opID receivecontract.OperationID
	opID[0] = 0x77

	var startMu sync.Mutex
	var startRequests []engine.ReceiveRequest
	var startSessions []receiveSessionHandle
	var currentTask *fakeReceiveTask
	var discardCalls atomic.Int32

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { sessionA.Close(); sessionB.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			if openCount.Add(1) == 1 {
				sessionA.markConnected(rootA)
				return sessionA, nil
			}
			sessionB.markConnected(rootB)
			return sessionB, nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, handle receiveSessionHandle) (receiveTaskHandle, error) {
			startMu.Lock()
			startRequests = append(startRequests, req)
			startSessions = append(startSessions, handle)
			attempt := len(startRequests)
			task := newFakeReceiveTask(engine.TaskID("engine:rx"), filepath.Join(req.Destination, "movie.mkv"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   opID,
						Destination: filepath.Join(req.Destination, "movie.mkv"),
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
						Transfer: transfer.JobResult{
							Progress: transfer.ReceiveProgressSnapshot{
								DiscoveredFiles:      1,
								DiscoveredBytes:      10_000,
								VerifiedBytes:        4_000,
								RestartReusableBytes: 4_000,
								Discovery:            transfer.DiscoveryComplete,
								CountersExact:        true,
							},
						},
					},
				})
			}
			currentTask = task
			startMu.Unlock()
			if attempt == 1 {
				task.updateProgress(10_000, 4_000, 4_000, 2_000, engine.ContentPathDirect)
			}
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID) (recovery.DiscardReport, error) {
			discardCalls.Add(1)
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	// Open session A and wait for single-file auto-detection.
	if res := app.execute(Request{ID: "1", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open A failed: %+v", res.Error)
	}
	snapA := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.SingleFile != nil
	})
	if snapA.ReceiveSession.SingleFile.Name != "movie.mkv" {
		t.Fatalf("expected single file movie.mkv, got %+v", snapA.ReceiveSession.SingleFile)
	}

	// Start download from session A.
	dlRes := app.execute(Request{
		ID:          "2",
		Command:     "receive_download",
		OperationID: "dl-1",
		Receive: &ReceiveInput{
			SessionID:     snapA.ReceiveSession.SessionID,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{"movie.mkv"},
		},
	})
	if dlRes.Error != nil {
		t.Fatalf("receive_download failed: %+v", dlRes.Error)
	}
	dlSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	if !dlSnap.active() || dlSnap.Receives[0].ContentPath != "direct" || dlSnap.Receives[0].BytesPerSecond != 2_000 {
		t.Fatalf("unexpected active download snapshot: %+v", dlSnap.Receives[0])
	}

	// Open share B on stage while download A is still active: session A MUST stay open!
	if res := app.execute(Request{ID: "3", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open B failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.SessionID != snapA.ReceiveSession.SessionID && s.ReceiveSession.State == ReceiveSessionConnected
	})
	if sessionA.closed.Load() {
		t.Fatalf("session A closed prematurely while download dl-1 was active")
	}

	// Pause download A: session A has no more active transfers and is off stage, so it auto-closes!
	if res := app.execute(Request{ID: "4", Command: "receive_pause", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("receive_pause failed: %+v", res.Error)
	}
	pausedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused
	})
	if !sessionA.closed.Load() {
		t.Fatalf("expected detached session A to close once download paused")
	}
	rx := pausedSnap.Receives[0]
	if !rx.CanResume || !rx.CanDiscard || !rx.CanRedownload || !rx.CanDismiss || rx.RestartReusableBytes != 4_000 {
		t.Fatalf("unexpected paused transfer flags: %+v", rx)
	}

	// Resume download A: should call ReceiveResumeExisting with opID and standalone (nil session because session A closed).
	if res := app.execute(Request{ID: "5", Command: "receive_resume", OperationID: "dl-1"}); res.Error != nil {
		t.Fatalf("receive_resume failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		startMu.Lock()
		defer startMu.Unlock()
		return len(startRequests) == 2
	})
	startMu.Lock()
	if startRequests[0].Admission != engine.ReceiveCreateOrResume || startSessions[0] != sessionA {
		t.Fatalf("attempt 1 expected attached CreateOrResume, got admission=%v session=%v", startRequests[0].Admission, startSessions[0])
	}
	if startRequests[1].Admission != engine.ReceiveResumeExisting || startRequests[1].OperationID != opID || startSessions[1] != nil {
		t.Fatalf("attempt 2 expected standalone ResumeExisting with opID, got admission=%v op=%v session=%v", startRequests[1].Admission, startRequests[1].OperationID, startSessions[1])
	}
	task2 := currentTask
	startMu.Unlock()

	// Complete attempt 2.
	task2.finish(engine.TaskResult[engine.ReceiveResult]{
		Outcome: engine.OutcomeSuccess,
		Value: engine.ReceiveResult{
			Operation:   opID,
			Destination: filepath.Join(destRoot, "movie.mkv"),
			Transfer: transfer.JobResult{
				Progress: transfer.ReceiveProgressSnapshot{
					DiscoveredFiles: 1,
					DiscoveredBytes: 10_000,
					PublishedFiles:  1,
					PublishedBytes:  10_000,
					VerifiedBytes:   10_000,
					Discovery:       transfer.DiscoveryComplete,
					CountersExact:   true,
				},
			},
		},
	})
	doneSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
	})
	if !doneSnap.Receives[0].CanDismiss || doneSnap.Receives[0].CanDiscard || doneSnap.Receives[0].CanResume {
		t.Fatalf("unexpected completed transfer flags: %+v", doneSnap.Receives[0])
	}

	// Start another transfer, pause it, discard its retained checkpoints, and dismiss it.
	if res := app.execute(Request{
		ID:          "6",
		Command:     "receive_download",
		OperationID: "dl-2",
		Receive:     &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("dl-2 start failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })
	if res := app.execute(Request{ID: "7", Command: "receive_pause", OperationID: "dl-2"}); res.Error != nil {
		t.Fatalf("dl-2 pause failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-2" && r.State == ReceiveTransferPaused {
				return true
			}
		}
		return false
	})
	if res := app.execute(Request{ID: "8", Command: "receive_discard", OperationID: "dl-2"}); res.Error != nil {
		t.Fatalf("dl-2 discard failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == "dl-2" && !r.CanDiscard && r.RestartReusableBytes == 0 {
				return true
			}
		}
		return false
	})
	if discardCalls.Load() != 1 {
		t.Fatalf("expected 1 discard call, got %d", discardCalls.Load())
	}
	if res := app.execute(Request{ID: "9", Command: "receive_dismiss", OperationID: "dl-2"}); res.Error != nil {
		t.Fatalf("dl-2 dismiss failed: %+v", res.Error)
	}
	if len(app.snapshot().Receives) != 1 {
		t.Fatalf("expected 1 receive after dismiss, got %d", len(app.snapshot().Receives))
	}
}
