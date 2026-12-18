package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/adapters/filesystem"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/link"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/engine/internal/receive"
	"github.com/windshare/windshare/engine/internal/task"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
)

type pipeFrameChannel struct {
	sendMu     sync.RWMutex
	sendClosed bool
	send       chan framechannel.Frame
	recv       chan framechannel.Frame
	done       chan struct{}
	once       sync.Once
	closed     chan struct{}
	sentCount  atomic.Int64
}

func newFramePipe() (*pipeFrameChannel, *pipeFrameChannel) {
	aToB := make(chan framechannel.Frame, 64)
	bToA := make(chan framechannel.Frame, 64)
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	a := &pipeFrameChannel{send: aToB, recv: bToA, done: doneA, closed: doneB}
	b := &pipeFrameChannel{send: bToA, recv: aToB, done: doneB, closed: doneA}
	return a, b
}

func (p *pipeFrameChannel) Send(ctx context.Context, frame framechannel.Frame) error {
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
		p.sentCount.Add(1)
		return nil
	}
}

func (p *pipeFrameChannel) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return p.Send(ctx, frame)
}

func (p *pipeFrameChannel) Recv() <-chan framechannel.Frame { return p.recv }
func (p *pipeFrameChannel) Done() <-chan struct{}           { return p.done }
func (p *pipeFrameChannel) Err() error                      { return nil }
func (p *pipeFrameChannel) State() framechannel.ChannelState {
	select {
	case <-p.done:
		return framechannel.Closed
	default:
		return framechannel.Open
	}
}
func (p *pipeFrameChannel) Close() error {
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

type inMemoryReceiveConn struct {
	descriptor []byte
	channel    *pipeFrameChannel
	done       chan struct{}
	once       sync.Once
}

func (c *inMemoryReceiveConn) Descriptor() []byte                    { return c.descriptor }
func (c *inMemoryReceiveConn) Channel() protocolsession.FrameChannel { return c.channel }
func (c *inMemoryReceiveConn) Done() <-chan struct{}                 { return c.done }
func (c *inMemoryReceiveConn) Err() error                            { return nil }
func (c *inMemoryReceiveConn) Close() error {
	c.once.Do(func() {
		close(c.done)
		_ = c.channel.Close()
	})
	return nil
}

type noopTerminalConnectivity struct{}

func (noopTerminalConnectivity) StopRecovery()                 {}
func (noopTerminalConnectivity) Cleanup(context.Context) error { return nil }

type noopPeerHandler struct{}

func (noopPeerHandler) HandleMessage(context.Context, protocolsession.Operation, protocolsession.Message) error {
	return nil
}
func (noopPeerHandler) Cancel(context.Context, protocolsession.Operation) error { return nil }
func (noopPeerHandler) RetireSignaling(context.Context, protocolsession.Operation) error {
	return nil
}
func (noopPeerHandler) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}
func (noopPeerHandler) Close() {}

func TestReceiveSessionBrowseAndAttachedDownloads(t *testing.T) {
	ctx := t.Context()
	srcRoot := t.TempDir()
	albumDir := filepath.Join(srcRoot, "album")
	if err := os.MkdirAll(albumDir, 0o755); err != nil {
		t.Fatal(err)
	}
	alphaContent := bytes.Repeat([]byte("alpha-data-"), 512)
	betaContent := bytes.Repeat([]byte("beta-data-"), 512)
	if err := os.WriteFile(filepath.Join(albumDir, "alpha.txt"), alphaContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(albumDir, "beta.txt"), betaContent, 0o600); err != nil {
		t.Fatal(err)
	}

	const relayURL = "ws://memory.relay.example:8080"
	senderEngine := newTestEngine(t, Config{})
	prepared, err := liveshare.PrepareSender(ctx, liveshare.SenderConfig{
		Source:           filesystem.ShareSource([]string{albumDir}),
		Relays:           []string{relayURL},
		RevisionCapacity: senderEngine.revisions,
		CatalogBudget:    senderEngine.catalog,
		CacheBudget:      senderEngine.cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := prepared.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := prepared.AuthorizeRegistration(); err != nil {
		t.Fatal(err)
	}
	factory, err := prepared.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{
		TerminalConnectivity: noopTerminalConnectivity{},
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
			return noopPeerHandler{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	var stoppedMu sync.Mutex
	shareStopped := false
	stopSender := func() {
		stoppedMu.Lock()
		if shareStopped {
			stoppedMu.Unlock()
			return
		}
		shareStopped = true
		stoppedMu.Unlock()
		_ = factory.Stop(context.Background(), "share stopped")
	}
	t.Cleanup(stopSender)

	dialCount := 0
	var dialMu sync.Mutex
	receiverEngine := newTestEngine(t, Config{
		Receive: ReceiveDependencies{
			ReceiverDial: func(dialCtx context.Context, _ ReceiveDialRequest) (ReceiveConnection, error) {
				dialMu.Lock()
				dialCount++
				dialMu.Unlock()
				stoppedMu.Lock()
				stopped := shareStopped
				stoppedMu.Unlock()
				if stopped {
					return nil, errors.New("stopped")
				}
				senderCh, receiverCh := newFramePipe()
				go func() {
					if _, admitErr := factory.AdmitChannel(ctx, senderCh); admitErr != nil {
						_ = senderCh.Close()
					}
				}()
				return &inMemoryReceiveConn{
					descriptor: prepared.Registration().Descriptor,
					channel:    receiverCh,
					done:       make(chan struct{}),
				}, nil
			},
		},
	})

	capability := prepared.Capability()
	session, err := receiverEngine.OpenReceiveSession(ctx, ReceiveSessionRequest{
		Capability:   capability,
		Connectivity: ConnectivityRelayOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	var sessionShareInstance catalog.ShareInstance
	for {
		changes := session.Changes()
		snap := session.Snapshot()
		if snap.State == ReceiveSessionConnected {
			if snap.ShareInstance.IsZero() || snap.SyntheticRoot.IsZero() {
				t.Fatalf("connected snapshot missing identities: %+v", snap)
			}
			sessionShareInstance = snap.ShareInstance
			break
		}
		if snap.State == ReceiveSessionFailed || snap.State == ReceiveSessionStopped || snap.State == ReceiveSessionClosed {
			t.Fatalf("session failed before connect: %+v", snap)
		}
		select {
		case <-changes:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for receive session connect: %+v", snap)
		}
	}

	rootPage, err := session.ListDirectoryPage(ctx, catalog.DirectoryID{}, 0, false)
	if err != nil {
		t.Fatalf("list root = %v", err)
	}
	if rootPage.PageCount != 1 || rootPage.HasMore() || len(rootPage.Entries) != 1 || rootPage.Entries[0].Name() != "album" {
		t.Fatalf("root page = %+v", rootPage)
	}
	albumID, ok := rootPage.Entries[0].DirectoryID()
	if !ok {
		t.Fatalf("expected directory entry, got %+v", rootPage.Entries[0])
	}

	albumPage, err := session.ListDirectoryPage(ctx, albumID, 0, false)
	if err != nil {
		t.Fatalf("list album = %v", err)
	}
	if albumPage.PageCount != 1 || albumPage.HasMore() || len(albumPage.Entries) != 2 {
		t.Fatalf("album page = %+v", albumPage)
	}
	if albumPage.Entries[0].Name() != "alpha.txt" || albumPage.Entries[1].Name() != "beta.txt" {
		t.Fatalf("unexpected album entries: %q, %q", albumPage.Entries[0].Name(), albumPage.Entries[1].Name())
	}

	// Second call hits bounded browse cache without error.
	cachedPage, err := session.ListDirectoryPage(ctx, albumID, 0, false)
	if err != nil || len(cachedPage.Entries) != 2 {
		t.Fatalf("cached album page = %+v, %v", cachedPage, err)
	}

	// Download only alpha.txt attached to the live session (zero re-dial!).
	destSingle := t.TempDir()
	singleTask, err := receiverEngine.StartReceive(ctx, ReceiveRequest{
		Capability:   capability,
		Session:      session,
		Only:         []string{"album/alpha.txt"},
		Connectivity: ConnectivityRelayOnly,
		Output:       filesystem.FilesystemOutput{RootPath: destSingle, CreateRoot: true},
		Destination:  destSingle,
	})
	if err != nil {
		t.Fatal(err)
	}
	singleRes, err := singleTask.Wait(ctx)
	if err != nil || singleRes.Outcome != OutcomeSuccess {
		t.Fatalf("single-file download = %+v, %v", singleRes, err)
	}
	gotAlpha, err := os.ReadFile(filepath.Join(destSingle, "alpha.txt"))
	if err != nil || !bytes.Equal(gotAlpha, alphaContent) {
		t.Fatalf("downloaded alpha mismatch: err=%v len=%d", err, len(gotAlpha))
	}
	snapSingle := singleTask.Snapshot()
	if snapSingle.Phase != ReceiveFinished || snapSingle.Result == nil || snapSingle.Progress.PublishedFiles != 1 {
		t.Fatalf("terminal single snapshot = %+v", snapSingle)
	}
	if snapSingle.ShareInstance != sessionShareInstance || singleRes.Value.ShareInstance != sessionShareInstance {
		t.Fatalf("attached receive missing share instance: snap=%x result=%x want=%x",
			snapSingle.ShareInstance, singleRes.Value.ShareInstance, sessionShareInstance)
	}
	if snapSingle.Connectivity != (downloadmetrics.Snapshot{}) || singleRes.Value.Connectivity != (downloadmetrics.Snapshot{}) {
		t.Fatalf("attached single download should leave Connectivity zero: snap=%+v result=%+v",
			snapSingle.Connectivity, singleRes.Value.Connectivity)
	}

	// Download whole share with exclusion of beta.txt using SelectionByNodeID (zero opaque search!).
	betaID, _ := albumPage.Entries[1].FileID()
	excludeRules, err := transfer.NewSelectionRules(true, []transfer.SelectionOverride{
		{FileID: betaID, Selected: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	destExcluded := t.TempDir()
	excludedTask, err := receiverEngine.StartReceive(ctx, ReceiveRequest{
		Capability:   capability,
		Session:      session,
		Selection:    &excludeRules,
		Connectivity: ConnectivityRelayOnly,
		Output:       filesystem.FilesystemOutput{RootPath: destExcluded, CreateRoot: true},
		Destination:  destExcluded,
	})
	if err != nil {
		t.Fatal(err)
	}
	excludedRes, err := excludedTask.Wait(ctx)
	if err != nil || excludedRes.Outcome != OutcomeSuccess {
		t.Fatalf("excluded download = %+v, %v", excludedRes, err)
	}
	if _, err := os.Stat(filepath.Join(excludedRes.Value.Destination, "alpha.txt")); err != nil {
		t.Fatalf("expected alpha.txt in excluded download destination %q: %v", excludedRes.Value.Destination, err)
	}
	if excludedRes.Value.Connectivity != (downloadmetrics.Snapshot{}) {
		t.Fatalf("attached second download should leave Connectivity zero: %+v", excludedRes.Value.Connectivity)
	}
	if _, err := os.Stat(filepath.Join(excludedRes.Value.Destination, "beta.txt")); !os.IsNotExist(err) {
		t.Fatalf("beta.txt should have been excluded from %q, stat err = %v", excludedRes.Value.Destination, err)
	}

	// Verify zero redundant relay dials occurred across browse + 2 downloads!
	dialMu.Lock()
	totalDials := dialCount
	dialMu.Unlock()
	if totalDials != 1 {
		t.Fatalf("expected 1 shared relay dial across browse + 2 downloads, got %d", totalDials)
	}

	// Standalone StartReceive (without Session) must also project ShareInstance into snapshot & result.
	destStandalone := t.TempDir()
	standaloneTask, err := receiverEngine.StartReceive(ctx, ReceiveRequest{
		Capability:   capability,
		Only:         []string{"album/alpha.txt"},
		Connectivity: ConnectivityRelayOnly,
		Output:       filesystem.FilesystemOutput{RootPath: destStandalone, CreateRoot: true},
		Destination:  destStandalone,
	})
	if err != nil {
		t.Fatal(err)
	}
	standaloneRes, err := standaloneTask.Wait(ctx)
	if err != nil || standaloneRes.Outcome != OutcomeSuccess {
		t.Fatalf("standalone download = %+v, %v", standaloneRes, err)
	}
	snapStandalone := standaloneTask.Snapshot()
	if snapStandalone.ShareInstance != sessionShareInstance || standaloneRes.Value.ShareInstance != sessionShareInstance {
		t.Fatalf("standalone receive missing share instance: snap=%x result=%x want=%x",
			snapStandalone.ShareInstance, standaloneRes.Value.ShareInstance, sessionShareInstance)
	}

	// Verify share stop cleanly transitions session to ReceiveSessionStopped.
	stopSender()
	select {
	case <-session.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("session did not stop after sender stopped: %+v", session.Snapshot())
	}
	if finalSnap := session.Snapshot(); finalSnap.State != ReceiveSessionStopped || finalSnap.Stop.Source == ReceiveShareStopUnconfirmed {
		t.Fatalf("expected ReceiveSessionStopped, got %+v", finalSnap)
	}
}

func TestOpenReceiveSessionRejectsInvalidLink(t *testing.T) {
	application := newTestEngine(t, Config{})
	if _, err := application.OpenReceiveSession(t.Context(), ReceiveSessionRequest{
		Capability:   link.Link{},
		Connectivity: ConnectivityAuto,
	}); err == nil {
		t.Fatal("expected error for invalid capability")
	}
}

func TestReceiveSessionMultiPageBrowseReusesCursorInO1(t *testing.T) {
	ctx := t.Context()
	srcRoot := t.TempDir()
	wideDir := filepath.Join(srcRoot, "wide")
	if err := os.MkdirAll(wideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const totalFiles = catalog.MaxCatalogPageEntries*2 + 8
	for i := range totalFiles {
		name := filepath.Join(wideDir, fmt.Sprintf("f-%04d.txt", i))
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	const relayURL = "ws://memory.relay.example:8080"
	senderEngine := newTestEngine(t, Config{})
	prepared, err := liveshare.PrepareSender(ctx, liveshare.SenderConfig{
		Source:           filesystem.ShareSource([]string{wideDir}),
		Relays:           []string{relayURL},
		RevisionCapacity: senderEngine.revisions,
		CatalogBudget:    senderEngine.catalog,
		CacheBudget:      senderEngine.cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prepared.Close() })
	if err := prepared.AuthorizeRegistration(); err != nil {
		t.Fatal(err)
	}
	factory, err := prepared.NewRuntimeFactory(liveshare.RuntimeFactoryConfig{
		TerminalConnectivity: noopTerminalConnectivity{},
		PeerHandlers: sendersession.PeerHandlerFactoryFunc(func(sendersession.PeerSession) (sendersession.PeerHandler, error) {
			return noopPeerHandler{}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = factory.Stop(context.Background(), "done") })

	var receiverPipe *pipeFrameChannel
	var pipeMu sync.Mutex
	receiverEngine := newTestEngine(t, Config{
		Receive: ReceiveDependencies{
			ReceiverDial: func(_ context.Context, _ ReceiveDialRequest) (ReceiveConnection, error) {
				senderCh, receiverCh := newFramePipe()
				pipeMu.Lock()
				receiverPipe = receiverCh
				pipeMu.Unlock()
				go func() {
					if _, admitErr := factory.AdmitChannel(ctx, senderCh); admitErr != nil {
						_ = senderCh.Close()
					}
				}()
				return &inMemoryReceiveConn{
					descriptor: prepared.Registration().Descriptor,
					channel:    receiverCh,
					done:       make(chan struct{}),
				}, nil
			},
		},
	})

	session, err := receiverEngine.OpenReceiveSession(ctx, ReceiveSessionRequest{
		Capability:   prepared.Capability(),
		Connectivity: ConnectivityRelayOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	for {
		changes := session.Changes()
		snap := session.Snapshot()
		if snap.State == ReceiveSessionConnected {
			break
		}
		if snap.State == ReceiveSessionFailed || snap.State == ReceiveSessionStopped || snap.State == ReceiveSessionClosed {
			t.Fatalf("session failed before connect: %+v", snap)
		}
		select {
		case <-changes:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for connect: %+v", snap)
		}
	}

	rootPage, err := session.ListDirectoryPage(ctx, catalog.DirectoryID{}, 0, false)
	if err != nil || len(rootPage.Entries) != 1 {
		t.Fatalf("list root = (%+v, %v)", rootPage, err)
	}
	wideID, ok := rootPage.Entries[0].DirectoryID()
	if !ok {
		t.Fatalf("expected wide directory entry, got %+v", rootPage.Entries[0])
	}

	pipeMu.Lock()
	ch := receiverPipe
	pipeMu.Unlock()

	for wantPage := range uint32(3) {
		before := ch.sentCount.Load()
		page, err := session.ListDirectoryPage(ctx, wideID, wantPage, false)
		if err != nil {
			t.Fatalf("list wide page %d: %v", wantPage, err)
		}
		if page.PageIndex != wantPage || page.PageCount != 3 || page.HasMore() != (wantPage < 2) {
			t.Fatalf("page %d metadata mismatch: %+v", wantPage, page)
		}
		if delta := ch.sentCount.Load() - before; delta != 1 {
			t.Fatalf("page %d sent %d frames, want exactly 1 (O(1) cursor reuse)", wantPage, delta)
		}
	}

	// Backward pagination must hit browseCache with zero wire frames.
	beforeBack := ch.sentCount.Load()
	page1, err := session.ListDirectoryPage(ctx, wideID, 1, false)
	if err != nil || page1.PageIndex != 1 || len(page1.Entries) != catalog.MaxCatalogPageEntries {
		t.Fatalf("cached page 1 = (%+v, %v)", page1, err)
	}
	if delta := ch.sentCount.Load() - beforeBack; delta != 0 {
		t.Fatalf("cached backward page sent %d frames, want 0", delta)
	}

	// Single-page directory forceRefresh must bypass prefetchedDirs on every call.
	for attempt := range 2 {
		beforeRootRefresh := ch.sentCount.Load()
		refreshedRoot, err := session.ListDirectoryPage(ctx, catalog.DirectoryID{}, 0, true)
		if err != nil || len(refreshedRoot.Entries) != 1 {
			t.Fatalf("forceRefresh root attempt %d = (%+v, %v)", attempt, refreshedRoot, err)
		}
		if delta := ch.sentCount.Load() - beforeRootRefresh; delta != 1 {
			t.Fatalf("forceRefresh root attempt %d sent %d frames, want 1", attempt, delta)
		}
	}

	// Intermediate-page forceRefresh on a completed <= 1 MiB multi-page directory must
	// fetch live from page 0..1 and park a live cursor for page 2 (not a prefetched cursor).
	beforeMidRefresh := ch.sentCount.Load()
	refreshedPage1, err := session.ListDirectoryPage(ctx, wideID, 1, true)
	if err != nil || refreshedPage1.PageIndex != 1 || refreshedPage1.PageCount != 3 {
		t.Fatalf("forceRefresh wide page 1 = (%+v, %v)", refreshedPage1, err)
	}
	if delta := ch.sentCount.Load() - beforeMidRefresh; delta != 2 {
		t.Fatalf("forceRefresh wide page 1 sent %d frames, want 2", delta)
	}
	beforeNextAfterRefresh := ch.sentCount.Load()
	page2AfterRefresh, err := session.ListDirectoryPage(ctx, wideID, 2, false)
	if err != nil || page2AfterRefresh.PageIndex != 2 || page2AfterRefresh.HasMore() {
		t.Fatalf("page 2 after forceRefresh = (%+v, %v)", page2AfterRefresh, err)
	}
	if delta := ch.sentCount.Load() - beforeNextAfterRefresh; delta != 1 {
		t.Fatalf("page 2 after forceRefresh sent %d frames, want 1 (live cursor)", delta)
	}
}

func TestPipeFrameChannelConcurrentSendClose(t *testing.T) {
	ctx := t.Context()
	for range 32 {
		a, b := newFramePipe()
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
		a, b := newFramePipe()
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

func TestReceiveSessionConcurrentBrowseReceivesShareStoppedNotCanceled(t *testing.T) {
	ctx := t.Context()
	capLink, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{1}, link.ReadSecretBytes),
		ed25519.PublicKey(bytes.Repeat([]byte{2}, ed25519.PublicKeySize)),
		[]string{"ws://memory.relay.example:8080"},
	)
	if err != nil {
		t.Fatalf("new capability: %v", err)
	}

	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	var startOnce sync.Once
	receiverEngine := newTestEngine(t, Config{
		Receive: ReceiveDependencies{
			ReceiverDial: func(dialCtx context.Context, _ ReceiveDialRequest) (ReceiveConnection, error) {
				startOnce.Do(func() { close(dialStarted) })
				select {
				case <-releaseDial:
				case <-dialCtx.Done():
					return nil, dialCtx.Err()
				}
				return nil, &relayv2.RelayError{Code: v2.ErrorStopped}
			},
		},
	})

	session, err := receiverEngine.OpenReceiveSession(ctx, ReceiveSessionRequest{
		Capability:   capLink,
		Connectivity: ConnectivityRelayOnly,
	})
	if err != nil {
		t.Fatalf("OpenReceiveSession: %v", err)
	}
	<-dialStarted

	const callers = 4
	errCh := make(chan error, callers)
	for range callers {
		go func() {
			_, callErr := session.ListDirectoryPage(ctx, catalog.DirectoryID{}, 0, false)
			errCh <- callErr
		}()
	}

	close(releaseDial)
	for i := range callers {
		callErr := <-errCh
		described, ok := DescribeFailure(callErr)
		if !ok || described.Code != FailureShareStopped {
			t.Fatalf("caller %d ListDirectoryPage err = %v (described=%+v), want FailureShareStopped", i, callErr, described)
		}
		if BrowseErrorRetryable(callErr) {
			t.Fatalf("caller %d ShareStopped browse error must not be retryable: %v", i, callErr)
		}
	}

	<-session.Done()
	if snap := session.Snapshot(); snap.State != ReceiveSessionStopped || snap.Stop.Source != ReceiveShareStopRelays || snap.Stop.Scope.IsZero() || !snap.Stop.Instance.IsZero() {
		t.Fatalf("final session snapshot = %+v, want ReceiveSessionStopped", snap)
	}
}

func TestReceiveSessionTerminalSnapshotSurfacesCleanupOnlyFailure(t *testing.T) {
	capLink, err := link.NewSenderAuthenticated(
		bytes.Repeat([]byte{3}, link.ReadSecretBytes),
		ed25519.PublicKey(bytes.Repeat([]byte{4}, ed25519.PublicKeySize)),
		[]string{"ws://memory.relay.example:8080"},
	)
	if err != nil {
		t.Fatal(err)
	}
	internalSession, err := receive.NewSession(receive.SessionRequest{
		Capability:   capLink,
		Connectivity: ConnectivityRelayOnly,
	}, receive.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	cleanupErr := context.DeadlineExceeded
	application, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := application.Close(context.Background()); !errors.Is(closeErr, cleanupErr) {
			t.Errorf("engine close lost cleanup error: %v", closeErr)
		}
	})
	current, err := startWorkflow(application, t.Context(), "receive_session", diagnostics.Sink{},
		func(_ context.Context, _ task.Control) task.Completion[receive.SessionResult] {
			return task.Completion[receive.SessionResult]{
				Outcome:      task.OutcomeFailed,
				FailureClass: task.FailureLocal,
				CleanupError: cleanupErr,
				CleanupClass: task.FailureLocal,
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	session := &ReceiveSession{Task: current, internal: internalSession}
	<-session.Done()
	snap := session.Snapshot()
	if snap.Result == nil || snap.Result.Err != nil || !errors.Is(snap.Result.CleanupError, cleanupErr) {
		t.Fatalf("result = %+v, want cleanup-only failure", snap.Result)
	}
	if !errors.Is(snap.Error, cleanupErr) || snap.Failure == nil || snap.Failure.Code != FailureDeadline {
		t.Fatalf("terminal snapshot dropped cleanup-only error: err=%v failure=%+v", snap.Error, snap.Failure)
	}
}
