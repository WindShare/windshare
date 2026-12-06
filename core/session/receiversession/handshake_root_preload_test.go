package receiversession

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/catalogflow"
	"github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
)

func TestHandshakeRootPreloadEliminatesSyntheticRootRPCs(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)

	entry, err := catalog.NewDirectoryEntry(fixture.directoryID, "folder", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	rootPage, rootPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](6),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}

	var rootCatalogRequests atomic.Int32
	rootPreload, err := protocolsession.NewPreloadedRootCatalog(rootPayload.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	senderConfig := fixture.senderConfig
	senderConfig.RootCatalogPreload = rootPreload
	senderConfig.Catalog = sendersession.CatalogFactoryFunc(func() (*catalogflow.AddressedSenderService, error) {
		return catalogflow.NewAddressedSenderService(fixture.share, countingRootPageSource{
			root:    fixture.syntheticRoot,
			payload: rootPayload,
			counter: &rootCatalogRequests,
		})
	})
	senderFactory, err := sendersession.NewFactory(senderConfig)
	if err != nil {
		t.Fatal(err)
	}
	receiverConfig := fixture.receiverConfig
	receiverConfig.RequestRootPreload = true
	receiverFactory, err := NewFactory(receiverConfig)
	if err != nil {
		t.Fatal(err)
	}

	sender, receiver := connectVerticalPair(t, senderFactory, receiverFactory)
	defer sender.Close()
	defer receiver.Close()

	preloaded, ok := receiver.PreloadedRootPage()
	if !ok || preloaded.Commitment() != rootPage.Commitment() {
		t.Fatalf("PreloadedRootPage = (%v, %v), want commitment %x", ok, preloaded.Commitment(), rootPage.Commitment())
	}

	// LoadDirectory and AcquireDirectory hit seeded cache with 0 wire RPCs.
	snap, err := receiver.Catalog().LoadDirectory(context.Background(), fixture.syntheticRoot)
	if err != nil || snap.EntryCount() != 1 {
		t.Fatalf("LoadDirectory(syntheticRoot) = (%d, %v)", snap.EntryCount(), err)
	}
	acquired, release, err := receiver.Catalog().AcquireDirectory(context.Background(), fixture.syntheticRoot)
	release()
	if err != nil || acquired.EntryCount() != 1 {
		t.Fatalf("AcquireDirectory(syntheticRoot) = (%d, %v)", acquired.EntryCount(), err)
	}

	// ResolveOrdinaryOutputShape resolves syntheticRoot with 0 wire RPCs (only child dir may be probed).
	rules, err := transfer.NewSelectionRules(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := transfer.NewSelectionSpec(fixture.share, fixture.syntheticRoot, rules)
	if err != nil {
		t.Fatal(err)
	}
	shape, err := receiver.ResolveOrdinaryOutputShape(context.Background(), selection, ordinaryoutput.DefaultShapeProbeBudgetV1)
	if err != nil || shape.Kind() != ordinaryoutput.ShapeCompleteDirectory {
		t.Fatalf("ResolveOrdinaryOutputShape = (%v, %v)", shape.Kind(), err)
	}
	// Preloaded synthetic root must never be duplicated into one-shot prefetch,
	// neither by shape resolution nor by explicit recording (e.g. browse forceRefresh).
	receiver.RecordPrefetchedDirectory(fixture.syntheticRoot, []catalog.CatalogPage{preloaded})
	receiver.prefetchMu.Lock()
	prefetchedCount, prefetchedBytes := len(receiver.prefetchedDirs), receiver.prefetchedBytes
	receiver.prefetchMu.Unlock()
	if prefetchedCount != 0 || prefetchedBytes != 0 {
		t.Fatalf("preloaded syntheticRoot polluted prefetchedDirs: count=%d bytes=%d", prefetchedCount, prefetchedBytes)
	}

	// Non-root directories still record into one-shot prefetch normally.
	childFileEntry, err := catalog.NewFileEntry(fixture.fileID, "child.bin", 1, catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	childPage, _, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.directoryID,
		Generation:    id16[catalog.DirectoryGeneration](16),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{childFileEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	receiver.RecordPrefetchedDirectory(fixture.directoryID, []catalog.CatalogPage{childPage})
	if taken, ok := receiver.takePrefetchedDirectory(fixture.directoryID); !ok || len(taken) != 1 || taken[0].Commitment() != childPage.Commitment() {
		t.Fatalf("non-root RecordPrefetchedDirectory/takePrefetchedDirectory = (%d, %v)", len(taken), ok)
	}

	// TransferDependencies.OpenDirectoryPages and OpenDirectoryPagesForShape both
	// serve preloaded syntheticRoot with 0 RPCs.
	deps, err := receiver.TransferDependencies()
	if err != nil {
		t.Fatal(err)
	}
	shapeCursor, err := deps.OpenDirectoryPagesForShape(context.Background(), fixture.syntheticRoot)
	if err != nil {
		t.Fatal(err)
	}
	shapePage, hasShapePage, err := shapeCursor.Next(context.Background())
	if err != nil || !hasShapePage || shapePage.Commitment() != rootPage.Commitment() {
		t.Fatalf("OpenDirectoryPagesForShape(syntheticRoot) = (%v, %v)", hasShapePage, err)
	}
	_ = shapeCursor.Close()
	cursor, err := deps.OpenDirectoryPages(context.Background(), fixture.syntheticRoot, catalog.PageReadOnDemand)
	if err != nil {
		t.Fatal(err)
	}
	page, hasPage, err := cursor.Next(context.Background())
	if err != nil || !hasPage || page.Commitment() != rootPage.Commitment() {
		t.Fatalf("OpenDirectoryPages(syntheticRoot) = (%v, %v)", hasPage, err)
	}
	_, more, err := cursor.Next(context.Background())
	if err != nil || more {
		t.Fatalf("unexpected second page: (%v, %v)", more, err)
	}
	_ = cursor.Close()

	if got := rootCatalogRequests.Load(); got != 0 {
		t.Fatalf("syntheticRoot LIST_CHILDREN RPC count = %d, want 0", got)
	}

	// OpenDirectoryPagesLive still hits the live sender (e.g. forceRefresh).
	liveCursor, err := deps.OpenDirectoryPagesLive(context.Background(), fixture.syntheticRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasLive, err := liveCursor.Next(context.Background()); err != nil || !hasLive {
		t.Fatalf("OpenDirectoryPagesLive(syntheticRoot) = (%v, %v)", hasLive, err)
	}
	_ = liveCursor.Close()
	if got := rootCatalogRequests.Load(); got != 1 {
		t.Fatalf("after OpenDirectoryPagesLive, syntheticRoot RPC count = %d, want 1", got)
	}

	// BeginClose immediately releases the retained preloaded root reference.
	receiver.BeginClose()
	if _, ok := receiver.PreloadedRootPage(); ok {
		t.Fatal("PreloadedRootPage still returned true after BeginClose")
	}
}

func TestHandshakeRootPreloadOptOutAndUnsolicitedRejection(t *testing.T) {
	fixture := newVerticalFixture(t)
	close(fixture.scanGate)

	entry, err := catalog.NewDirectoryEntry(fixture.directoryID, "folder", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	_, rootPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](12),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	rootPreload, err := protocolsession.NewPreloadedRootCatalog(rootPayload.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("opt_out_omits_preload_and_keeps_177_byte_server_hello", func(t *testing.T) {
		var rootCatalogRequests atomic.Int32
		senderConfig := fixture.senderConfig
		senderConfig.RootCatalogPreload = rootPreload
		senderConfig.Catalog = sendersession.CatalogFactoryFunc(func() (*catalogflow.AddressedSenderService, error) {
			return catalogflow.NewAddressedSenderService(fixture.share, countingRootPageSource{
				root:    fixture.syntheticRoot,
				payload: rootPayload,
				counter: &rootCatalogRequests,
			})
		})
		senderFactory, err := sendersession.NewFactory(senderConfig)
		if err != nil {
			t.Fatal(err)
		}
		receiverConfig := fixture.receiverConfig
		receiverConfig.RequestRootPreload = false
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}

		rawServer, rawClient := newMemoryChannelPair()
		serverCh := &firstFrameRecordingChannel{Channel: rawServer}
		clientCh := &firstFrameRecordingChannel{Channel: rawClient}
		defer serverCh.Close()
		defer clientCh.Close()

		accepted := make(chan struct {
			rt  *sendersession.Runtime
			err error
		}, 1)
		go func() {
			rt, acceptErr := senderFactory.Accept(t.Context(), serverCh)
			accepted <- struct {
				rt  *sendersession.Runtime
				err error
			}{rt, acceptErr}
		}()

		receiver, err := receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
		if err != nil {
			t.Fatal(err)
		}
		defer receiver.Close()
		serverRes := <-accepted
		if serverRes.err != nil {
			t.Fatal(serverRes.err)
		}
		defer serverRes.rt.Close()

		clientHello := clientCh.firstFrame()
		serverHello := serverCh.firstFrame()
		if len(clientHello) != protocolsession.ClientHelloSize || clientHello[5] != 0 {
			t.Fatalf("ClientHello len=%d flags=%#x, want len=%d flags=0",
				len(clientHello), clientHello[5], protocolsession.ClientHelloSize)
		}
		if len(serverHello) != protocolsession.ServerHelloHeaderSize {
			t.Fatalf("ServerHello len=%d, want header-only %d when receiver opted out",
				len(serverHello), protocolsession.ServerHelloHeaderSize)
		}
		if _, ok := receiver.PreloadedRootPage(); ok {
			t.Fatal("opted-out receiver unexpectedly populated PreloadedRootPage")
		}
		snap, err := receiver.Catalog().LoadDirectory(t.Context(), fixture.syntheticRoot)
		if err != nil || snap.EntryCount() != 1 {
			t.Fatalf("live fallback LoadDirectory = (%d, %v)", snap.EntryCount(), err)
		}
		if got := rootCatalogRequests.Load(); got != 1 {
			t.Fatalf("opted-out syntheticRoot RPC count = %d, want 1", got)
		}
	})

	t.Run("unsolicited_preload_fails_closed", func(t *testing.T) {
		serverCh, clientCh := newMemoryChannelPair()
		defer serverCh.Close()
		defer clientCh.Close()

		served := make(chan error, 1)
		go func() {
			serve := func() error {
				encoded := <-serverCh.Recv()
				sender := fixture.senderConfig
				replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
				clientHello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
				if err != nil {
					return err
				}
				senderPriv, err := ecdh.X25519().NewPrivateKey(make([]byte, protocolsession.X25519KeyBytes))
				if err != nil {
					return err
				}
				serverHello, keys, err := protocolsession.SealServerHello(
					clientHello,
					make([]byte, protocolsession.HandshakeNonceBytes),
					senderPriv,
					1,
					sender.SenderPrivateKey,
					sender.SessionAuthKey,
					protocolsession.PreloadedRootCatalog{},
				)
				if err != nil {
					return err
				}
				keys.Destroy()
				// Append unsolicited preload bytes beyond the 177-byte header even though ClientHello had flags=0.
				unsolicited := append(serverHello.Encoded(), make([]byte, 32)...)
				return serverCh.Send(t.Context(), framechannel.Frame(unsolicited))
			}
			served <- serve()
		}()

		receiverConfig := fixture.receiverConfig
		receiverConfig.RequestRootPreload = false
		receiverFactory, err := NewFactory(receiverConfig)
		if err != nil {
			t.Fatal(err)
		}
		_, err = receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
		if serveErr := <-served; serveErr != nil {
			t.Fatal(serveErr)
		}
		var boundary *transferfault.BoundaryError
		if !errors.Is(err, protocolsession.ErrServerHelloMalformed) || !errors.As(err, &boundary) {
			t.Fatalf("Connect error = %v, want ErrServerHelloMalformed wrapped in BoundaryError", err)
		}
		if code, ok := boundary.Fault().SessionCode(); !ok || code != transferfault.SessionProtocol {
			t.Fatalf("fault = %v, want SessionProtocol", boundary.Fault())
		}
	})
}

type firstFrameRecordingChannel struct {
	framechannel.Channel
	mu    sync.Mutex
	first []byte
}

func (c *firstFrameRecordingChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	c.mu.Lock()
	if c.first == nil {
		c.first = bytes.Clone(frame)
	}
	c.mu.Unlock()
	return c.Channel.Send(ctx, frame)
}

func (c *firstFrameRecordingChannel) firstFrame() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.first)
}

func TestReceiverHandshakeRejectsAdversarialRootPreload(t *testing.T) {
	fixture := newVerticalFixture(t)
	folderEntry, err := catalog.NewDirectoryEntry(fixture.directoryID, "folder", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	_, validPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](6),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{folderEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, wrongDirPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.directoryID,
		Generation:    id16[catalog.DirectoryGeneration](7),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{folderEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, multiPagePayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](8),
		PageIndex:     0,
		PageCount:     2,
		Entries:       []catalog.Entry{folderEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	selfRefEntry, err := catalog.NewDirectoryEntry(fixture.syntheticRoot, "loop", catalog.ModifiedTime{})
	if err != nil {
		t.Fatal(err)
	}
	_, selfRefPayload, err := catalog.NewCatalogPage(catalog.CatalogPageSpec{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		Generation:    id16[catalog.DirectoryGeneration](9),
		PageIndex:     0,
		PageCount:     1,
		Entries:       []catalog.Entry{selfRefEntry},
	})
	if err != nil {
		t.Fatal(err)
	}
	failureRecord, err := catalogflow.NewDirectoryFailure(catalogflow.DirectoryFailure{
		ShareInstance: fixture.share,
		DirectoryID:   fixture.syntheticRoot,
		AttemptID:     id16[catalog.ScanAttemptID](10),
		Code:          catalogflow.DirectoryCodePermission,
	})
	if err != nil {
		t.Fatal(err)
	}
	failurePayload, err := catalogflow.EncodeDirectoryFailure(failureRecord)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		preload    []byte
		tamperWire bool
		wantCause  error
	}{
		{"tampered_ciphertext", validPayload.Bytes(), true, protocolsession.ErrServerHelloPreloadAuth},
		{"malformed_cbor", []byte{0xff, 0x00, 0x01}, false, catalogflow.ErrWireObject},
		{"directory_failure_object", failurePayload, false, catalogflow.ErrUnverifiedObject},
		{"wrong_directory", wrongDirPayload.Bytes(), false, catalogflow.ErrObjectIdentity},
		{"multi_page_root", multiPagePayload.Bytes(), false, catalogflow.ErrObjectIdentity},
		{"self_referencing_root", selfRefPayload.Bytes(), false, catalogflow.ErrObjectIdentity},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverCh, clientCh := newMemoryChannelPair()
			defer serverCh.Close()
			defer clientCh.Close()

			served := make(chan error, 1)
			go func() {
				serve := func() error {
					encoded := <-serverCh.Recv()
					sender := fixture.senderConfig
					replay, _ := protocolsession.NewClientHelloReplayGuard(8, nil)
					clientHello, err := replay.AcceptClientHello(encoded, sender.ShareInstance, sender.SessionAuthKey)
					if err != nil {
						return err
					}
					senderPriv, err := ecdh.X25519().NewPrivateKey(make([]byte, protocolsession.X25519KeyBytes))
					if err != nil {
						return err
					}
					preload, err := protocolsession.NewPreloadedRootCatalog(tc.preload)
					if err != nil {
						return err
					}
					serverHello, keys, err := protocolsession.SealServerHello(
						clientHello,
						make([]byte, protocolsession.HandshakeNonceBytes),
						senderPriv,
						1,
						sender.SenderPrivateKey,
						sender.SessionAuthKey,
						preload,
					)
					if err != nil {
						return err
					}
					keys.Destroy()
					frame := serverHello.Encoded()
					if tc.tamperWire {
						frame[len(frame)-1] ^= 0x01
					}
					return serverCh.Send(t.Context(), framechannel.Frame(frame))
				}
				served <- serve()
			}()

			receiverConfig := fixture.receiverConfig
			receiverConfig.RequestRootPreload = true
			receiverFactory, err := NewFactory(receiverConfig)
			if err != nil {
				t.Fatal(err)
			}
			_, err = receiverFactory.Connect(t.Context(), clientCh, transferlanes.RouteRelay)
			if serveErr := <-served; serveErr != nil {
				t.Fatal(serveErr)
			}
			var boundary *transferfault.BoundaryError
			if !errors.Is(err, tc.wantCause) || !errors.As(err, &boundary) {
				t.Fatalf("Connect error = %v, want %v wrapped in BoundaryError", err, tc.wantCause)
			}
			if code, ok := boundary.Fault().SessionCode(); !ok || code != transferfault.SessionProtocol {
				t.Fatalf("fault = %v, want SessionProtocol", boundary.Fault())
			}
		})
	}
}

type countingRootPageSource struct {
	root    catalog.DirectoryID
	payload catalog.PagePayload
	counter *atomic.Int32
}

func (s countingRootPageSource) LoadPage(
	_ context.Context,
	request catalogflow.ListRequest,
	_ catalog.ScanProgressObserver,
) (catalogflow.PageResult, error) {
	if request.DirectoryID() != s.root {
		return catalogflow.PageResult{}, catalogflow.ErrObjectIdentity
	}
	s.counter.Add(1)
	return catalogflow.CatalogPageResult(s.payload), nil
}
