package desktop

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

type fakeReceiveSession struct {
	id             engine.TaskID
	mu             sync.Mutex
	state          engine.ReceiveSessionSnapshot
	events         chan engine.Observation
	changed        chan struct{}
	done           chan struct{}
	closed         atomic.Bool
	pages          map[catalog.DirectoryID]engine.ReceiveDirectoryPage
	pageErr        error
	pageErrByDir   map[catalog.DirectoryID]error
	pageGate       map[catalog.DirectoryID]chan struct{}
	pageStarted    chan catalog.DirectoryID
	pageCalls      atomic.Int32
	forceRefreshes []bool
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

func (f *fakeReceiveSession) ListDirectoryPage(ctx context.Context, dir catalog.DirectoryID, pageIndex uint32, forceRefresh bool) (engine.ReceiveDirectoryPage, error) {
	f.pageCalls.Add(1)
	f.mu.Lock()
	f.forceRefreshes = append(f.forceRefreshes, forceRefresh)
	if dir.IsZero() {
		dir = f.state.SyntheticRoot
	}
	gate := f.pageGate[dir]
	started := f.pageStarted
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- dir:
		default:
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return engine.ReceiveDirectoryPage{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.pageErrByDir[dir]; err != nil {
		return engine.ReceiveDirectoryPage{}, err
	}
	if f.pageErr != nil {
		return engine.ReceiveDirectoryPage{}, f.pageErr
	}
	page, ok := f.pages[dir]
	if !ok {
		return engine.ReceiveDirectoryPage{}, errors.New("directory not found")
	}
	page.DirectoryID = dir
	page.PageIndex = pageIndex
	if page.PageCount == 0 {
		page.PageCount = pageIndex + 1
	}
	return page, nil
}

func (f *fakeReceiveSession) StreamFilePreview(_ context.Context, _ engine.FilePreviewRequest, _ func(engine.FilePreviewMeta) (io.Writer, error)) error {
	return engine.ErrPreviewUnsupported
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
	instance[0] = root[0]
	if instance[0] == 0 {
		instance[0] = 0x42
	}
	f.state.State = engine.ReceiveSessionConnected
	f.state.ShareInstance = instance
	f.state.SyntheticRoot = root
	f.signalLocked()
}

func (f *fakeReceiveSession) emitScanProgress(dir catalog.DirectoryID, count uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state.ScanProgress = &engine.ReceiveCatalogScanProgress{
		DirectoryID:       dir,
		DiscoveredEntries: count,
	}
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
	if !result.Value.ShareInstance.IsZero() {
		f.state.ShareInstance = result.Value.ShareInstance
	}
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

// These fixtures simulate an authenticated sender terminating an admitted share.
func (a *Application) markShareInstanceStoppedLocked(instance catalog.ShareInstance) {
	a.applyReceiveStopLocked(engine.ReceiveStopEvidence{Source: engine.ReceiveShareStopSender, Instance: instance}, nil)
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
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 2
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
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Breadcrumbs) == 2 && len(s.ReceiveSession.Entries) == 1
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
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Breadcrumbs) == 1 && len(s.ReceiveSession.Entries) == 2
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
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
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
	if !rx.CanResume || !rx.CanDiscard || !rx.CanRedownload || rx.CanDismiss || rx.RestartReusableBytes != 4_000 {
		t.Fatalf("unexpected paused transfer flags: %+v", rx)
	}
	// Dismissing a transfer with retained checkpoints must be rejected to prevent disk orphans.
	if dismissRes := app.execute(Request{ID: "4b", Command: "receive_dismiss", OperationID: "dl-1"}); dismissRes.Error == nil {
		t.Fatalf("expected receive_dismiss to reject transfer with retained partial data")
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
		return len(s.Receives) == 1 && s.Receives[0].OperationID == "dl-1"
	})
	if discardCalls.Load() != 1 {
		t.Fatalf("expected 1 discard call, got %d", discardCalls.Load())
	}
}

func TestReceiveRetainedCrossRestartMatchingResumeDiscardAndRedownload(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var rootID catalog.DirectoryID
	var fileID catalog.FileID
	rootID[0] = 0x51
	fileID[0] = 0x61
	fileEntry, _ := catalog.NewFileEntry(fileID, "archive.tar", 20_000, catalog.ModifiedTime{})
	session := newFakeReceiveSession(map[catalog.DirectoryID]engine.ReceiveDirectoryPage{
		rootID: {DirectoryID: rootID, Entries: []catalog.Entry{fileEntry}},
	})

	var shareInst catalog.ShareInstance
	shareInst[0] = rootID[0] // matches fakeReceiveSession.markConnected(rootID)
	var retainedOpID, cleanupOpID, externalOpID receivecontract.OperationID
	retainedOpID[0] = 0xA1
	cleanupOpID[0] = 0xA2
	externalOpID[0] = 0xA3

	partialRules, err := transfer.NewPathSelectionRules([]string{"docs/guide.pdf"})
	if err != nil {
		t.Fatal(err)
	}

	destRoot := t.TempDir()
	var listMu sync.Mutex
	retainedList := recovery.Snapshot{
		Operations: []recovery.Operation{
			{
				ID:    retainedOpID,
				State: recovery.OperationResumable,
				Retained: &recovery.RetainedMetadata{
					ShareInstance:     shareInst,
					DestinationName:   "guide.pdf",
					PhysicalName:      "guide.pdf",
					EntryKind:         recovery.OperationKindDirectory,
					Selection:         &partialRules,
					PartialFiles:      1,
					StagedBytes:       12_345,
					PartialTotalBytes: 20_000,
				},
			},
			{
				ID:        cleanupOpID,
				State:     recovery.OperationCleanupPending,
				Attention: recovery.AttentionCleanup,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "old-share",
					PhysicalName:    "old-share",
					EntryKind:       recovery.OperationKindDirectory,
					StagedBytes:     5_000,
				},
			},
			{
				ID:      externalOpID,
				State:   recovery.OperationIncomplete,
				Running: true,
				Retained: &recovery.RetainedMetadata{
					DestinationName: "cli-active",
					PhysicalName:    "cli-active",
					EntryKind:       recovery.OperationKindFile,
				},
			},
		},
	}

	var startMu sync.Mutex
	var resumedReq engine.ReceiveRequest
	var resumedHandle receiveSessionHandle
	var discardedOps []receivecontract.OperationID

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { session.Close(); return nil },
		openReceiveSession: func(_ context.Context, _ engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			session.markConnected(rootID)
			return session, nil
		},
		listRetainedReceives: func(_ context.Context, _ string) (recovery.Snapshot, error) {
			listMu.Lock()
			defer listMu.Unlock()
			return retainedList.Clone(), nil
		},
		startReceive: func(_ context.Context, req engine.ReceiveRequest, handle receiveSessionHandle) (receiveTaskHandle, error) {
			startMu.Lock()
			resumedReq = req
			resumedHandle = handle
			startMu.Unlock()
			task := newFakeReceiveTask("engine:resume", filepath.Join(req.Destination, "guide.pdf"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   retainedOpID,
						Destination: filepath.Join(req.Destination, "guide.pdf"),
					},
				})
			}
			task.updateProgress(20_000, 12_345, 12_345, 1_000, engine.ContentPathDirect)
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			listMu.Lock()
			discardedOps = append(discardedOps, id)
			var remaining []recovery.Operation
			for _, op := range retainedList.Operations {
				if op.ID != id {
					remaining = append(remaining, op)
				}
			}
			retainedList.Operations = remaining
			listMu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	// 1. Refresh retained tasks before opening any link.
	if res := app.execute(Request{ID: "1", Command: "receive_refresh_retained", Receive: &ReceiveInput{Destination: destRoot}}); res.Error != nil {
		t.Fatalf("receive_refresh_retained failed: %+v", res.Error)
	}
	snap := waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 3 })
	if snap.active() {
		t.Fatalf("external running retained op must not mark desktop host active")
	}

	byID := make(map[string]ReceiveView, len(snap.Receives))
	for _, r := range snap.Receives {
		byID[r.OperationID] = r
	}
	resumable := byID[retainedViewID(destRoot, retainedOpID)]
	if !resumable.Retained || resumable.Continuation != ReceiveContinuationReopenNeeded || resumable.CanResume || !resumable.CanDiscard || resumable.CanDismiss || resumable.RestartReusableBytes != 12_345 {
		t.Fatalf("unexpected resumable retained view before link open: %+v", resumable)
	}
	cleanup := byID[retainedViewID(destRoot, cleanupOpID)]
	if !cleanup.Retained || cleanup.State != ReceiveTransferFailed || cleanup.Attention != "cleanup_pending" || cleanup.CanResume || !cleanup.CanDiscard || cleanup.CanDismiss {
		t.Fatalf("unexpected cleanup-pending retained view: %+v", cleanup)
	}
	external := byID[retainedViewID(destRoot, externalOpID)]
	if !external.Retained || !external.ExternalRunning || external.CanDiscard || external.CanPause || external.CanResume {
		t.Fatalf("unexpected external running retained view: %+v", external)
	}

	// 2. Discard the cleanup-pending retained operation directly from desktop.
	if res := app.execute(Request{ID: "2", Command: "receive_discard", OperationID: retainedViewID(destRoot, cleanupOpID)}); res.Error != nil {
		t.Fatalf("discard retained cleanup op failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool { return len(s.Receives) == 2 })

	// 3. Open the matching share link: retained op should flip from ReopenNeeded -> CanResume!
	if res := app.execute(Request{ID: "3", Command: "receive_open", Receive: &ReceiveInput{URL: fullURL}}); res.Error != nil {
		t.Fatalf("open matching share failed: %+v", res.Error)
	}
	matchedSnap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == retainedViewID(destRoot, retainedOpID) && r.CanResume && r.Continuation == ReceiveContinuationReady {
				return true
			}
		}
		return false
	})
	_ = matchedSnap

	// 4. Resume retained partial selection directly by its retained view ID.
	if res := app.execute(Request{ID: "4", Command: "receive_resume", OperationID: retainedViewID(destRoot, retainedOpID)}); res.Error != nil {
		t.Fatalf("resume retained op failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		for _, r := range s.Receives {
			if r.OperationID == retainedViewID(destRoot, retainedOpID) && !r.Retained && r.State == ReceiveTransferDownloading {
				return true
			}
		}
		return false
	})
	startMu.Lock()
	if resumedReq.Admission != engine.ReceiveResumeExisting || resumedReq.OperationID != retainedOpID ||
		resumedReq.Selection == nil || resumedReq.Selection.Mode() != transfer.SelectionByCatalogPath ||
		resumedHandle != session {
		t.Fatalf("unexpected resumed request: admission=%v op=%v sel=%v handleMatch=%v",
			resumedReq.Admission, resumedReq.OperationID, resumedReq.Selection, resumedHandle == session)
	}
	startMu.Unlock()
}

func TestReceiveRedownloadDiscardsReplacedRetainedOperation(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)
	var oldOpID receivecontract.OperationID
	oldOpID[0] = 0xB1
	destRoot := t.TempDir()

	var mu sync.Mutex
	var events []string
	var attempt int

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			mu.Lock()
			attempt++
			cur := attempt
			if req.Admission == engine.ReceiveRedownload {
				events = append(events, "redownload")
			} else {
				events = append(events, "start")
			}
			mu.Unlock()
			task := newFakeReceiveTask(engine.TaskID("rx"), filepath.Join(req.Destination, "file.bin"))
			task.onCancel = func(ft *fakeReceiveTask) {
				ft.finish(engine.TaskResult[engine.ReceiveResult]{
					Outcome: engine.OutcomeCancelled,
					Value: engine.ReceiveResult{
						Operation:   oldOpID,
						Destination: filepath.Join(req.Destination, "file.bin"),
						ItemFailures: engine.ReceiveItemFailures{
							Files: []engine.ReceiveFileFailure{{Path: "file.bin", Kind: engine.ReceiveFileFailureInterrupted}},
						},
						Recovery: engine.ReceiveRecoveryOutcome{
							Retention: engine.ReceiveRetentionCheckpoints,
							Reason:    engine.ReceiveRecoveryTransferFailure,
						},
					},
				})
			}
			if cur == 1 {
				task.updateProgress(1000, 500, 500, 100, engine.ContentPathRelay)
			} else {
				task.updateProgress(1000, 100, 0, 100, engine.ContentPathRelay)
			}
			return task, nil
		},
		discardReceive: func(_ context.Context, _ string, id receivecontract.OperationID, _ receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			mu.Lock()
			if id == oldOpID {
				events = append(events, "discard_old")
			}
			mu.Unlock()
			return recovery.DiscardReport{ID: id, Status: recovery.Discarded}, nil
		},
		log: func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	if res := app.execute(Request{
		ID: "1", Command: "receive_download", OperationID: "rd-1",
		Receive: &ReceiveInput{URL: fullURL, Destination: destRoot, SelectionMode: "all"},
	}); res.Error != nil {
		t.Fatalf("start failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferDownloading
	})
	if res := app.execute(Request{ID: "2", Command: "receive_pause", OperationID: "rd-1"}); res.Error != nil {
		t.Fatalf("pause failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused && s.Receives[0].CanRedownload
	})
	if paused := app.snapshot().Receives[0]; len(paused.ItemFailures) != 0 || paused.OmittedItemFailures != 0 {
		t.Fatalf("user-requested pause must not surface interrupted item failures: %+v", paused.ItemFailures)
	}
	if res := app.execute(Request{ID: "3", Command: "receive_redownload", OperationID: "rd-1"}); res.Error != nil {
		t.Fatalf("redownload failed: %+v", res.Error)
	}
	waitSnapshotCondition(t, app, func(s Snapshot) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 3
	})
	mu.Lock()
	got := strings.Join(events, ",")
	mu.Unlock()
	if got != "start,discard_old,redownload" {
		t.Fatalf("expected discard before redownload, got %q", got)
	}
}

func TestReceiveClearCompletedAndPriorityOrdering(t *testing.T) {
	now := time.Now()
	var retainedSmall, retainedLarge, pausedOpID receivecontract.OperationID
	retainedSmall[0] = 0x11
	retainedLarge[0] = 0x22
	pausedOpID[0] = 0x33

	app := newApplication("sess", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
	})
	t.Cleanup(func() { _ = app.close() })

	app.mu.Lock()
	app.receives["done-old"] = &receiveTransferRecord{
		id:          "done-old",
		displayName: "old.zip",
		displayKind: "file",
		createdAt:   now.Add(-2 * time.Minute),
		state:       ReceiveTransferCompleted,
	}
	app.receives["done-new"] = &receiveTransferRecord{
		id:          "done-new",
		displayName: "new.zip",
		displayKind: "file",
		createdAt:   now,
		state:       ReceiveTransferCompleted,
	}
	app.receives["active-1"] = &receiveTransferRecord{
		id:          "active-1",
		displayName: "movie.mkv",
		displayKind: "file",
		createdAt:   now.Add(-5 * time.Minute),
		state:       ReceiveTransferDownloading,
	}
	app.receives["paused-1"] = &receiveTransferRecord{
		id:          "paused-1",
		displayName: "photos",
		displayKind: "directory",
		createdAt:   now.Add(-1 * time.Minute),
		receiveOpID: pausedOpID,
		retention:   engine.ReceiveRetentionCheckpoints,
		state:       ReceiveTransferPaused,
	}
	app.applyRetainedSnapshotLocked("/tmp", recovery.Snapshot{Operations: []recovery.Operation{
		{ID: retainedSmall, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{
			DestinationName: "small.bin", EntryKind: recovery.OperationKindFile, StagedBytes: 1_000,
		}},
		{ID: retainedLarge, State: recovery.OperationResumable, Retained: &recovery.RetainedMetadata{
			DestinationName: "large.bin", EntryKind: recovery.OperationKindFile, StagedBytes: 9_000,
		}},
	}})
	app.mu.Unlock()

	snap := app.snapshot()
	gotIDs := make([]string, 0, len(snap.Receives))
	for _, view := range snap.Receives {
		gotIDs = append(gotIDs, view.OperationID)
	}
	wantOrder := []string{
		"active-1",
		"paused-1",
		retainedViewID("/tmp", retainedLarge),
		retainedViewID("/tmp", retainedSmall),
		"done-new",
		"done-old",
	}
	if strings.Join(gotIDs, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("unexpected receive order:\n got: %v\nwant: %v", gotIDs, wantOrder)
	}

	res := app.execute(Request{ID: "clear-1", Command: "receive_clear_completed"})
	if res.Error != nil || res.Snapshot == nil {
		t.Fatalf("receive_clear_completed failed: %+v", res.Error)
	}
	remaining := make([]string, 0, len(res.Snapshot.Receives))
	for _, view := range res.Snapshot.Receives {
		remaining = append(remaining, view.OperationID)
	}
	wantRemaining := []string{
		"active-1",
		"paused-1",
		retainedViewID("/tmp", retainedLarge),
		retainedViewID("/tmp", retainedSmall),
	}
	if strings.Join(remaining, ",") != strings.Join(wantRemaining, ",") {
		t.Fatalf("unexpected remaining receives after clear:\n got: %v\nwant: %v", remaining, wantRemaining)
	}

	// Clearing again with zero completed transfers stays a clean idempotent no-op.
	beforeRev := res.Snapshot.Revision
	res2 := app.execute(Request{ID: "clear-2", Command: "receive_clear_completed"})
	if res2.Error != nil || res2.Snapshot == nil || res2.Snapshot.Revision != beforeRev {
		t.Fatalf("expected idempotent no-op clear, got err=%+v rev=%d want=%d", res2.Error, res2.Snapshot.Revision, beforeRev)
	}
}

func TestReceiveDestinationPreservesWhitespaceAndRejectsBlank(t *testing.T) {
	fullURL, _, _ := testReceiveLinks(t)

	blankApp := newApplication("session-dest-blank", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           func(context.Context) error { return nil },
		log:             func(string, any) {},
		startReceive: func(_ context.Context, _ engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
			t.Errorf("startReceive must not be called for blank destinations")
			return nil, errors.New("unexpected startReceive")
		},
		listRetainedReceives: func(_ context.Context, root string) (recovery.Snapshot, error) {
			t.Errorf("listRetainedReceives must not be called for blank destination, got %q", root)
			return recovery.Snapshot{}, errors.New("unexpected listRetainedReceives")
		},
	})
	t.Cleanup(func() { _ = blankApp.close() })

	for i, blank := range []string{"", "   ", "\t\n"} {
		res := blankApp.execute(Request{
			ID:          "blank-dl-" + string(rune('a'+i)),
			Command:     "receive_download",
			OperationID: "blank-op-" + string(rune('a'+i)),
			Receive:     &ReceiveInput{URL: fullURL, Destination: blank, SelectionMode: "all"},
		})
		if res.Error == nil || res.Error.Code != "invalid_destination" {
			t.Fatalf("blank destination %q: expected invalid_destination, got %+v", blank, res.Error)
		}
		resRetained := blankApp.execute(Request{
			ID:      "blank-ret-" + string(rune('a'+i)),
			Command: "receive_refresh_retained",
			Receive: &ReceiveInput{Destination: blank},
		})
		if resRetained.Error != nil {
			t.Fatalf("blank retained root %q: unexpected error %+v", blank, resRetained.Error)
		}
	}
	if blankApp.discoveryRoot != "" {
		t.Fatalf("blank retained destinations must not bind discoveryRoot, got %q", blankApp.discoveryRoot)
	}

	candidates := []struct {
		name string
		leaf string
	}{
		{name: "trailing-nbsp", leaf: "downloads\u00A0"},
		{name: "trailing-ideographic-space", leaf: "downloads\u3000"},
		{name: "nbsp-only-leaf", leaf: "\u00A0"},
	}
	if runtime.GOOS != "windows" {
		candidates = append(candidates, struct {
			name string
			leaf string
		}{name: "trailing-ascii-space", leaf: "downloads "})
	}

	for _, tc := range candidates {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			chosen := filepath.Join(parent, tc.leaf)
			if err := os.Mkdir(chosen, 0o755); err != nil {
				t.Fatalf("mkdir %q: %v", chosen, err)
			}

			// Verify native output binding targets the chosen directory verbatim
			// without creating a trimmed sibling directory.
			auth, err := (filesystem.FilesystemOutput{RootPath: chosen, CreateRoot: true}).NewOutputAuthority(output.Config{})
			if err != nil {
				t.Fatalf("NewOutputAuthority(%q): %v", chosen, err)
			}
			if err := auth.PrepareDestination(context.Background()); err != nil {
				_ = auth.Close()
				t.Fatalf("PrepareDestination(%q): %v", chosen, err)
			}
			if err := auth.Close(); err != nil {
				t.Fatalf("Close(%q): %v", chosen, err)
			}
			if trimmed := strings.TrimSpace(chosen); trimmed != chosen && trimmed != parent && trimmed != parent+string(filepath.Separator) {
				if _, err := os.Stat(trimmed); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("trimmed sibling %q should not exist after binding %q (stat err=%v)", trimmed, chosen, err)
				}
			}

			downloadRootCh := make(chan string, 1)
			discoveryRootCh := make(chan string, 2)
			app := newApplication("session-dest-"+tc.name, dependencies{
				defaultFrontend: "https://front.example",
				load:            func() (relayconfig.Config, error) { return configured(), nil },
				close:           func(context.Context) error { return nil },
				log:             func(string, any) {},
				startReceive: func(_ context.Context, req engine.ReceiveRequest, _ receiveSessionHandle) (receiveTaskHandle, error) {
					downloadRootCh <- req.Destination
					task := newFakeReceiveTask(engine.TaskID("dl:"+tc.name), req.Destination)
					task.finish(engine.TaskResult[engine.ReceiveResult]{
						Outcome: engine.OutcomeSuccess,
						Value:   engine.ReceiveResult{Destination: filepath.Join(req.Destination, "file.bin")},
					})
					return task, nil
				},
				listRetainedReceives: func(_ context.Context, root string) (recovery.Snapshot, error) {
					discoveryRootCh <- root
					return recovery.Snapshot{}, nil
				},
			})
			t.Cleanup(func() { _ = app.close() })

			res := app.execute(Request{
				ID:          "dl",
				Command:     "receive_download",
				OperationID: "op-" + tc.name,
				Receive:     &ReceiveInput{URL: fullURL, Destination: chosen, SelectionMode: "all"},
			})
			if res.Error != nil {
				t.Fatalf("receive_download(%q) failed: %+v", chosen, res.Error)
			}
			select {
			case gotDownloadRoot := <-downloadRootCh:
				if gotDownloadRoot != chosen {
					t.Fatalf("startReceive destination = %q, want %q", gotDownloadRoot, chosen)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for startReceive")
			}

			snap := waitSnapshotCondition(t, app, func(s Snapshot) bool {
				return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
			})
			if snap.Receives[0].DestinationRoot != chosen {
				t.Fatalf("projected DestinationRoot = %q, want %q", snap.Receives[0].DestinationRoot, chosen)
			}

			resRet := app.execute(Request{
				ID:      "ret",
				Command: "receive_refresh_retained",
				Receive: &ReceiveInput{Destination: chosen},
			})
			if resRet.Error != nil {
				t.Fatalf("receive_refresh_retained(%q) failed: %+v", chosen, resRet.Error)
			}
			select {
			case gotRetainedRoot := <-discoveryRootCh:
				if gotRetainedRoot != chosen {
					t.Fatalf("retained scan root = %q, want %q", gotRetainedRoot, chosen)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for retained scan")
			}
		})
	}
}
