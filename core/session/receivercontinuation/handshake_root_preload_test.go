package receivercontinuation

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/protocolsession"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	"github.com/windshare/windshare/core/transfer"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
)

type recordingPipeChannel struct {
	*pipeChannel
	mu         sync.Mutex
	firstFrame []byte
	sentCount  atomic.Int32
}

func (c *recordingPipeChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	c.mu.Lock()
	if c.firstFrame == nil {
		c.firstFrame = bytes.Clone(frame)
	}
	c.mu.Unlock()
	c.sentCount.Add(1)
	return c.pipeChannel.Send(ctx, frame)
}

func (c *recordingPipeChannel) SendTerminal(ctx context.Context, frame framechannel.Frame) error {
	return c.Send(ctx, frame)
}

func (c *recordingPipeChannel) firstSentFrame() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.firstFrame)
}

func (f *fixture) connectObserved(policy receiversession.RootPreloadPolicy) (*receiversession.Runtime, *recordingPipeChannel) {
	f.t.Helper()
	senderCh, rawReceiverCh := newPipe()
	receiverCh := &recordingPipeChannel{pipeChannel: rawReceiverCh}
	prepared, err := liveshare.PrepareReceiver(liveshare.ReceiverConfig{
		Capacity:          testReceiveCapacity(f.t),
		Capability:        f.sender.Capability(),
		DescriptorObject:  f.sender.Registration().Descriptor,
		RootPreloadPolicy: policy,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(prepared.Close)
	accepted := make(chan error, 1)
	go func() {
		senderRuntime, acceptErr := f.factory.Accept(context.Background(), senderCh)
		rawReceiverCh.sender = senderRuntime
		accepted <- acceptErr
	}()
	runtime, err := prepared.Connect(context.Background(), receiverCh, transferlanes.RouteRelay)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := <-accepted; err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(runtime.Close)
	return runtime, receiverCh
}

func readAllCursorPages(t *testing.T, cursor catalog.DirectoryPageCursor) []catalog.CatalogPage {
	t.Helper()
	defer func() { _ = cursor.Close() }()
	var pages []catalog.CatalogPage
	for {
		page, ok, err := cursor.Next(context.Background())
		if err != nil {
			t.Fatalf("cursor.Next: %v", err)
		}
		if !ok {
			return pages
		}
		pages = append(pages, page)
	}
}

func TestContinuationShapeAndTransferUsePreloadedRootWithZeroRPCs(t *testing.T) {
	f := newFixture(t)
	initialRT, initialCh := f.connectObserved(receiversession.RootPreloadRequest)

	initialHello := initialCh.firstSentFrame()
	if len(initialHello) != protocolsession.ClientHelloSize ||
		initialHello[5] != byte(protocolsession.ClientHelloFlagRequestRootPreload) {
		t.Fatalf("initial ClientHello len=%d flags=%#x, want len=%d flags=%#x",
			len(initialHello), initialHello[5], protocolsession.ClientHelloSize, protocolsession.ClientHelloFlagRequestRootPreload)
	}
	if _, ok := initialRT.PreloadedRootPage(); !ok {
		t.Fatal("initial runtime missing handshake-preloaded synthetic root")
	}

	var replacedCh *recordingPipeChannel
	var replacedRT *receiversession.Runtime
	continuation, err := New(context.Background(), initialRT, func(context.Context, *receiversession.Runtime) (*receiversession.Runtime, error) {
		replacedRT, replacedCh = f.connectObserved(receiversession.RootPreloadOmit)
		return replacedRT, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer continuation.Close()

	// Reset post-handshake wire frame counter so any LIST_CHILDREN RPC is observed.
	initialCh.sentCount.Store(0)

	syntheticRoot := initialRT.Descriptor().SyntheticRoot()
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(initialRT.Descriptor().ShareInstance(), syntheticRoot, rules)
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: ResolveOrdinaryOutputShape (CLI/Desktop download preflight) uses 0 RPCs.
	shape, err := continuation.ResolveOrdinaryOutputShape(context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1)
	if err != nil || shape.Kind() != ordinaryoutput.ShapeSingleFile {
		t.Fatalf("ResolveOrdinaryOutputShape = (%v, %v), want ShapeSingleFile", shape.Kind(), err)
	}
	if got := initialCh.sentCount.Load(); got != 0 {
		t.Fatalf("ResolveOrdinaryOutputShape sent %d frames after handshake, want 0", got)
	}

	// Step 2: Repeated TransferJob discovery (OpenDirectoryPages) serves
	// immutable preloaded syntheticRoot with 0 RPCs without consuming it.
	var discoveryPages []catalog.CatalogPage
	for attempt := range 2 {
		discoveryCursor, err := continuation.OpenDirectoryPages(context.Background(), syntheticRoot, catalog.PageReadOnDemand)
		if err != nil {
			t.Fatalf("OpenDirectoryPages attempt %d: %v", attempt, err)
		}
		discoveryPages = readAllCursorPages(t, discoveryCursor)
		if len(discoveryPages) != 1 || len(discoveryPages[0].Entries()) != 1 || discoveryPages[0].Entries()[0].Name() != "source.bin" {
			t.Fatalf("discovery pages attempt %d = %+v, want single page [source.bin]", attempt, discoveryPages)
		}
		if got := initialCh.sentCount.Load(); got != 0 {
			t.Fatalf("OpenDirectoryPages attempt %d after shape probe sent %d frames, want 0", attempt, got)
		}
	}

	// Step 3: OpenDirectoryPagesLive (browse forceRefresh) still queries the live sender.
	liveCursor, err := continuation.OpenDirectoryPagesLive(context.Background(), syntheticRoot)
	if err != nil {
		t.Fatalf("OpenDirectoryPagesLive: %v", err)
	}
	livePages := readAllCursorPages(t, liveCursor)
	if len(livePages) != 1 || livePages[0].Commitment() != discoveryPages[0].Commitment() {
		t.Fatalf("live pages mismatch: %+v", livePages)
	}
	afterLiveSent := initialCh.sentCount.Load()
	if afterLiveSent == 0 {
		t.Fatal("OpenDirectoryPagesLive did not send a live LIST_CHILDREN request")
	}
	// Recording syntheticRoot (as browse forceRefresh does) stays a no-op while
	// preloadedRoot is present, and subsequent discovery still sends 0 RPCs.
	initialRT.RecordPrefetchedDirectory(syntheticRoot, livePages)
	postRefreshCursor, err := continuation.OpenDirectoryPages(context.Background(), syntheticRoot, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatalf("post-refresh OpenDirectoryPages: %v", err)
	}
	postRefreshPages := readAllCursorPages(t, postRefreshCursor)
	if len(postRefreshPages) != 1 || postRefreshPages[0].Commitment() != discoveryPages[0].Commitment() {
		t.Fatalf("post-refresh pages mismatch: %+v", postRefreshPages)
	}
	if got := initialCh.sentCount.Load(); got != afterLiveSent {
		t.Fatalf("post-refresh OpenDirectoryPages sent %d extra frames, want 0", got-afterLiveSent)
	}

	// Step 4: After transport loss and replacement with RootPreloadOmit,
	// discovery falls back cleanly to live RPC on the replacement runtime.
	_ = initialCh.Close()
	<-initialRT.Done()
	recoveredCursor, err := continuation.OpenDirectoryPages(context.Background(), syntheticRoot, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatalf("post-replacement OpenDirectoryPages: %v", err)
	}
	recoveredPages := readAllCursorPages(t, recoveredCursor)
	if len(recoveredPages) != 1 || recoveredPages[0].Commitment() != discoveryPages[0].Commitment() {
		t.Fatalf("recovered pages mismatch: %+v", recoveredPages)
	}
	if replacedRT == nil || replacedCh == nil {
		t.Fatal("replacement did not execute")
	}
	if _, ok := replacedRT.PreloadedRootPage(); ok {
		t.Fatal("replacement runtime unexpectedly received a root preload")
	}
	replacedHello := replacedCh.firstSentFrame()
	if len(replacedHello) != protocolsession.ClientHelloSize || replacedHello[5] != 0 {
		t.Fatalf("replacement ClientHello len=%d flags=%#x, want len=%d flags=0",
			len(replacedHello), replacedHello[5], protocolsession.ClientHelloSize)
	}
	// Handshake ClientHello (1) + live LIST_CHILDREN RPC (>1).
	if got := replacedCh.sentCount.Load(); got <= 1 {
		t.Fatalf("replacement channel sent %d frames, want >1 (handshake + live fallback)", got)
	}
}
