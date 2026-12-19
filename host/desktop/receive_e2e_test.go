package desktop

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/recovery"
	"github.com/windshare/windshare/engine/relayconfig"
)

type e2eFramePipe struct {
	sendMu       sync.RWMutex
	sendClosed   bool
	send         chan framechannel.Frame
	recv         chan framechannel.Frame
	done         chan struct{}
	once         sync.Once
	closed       chan struct{}
	stallAtBytes int64
	sentBytes    atomic.Int64
	stalledOnce  sync.Once
	stalled      chan struct{}
}

func newE2EFramePair() (*e2eFramePipe, *e2eFramePipe) {
	aToB := make(chan framechannel.Frame, 64)
	bToA := make(chan framechannel.Frame, 64)
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	a := &e2eFramePipe{send: aToB, recv: bToA, done: doneA, closed: doneB}
	b := &e2eFramePipe{send: bToA, recv: aToB, done: doneB, closed: doneA}
	return a, b
}

func (p *e2eFramePipe) Send(ctx context.Context, frame framechannel.Frame) error {
	if p.stallAtBytes > 0 && p.sentBytes.Add(int64(len(frame))) >= p.stallAtBytes {
		p.stalledOnce.Do(func() {
			if p.stalled != nil {
				close(p.stalled)
			}
		})
		select {
		case <-p.done:
			return errors.New("pipe closed")
		case <-p.closed:
			return errors.New("peer closed")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	copied := append(framechannel.Frame(nil), frame...)
	p.sendMu.RLock()
	defer p.sendMu.RUnlock()
	if p.sendClosed {
		return errors.New("pipe closed")
	}
	select {
	case <-p.done:
		return errors.New("pipe closed")
	case <-p.closed:
		return errors.New("peer closed")
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case <-p.done:
		return errors.New("pipe closed")
	case <-p.closed:
		return errors.New("peer closed")
	case <-ctx.Done():
		return ctx.Err()
	case p.send <- copied:
		return nil
	}
}

func (p *e2eFramePipe) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return p.Send(ctx, frame)
}

func (p *e2eFramePipe) Recv() <-chan framechannel.Frame { return p.recv }
func (p *e2eFramePipe) Done() <-chan struct{}           { return p.done }
func (p *e2eFramePipe) Err() error                      { return nil }
func (p *e2eFramePipe) State() framechannel.ChannelState {
	select {
	case <-p.done:
		return framechannel.Closed
	default:
		return framechannel.Open
	}
}

func (p *e2eFramePipe) Close() error {
	p.once.Do(func() {
		// Signal done first so senders blocked on a full send channel exit and
		// release sendMu.RLock before close(p.send) runs under sendMu.Lock.
		close(p.done)
		p.sendMu.Lock()
		p.sendClosed = true
		close(p.send)
		p.sendMu.Unlock()
	})
	return nil
}

type e2eReceiveConn struct {
	descriptor []byte
	channel    *e2eFramePipe
	done       chan struct{}
	once       sync.Once
}

func (c *e2eReceiveConn) Descriptor() []byte                    { return c.descriptor }
func (c *e2eReceiveConn) Channel() protocolsession.FrameChannel { return c.channel }
func (c *e2eReceiveConn) Done() <-chan struct{}                 { return c.done }
func (c *e2eReceiveConn) Err() error                            { return nil }
func (c *e2eReceiveConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		_ = c.channel.Close()
	})
	return nil
}

type e2eNoopTerminal struct{}

func (e2eNoopTerminal) StopRecovery()                 {}
func (e2eNoopTerminal) Cleanup(context.Context) error { return nil }

type e2eNoopPeerHandler struct{}

func (e2eNoopPeerHandler) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}
func (e2eNoopPeerHandler) Cancel(context.Context, protocolsession.Operation) error { return nil }
func (e2eNoopPeerHandler) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}
func (e2eNoopPeerHandler) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}
func (e2eNoopPeerHandler) Close() {}

func TestHostDesktopReceiveFullStackOverWebSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sourceRoot := t.TempDir()
	sharedDir := filepath.Join(sourceRoot, "bundle")
	subDir := filepath.Join(sharedDir, "docs")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	expectedGuide := []byte("WindShare native desktop end-to-end receive payload")
	expectedNotes := []byte("Root notes payload")
	if err := os.WriteFile(filepath.Join(subDir, "guide.txt"), expectedGuide, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "notes.txt"), expectedNotes, 0o600); err != nil {
		t.Fatal(err)
	}

	catalogBudget, err := catalog.NewBudgetAccount("e2e-sender", catalog.DefaultProcessBudgetLimits())
	if err != nil {
		t.Fatal(err)
	}
	cacheBudget, err := contentflow.NewProcessCacheBudget(contentflow.DefaultProcessBlockCacheBytes)
	if err != nil {
		t.Fatal(err)
	}
	revisions, err := content.NewHandlePool(content.HandlePoolConfig{
		Limits:     content.DefaultProcessCapacityLimits(),
		RetryAfter: content.DefaultCapacityRetryAfter,
	})
	if err != nil {
		t.Fatal(err)
	}

	const relayURL = "ws://memory.relay.example:8080"
	prepared, err := liveshare.PrepareSender(ctx, liveshare.SenderConfig{
		Source:           filesystem.ShareSource([]string{sharedDir}),
		Relays:           []string{relayURL},
		RevisionCapacity: revisions,
		CatalogBudget:    catalogBudget,
		CacheBudget:      cacheBudget,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := prepared.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if err := prepared.AuthorizeRegistration(); err != nil {
		t.Fatal(err)
	}
	factory, err := prepared.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{
		TerminalConnectivity: e2eNoopTerminal{},
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
			return e2eNoopPeerHandler{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = factory.Stop(context.Background(), "test done")
	})

	shareURL, err := prepared.Capability().URL("https://front.example")
	if err != nil {
		t.Fatal(err)
	}

	var dialCount atomic.Int32
	eng, err := engine.New(engine.Config{
		Receive: engine.ReceiveDependencies{
			ReceiverDial: func(_ context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
				dialCount.Add(1)
				senderCh, receiverCh := newE2EFramePair()
				go func() {
					if _, admitErr := factory.AdmitChannel(ctx, senderCh); admitErr != nil {
						_ = senderCh.Close()
					}
				}()
				return &e2eReceiveConn{
					descriptor: prepared.Registration().Descriptor,
					channel:    receiverCh,
					done:       make(chan struct{}),
				}, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	app := newApplication("e2e-session", dependencies{
		defaultFrontend: "https://front.example",
		load:            func() (relayconfig.Config, error) { return configured(), nil },
		close:           eng.Close,
		log:             func(string, any) {},
		openReceiveSession: func(ctx context.Context, req engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
			s, openErr := eng.OpenReceiveSession(ctx, req)
			if openErr != nil {
				return nil, openErr
			}
			return &engineReceiveSessionAdapter{session: s}, nil
		},
		startReceive: func(ctx context.Context, req engine.ReceiveRequest, handle receiveSessionHandle) (receiveTaskHandle, error) {
			if adapter, ok := handle.(*engineReceiveSessionAdapter); ok && adapter != nil {
				req.Session = adapter.session
			}
			req.Output = filesystem.FilesystemOutput{RootPath: req.Destination, CreateRoot: true}
			return eng.StartReceive(ctx, req)
		},
		discardReceive: func(ctx context.Context, root string, id receivecontract.OperationID, policy receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
			return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: root}).Discard(ctx, id, policy)
		},
	})
	srv, err := listen(app, "e2e-token")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		srv.close()
		if closeErr := app.close().Err; closeErr != nil {
			t.Errorf("app.close: %v", closeErr)
		}
	}()

	conn, _, err := websocket.Dial(ctx, "ws://"+srv.address+"/control", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer e2e-token"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()

	readUntil := func(pred func(Snapshot) bool) Snapshot {
		t.Helper()
		for {
			var msg Message
			if readErr := wsjson.Read(ctx, conn, &msg); readErr != nil {
				t.Fatalf("wsjson.Read: %v", readErr)
			}
			if msg.Error != nil {
				t.Fatalf("unexpected host error: %+v", msg.Error)
			}
			if msg.Snapshot != nil && pred(*msg.Snapshot) {
				return *msg.Snapshot
			}
		}
	}

	// Drain initial snapshot.
	readUntil(func(s Snapshot) bool { return s.SessionID == "e2e-session" })

	// 1. Open share link over WebSocket control channel: single-folder "bundle" auto-enters as root breadcrumb.
	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:      "1",
		Command: "receive_open",
		Receive: &ReceiveInput{URL: shareURL, Connectivity: "relay-only"},
	}); writeErr != nil {
		t.Fatal(writeErr)
	}

	innerSnap := readUntil(func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected &&
			s.ReceiveSession.RootLoaded && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Entries) == 2
	})
	if len(innerSnap.ReceiveSession.Breadcrumbs) != 1 || innerSnap.ReceiveSession.Breadcrumbs[0].Name != "bundle" {
		t.Fatalf("expected auto-entered single-folder breadcrumb 'bundle', got %+v", innerSnap.ReceiveSession.Breadcrumbs)
	}

	var docsEntry, notesEntry ReceiveEntryView
	for _, entry := range innerSnap.ReceiveSession.Entries {
		switch {
		case entry.Name == "docs" && entry.Kind == "directory":
			docsEntry = entry
		case entry.Name == "notes.txt" && entry.Kind == "file":
			notesEntry = entry
		}
	}
	if docsEntry.NodeID == "" || notesEntry.NodeID == "" {
		t.Fatalf("expected docs folder and notes.txt inside bundle, got %+v", innerSnap.ReceiveSession.Entries)
	}
	if notesEntry.CanonicalPath != "bundle/notes.txt" {
		t.Fatalf("expected canonical path bundle/notes.txt, got %q", notesEntry.CanonicalPath)
	}

	// 2. Browse into nested "docs" folder.
	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:      "2",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   innerSnap.ReceiveSession.SessionID,
			DirectoryID: docsEntry.NodeID,
			Name:        docsEntry.Name,
		},
	}); writeErr != nil {
		t.Fatal(writeErr)
	}
	docsSnap := readUntil(func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.BrowseLoading == nil && len(s.ReceiveSession.Breadcrumbs) == 2 && len(s.ReceiveSession.Entries) == 1
	})
	guideEntry := docsSnap.ReceiveSession.Entries[0]
	if guideEntry.Name != "guide.txt" || guideEntry.Kind != "file" || guideEntry.CanonicalPath != "bundle/docs/guide.txt" {
		t.Fatalf("unexpected guide entry: %+v", guideEntry)
	}

	// 3. Download single nested file by its canonical path on the SAME session (zero extra dial!).
	destRoot := t.TempDir()
	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:          "3",
		Command:     "receive_download",
		OperationID: "rx-e2e-1",
		Receive: &ReceiveInput{
			SessionID:     docsSnap.ReceiveSession.SessionID,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{guideEntry.CanonicalPath},
			DisplayName:   guideEntry.Name,
			DisplayKind:   "file",
		},
	}); writeErr != nil {
		t.Fatal(writeErr)
	}

	doneSnap := readUntil(func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
	})
	rx := doneSnap.Receives[0]
	if rx.Destination == "" || rx.PublishedFiles != 1 || rx.PublishedBytes != uint64(len(expectedGuide)) {
		t.Fatalf("unexpected completed receive view: %+v", rx)
	}
	gotBytes, err := os.ReadFile(rx.Destination)
	if err != nil {
		t.Fatalf("read downloaded file %q: %v", rx.Destination, err)
	}
	if string(gotBytes) != string(expectedGuide) {
		t.Fatalf("downloaded bytes mismatch: got %q, want %q", gotBytes, expectedGuide)
	}

	// 4. Download whole "bundle" folder via nodes selection while excluding "notes.txt".
	excludeDest := t.TempDir()
	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:          "4",
		Command:     "receive_download",
		OperationID: "rx-e2e-nodes",
		Receive: &ReceiveInput{
			SessionID:           docsSnap.ReceiveSession.SessionID,
			Destination:         excludeDest,
			SelectionMode:       "nodes",
			DefaultSelected:     false,
			IncludeDirectoryIDs: []string{innerSnap.ReceiveSession.Breadcrumbs[0].DirectoryID},
			ExcludeFileIDs:      []string{notesEntry.NodeID},
			DisplayName:         "bundle",
			DisplayKind:         "directory",
		},
	}); writeErr != nil {
		t.Fatal(writeErr)
	}
	nodesSnap := readUntil(func(s Snapshot) bool {
		for _, item := range s.Receives {
			if item.OperationID == "rx-e2e-nodes" && item.State == ReceiveTransferCompleted {
				return true
			}
		}
		return false
	})
	var nodesRx ReceiveView
	for _, item := range nodesSnap.Receives {
		if item.OperationID == "rx-e2e-nodes" {
			nodesRx = item
		}
	}
	if nodesRx.PublishedFiles != 1 {
		t.Fatalf("expected 1 file after excluding notes.txt, got %+v", nodesRx)
	}
	gotGuide, err := os.ReadFile(filepath.Join(nodesRx.Destination, "docs", "guide.txt"))
	if err != nil {
		t.Fatalf("expected non-excluded docs/guide.txt: %v", err)
	}
	if string(gotGuide) != string(expectedGuide) {
		t.Fatalf("guide.txt payload mismatch: got %q, want %q", gotGuide, expectedGuide)
	}
	if _, err := os.Stat(filepath.Join(nodesRx.Destination, "notes.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("excluded notes.txt should not exist: %v", err)
	}
	if dialCount.Load() != 1 {
		t.Fatalf("expected zero-rehandshake single dial for browse + attached downloads, got %d", dialCount.Load())
	}
}

func TestHostDesktopReceiveCrossRestartPartialResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sourceRoot := t.TempDir()
	sharedDir := filepath.Join(sourceRoot, "bundle")
	subDir := filepath.Join(sharedDir, "docs")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	expectedGuide := bytes.Repeat([]byte("WindShare-CrossRestart-Chunk-0123456789!"), 40_000) // ~1.6 MB
	if err := os.WriteFile(filepath.Join(subDir, "guide.bin"), expectedGuide, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "skipped.txt"), []byte("must not download"), 0o600); err != nil {
		t.Fatal(err)
	}

	catalogBudget, err := catalog.NewBudgetAccount("e2e-restart-sender", catalog.DefaultProcessBudgetLimits())
	if err != nil {
		t.Fatal(err)
	}
	cacheBudget, err := contentflow.NewProcessCacheBudget(contentflow.DefaultProcessBlockCacheBytes)
	if err != nil {
		t.Fatal(err)
	}
	revisions, err := content.NewHandlePool(content.HandlePoolConfig{
		Limits:     content.DefaultProcessCapacityLimits(),
		RetryAfter: content.DefaultCapacityRetryAfter,
	})
	if err != nil {
		t.Fatal(err)
	}

	prepared, err := liveshare.PrepareSender(ctx, liveshare.SenderConfig{
		Source:           filesystem.ShareSource([]string{sharedDir}),
		Relays:           []string{"ws://memory.relay.example:8080"},
		RevisionCapacity: revisions,
		CatalogBudget:    catalogBudget,
		CacheBudget:      cacheBudget,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prepared.Close() })
	if err := prepared.AuthorizeRegistration(); err != nil {
		t.Fatal(err)
	}
	factory, err := prepared.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{
		TerminalConnectivity: e2eNoopTerminal{},
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
			return e2eNoopPeerHandler{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = factory.Stop(context.Background(), "test done") })

	shareURL, err := prepared.Capability().URL("https://front.example")
	if err != nil {
		t.Fatal(err)
	}

	destRoot := t.TempDir()
	buildHost := func(sessionName string, stallBytes int64, stalled chan struct{}) *Application {
		eng, engErr := engine.New(engine.Config{
			Receive: engine.ReceiveDependencies{
				ReceiverDial: func(_ context.Context, _ engine.ReceiveDialRequest) (engine.ReceiveConnection, error) {
					senderCh, receiverCh := newE2EFramePair()
					senderCh.stallAtBytes = stallBytes
					senderCh.stalled = stalled
					go func() {
						if _, admitErr := factory.AdmitChannel(ctx, senderCh); admitErr != nil {
							_ = senderCh.Close()
						}
					}()
					return &e2eReceiveConn{
						descriptor: prepared.Registration().Descriptor,
						channel:    receiverCh,
						done:       make(chan struct{}),
					}, nil
				},
			},
		})
		if engErr != nil {
			t.Fatal(engErr)
		}
		return newApplication(sessionName, dependencies{
			defaultFrontend: "https://front.example",
			load:            func() (relayconfig.Config, error) { return configured(), nil },
			close:           eng.Close,
			log:             func(string, any) {},
			openReceiveSession: func(ctx context.Context, req engine.ReceiveSessionRequest) (receiveSessionHandle, error) {
				s, openErr := eng.OpenReceiveSession(ctx, req)
				if openErr != nil {
					return nil, openErr
				}
				return &engineReceiveSessionAdapter{session: s}, nil
			},
			startReceive: func(ctx context.Context, req engine.ReceiveRequest, handle receiveSessionHandle) (receiveTaskHandle, error) {
				if adapter, ok := handle.(*engineReceiveSessionAdapter); ok && adapter != nil {
					req.Session = adapter.session
				}
				req.Output = filesystem.FilesystemOutput{RootPath: req.Destination, CreateRoot: true}
				return eng.StartReceive(ctx, req)
			},
			listRetainedReceives: func(ctx context.Context, root string) (recovery.Snapshot, error) {
				return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: root}).List(ctx)
			},
			discardReceive: func(ctx context.Context, root string, id receivecontract.OperationID, policy receivecontract.DiscardPolicy) (recovery.DiscardReport, error) {
				return filesystem.Recovery(filesystem.RecoveryConfig{RootPath: root}).Discard(ctx, id, policy)
			},
		})
	}

	// Process 1: start a partial-selection download, pause mid-transfer, then shut down.
	stalled := make(chan struct{})
	app1 := buildHost("run-1", 600_000, stalled)
	if res := app1.execute(Request{
		ID:      "1",
		Command: "receive_open",
		Receive: &ReceiveInput{URL: shareURL, Connectivity: "relay-only"},
	}); res.Error != nil {
		t.Fatalf("app1 open: %+v", res.Error)
	}
	open1 := waitSnapshotCondition(t, app1, func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected
	})
	if res := app1.execute(Request{
		ID:          "2",
		Command:     "receive_download",
		OperationID: "partial-1",
		Receive: &ReceiveInput{
			SessionID:     open1.ReceiveSession.SessionID,
			Destination:   destRoot,
			SelectionMode: "paths",
			Paths:         []string{"bundle/docs/guide.bin"},
			DisplayName:   "guide.bin",
			DisplayKind:   "file",
		},
	}); res.Error != nil {
		t.Fatalf("app1 download: %+v", res.Error)
	}
	select {
	case <-stalled:
	case <-ctx.Done():
		t.Fatal("timed out waiting for partial download to stall mid-transfer")
	}
	if res := app1.execute(Request{ID: "3", Command: "receive_pause", OperationID: "partial-1"}); res.Error != nil {
		t.Fatalf("app1 pause: %+v", res.Error)
	}
	waitSnapshotCondition(t, app1, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferPaused && s.Receives[0].CanDiscard && !s.Receives[0].CanDismiss
	})
	if err := app1.close().Err; err != nil {
		t.Fatalf("app1 close: %v", err)
	}

	// Process 2 (fresh host simulating app restart): scan retained ops, open link, resume without re-selecting!
	app2 := buildHost("run-2", 0, nil)
	t.Cleanup(func() {
		if closeErr := app2.close().Err; closeErr != nil {
			t.Errorf("app2 close: %v", closeErr)
		}
	})
	if res := app2.execute(Request{
		ID:      "1",
		Command: "receive_refresh_retained",
		Receive: &ReceiveInput{Destination: destRoot},
	}); res.Error != nil {
		t.Fatalf("app2 refresh retained: %+v", res.Error)
	}
	retainedSnap := waitSnapshotCondition(t, app2, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].Retained && s.Receives[0].Continuation == ReceiveContinuationReopenNeeded
	})
	ret := retainedSnap.Receives[0]
	if !strings.HasPrefix(ret.OperationID, retainedViewIDPrefix) || ret.CanResume || !ret.CanDiscard || ret.CanDismiss {
		t.Fatalf("unexpected retained state before link open: %+v", ret)
	}

	newDefault := t.TempDir()
	if res := app2.execute(Request{
		ID: "change-default", Command: "receive_refresh_retained",
		Receive: &ReceiveInput{Destination: newDefault},
	}); res.Error != nil {
		t.Fatalf("app2 change download directory: %+v", res.Error)
	}
	app2.work.Wait()

	if res := app2.execute(Request{
		ID:      "2",
		Command: "receive_open",
		Receive: &ReceiveInput{URL: shareURL, Connectivity: "relay-only"},
	}); res.Error != nil {
		t.Fatalf("app2 open link: %+v", res.Error)
	}
	waitSnapshotCondition(t, app2, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].OperationID == ret.OperationID && s.Receives[0].CanResume && s.Receives[0].Continuation == ReceiveContinuationReady
	})

	if res := app2.execute(Request{ID: "3", Command: "receive_resume", OperationID: ret.OperationID}); res.Error != nil {
		t.Fatalf("app2 resume retained: %+v", res.Error)
	}
	doneSnap := waitSnapshotCondition(t, app2, func(s Snapshot) bool {
		return len(s.Receives) == 1 && s.Receives[0].State == ReceiveTransferCompleted
	})
	completed := doneSnap.Receives[0]
	rel, err := filepath.Rel(destRoot, completed.Destination)
	if err != nil || completed.DestinationRoot != destRoot || !filepath.IsLocal(rel) {
		t.Fatalf("resume left the original destination: %+v", completed)
	}
	if entries, err := os.ReadDir(newDefault); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected writes to the new default: %v, %v", entries, err)
	}
	gotBytes, err := os.ReadFile(completed.Destination)
	if err != nil {
		t.Fatalf("read resumed destination %q: %v", completed.Destination, err)
	}
	if !bytes.Equal(gotBytes, expectedGuide) {
		t.Fatalf("resumed file mismatch: got %d bytes, want %d bytes", len(gotBytes), len(expectedGuide))
	}
	if _, err := os.Stat(filepath.Join(destRoot, "skipped.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unselected sibling file should not exist: %v", err)
	}
	after, err := filesystem.Recovery(filesystem.RecoveryConfig{RootPath: destRoot}).List(ctx)
	if err != nil || len(after.Operations) != 0 {
		t.Fatalf("expected clean .windshare-tmp after resumed completion, got (%+v, %v)", after, err)
	}
}

func TestE2EFramePipeConcurrentSendClose(t *testing.T) {
	ctx := t.Context()
	for range 32 {
		a, b := newE2EFramePair()
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 32 {
					if err := a.Send(ctx, framechannel.Frame("frame")); err != nil {
						return
					}
				}
			})
		}
		wg.Go(func() {
			_ = a.Close()
		})
		wg.Wait()
		for range b.Recv() {
		}
		_ = b.Close()
	}

	// Closing a full pipe must unblock a waiting sender without deadlocking.
	synctest.Test(t, func(t *testing.T) {
		a, b := newE2EFramePair()
		for range cap(a.send) {
			if err := a.Send(t.Context(), framechannel.Frame("fill")); err != nil {
				t.Fatalf("fill send: %v", err)
			}
		}
		sendErr := make(chan error, 1)
		go func() {
			sendErr <- a.Send(t.Context(), framechannel.Frame("blocked"))
		}()
		synctest.Wait()
		if err := a.Close(); err != nil {
			t.Fatalf("close full pipe: %v", err)
		}
		if err := <-sendErr; err == nil {
			t.Fatal("expected error for send blocked on closed pipe")
		}
		for range b.Recv() {
		}
		_ = b.Close()
	})
}
