package desktop

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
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
	send   chan framechannel.Frame
	recv   chan framechannel.Frame
	done   chan struct{}
	once   sync.Once
	closed chan struct{}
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
	copied := append(framechannel.Frame(nil), frame...)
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
		close(p.done)
		close(p.send)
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
		discardReceive: func(ctx context.Context, root string, id receivecontract.OperationID) (recovery.DiscardReport, error) {
			return filesystem.Recovery(root).Discard(ctx, id)
		},
	})
	srv, err := listen(app, "e2e-token")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		srv.close()
		if closeErr := app.close(); closeErr != nil {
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

	// 1. Open share link over WebSocket control channel.
	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:      "1",
		Command: "receive_open",
		Receive: &ReceiveInput{URL: shareURL, Connectivity: "relay-only"},
	}); writeErr != nil {
		t.Fatal(writeErr)
	}

	rootSnap := readUntil(func(s Snapshot) bool {
		return s.ReceiveSession != nil && s.ReceiveSession.State == ReceiveSessionConnected && !s.ReceiveSession.LoadingPage && len(s.ReceiveSession.Entries) == 1
	})
	rootFolder := rootSnap.ReceiveSession.Entries[0]
	if rootFolder.Kind != "directory" || rootFolder.Name != "bundle" {
		t.Fatalf("expected shared root folder 'bundle', got %+v", rootFolder)
	}

	// 2. Browse into "bundle", then into nested "docs" folder.
	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:      "2",
		Command: "receive_browse",
		Receive: &ReceiveInput{
			SessionID:   rootSnap.ReceiveSession.SessionID,
			DirectoryID: rootFolder.NodeID,
			Name:        rootFolder.Name,
		},
	}); writeErr != nil {
		t.Fatal(writeErr)
	}
	innerSnap := readUntil(func(s Snapshot) bool {
		return s.ReceiveSession != nil && !s.ReceiveSession.LoadingPage && len(s.ReceiveSession.Breadcrumbs) == 2 && len(s.ReceiveSession.Entries) == 2
	})

	var docsEntry ReceiveEntryView
	for _, entry := range innerSnap.ReceiveSession.Entries {
		if entry.Name == "docs" && entry.Kind == "directory" {
			docsEntry = entry
		}
	}
	if docsEntry.NodeID == "" {
		t.Fatalf("docs folder missing from entries: %+v", innerSnap.ReceiveSession.Entries)
	}

	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:      "3",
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
		return s.ReceiveSession != nil && !s.ReceiveSession.LoadingPage && len(s.ReceiveSession.Breadcrumbs) == 3 && len(s.ReceiveSession.Entries) == 1
	})
	guideEntry := docsSnap.ReceiveSession.Entries[0]
	if guideEntry.Name != "guide.txt" || guideEntry.Kind != "file" || guideEntry.CanonicalPath != "bundle/docs/guide.txt" {
		t.Fatalf("unexpected guide entry: %+v", guideEntry)
	}

	// 3. Download single nested file by its canonical path on the SAME session (zero extra dial!).
	destRoot := t.TempDir()
	if writeErr := wsjson.Write(ctx, conn, Request{
		ID:          "4",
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
	if dialCount.Load() != 1 {
		t.Fatalf("expected zero-rehandshake single dial for browse + attached download, got %d", dialCount.Load())
	}
}
